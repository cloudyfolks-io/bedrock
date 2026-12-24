package account

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"regexp"
	"slices"

	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/authn/httpjson"
	"github.com/cloudyfolks-io/bedrock/internal/authn/methods"
	"github.com/cloudyfolks-io/bedrock/internal/authn/policy"
	"github.com/cloudyfolks-io/bedrock/internal/authn/store"
)

const (
	maxGrants    = 16
	maxGrantName = 63
)

var roleName = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)

type projectChoice struct {
	Name        string   `json:"name"`
	DisplayName string   `json:"displayName"`
	Roles       []string `json:"roles"`
	uid         types.UID
}

type grantChoices struct {
	Projects []projectChoice `json:"projects"`
}

// listGrants answers with the grants that a token of the user can get now.
func listGrants(w http.ResponseWriter, r *http.Request, deps Deps, who caller) {
	choices, err := choicesOf(r.Context(), deps, who.user.Name)
	if err != nil {
		internal(w, r, err)
		return
	}
	httpjson.Write(w, http.StatusOK, grantChoices{Projects: choices})
}

// validGrants mirrors the schema of APIToken.spec.grants. An empty list is not
// valid: a caller that ends up with no grant must not get every right.
func validGrants(grants []iamv1.TokenGrant) bool {
	projects := map[string]bool{}
	for _, grant := range grants {
		if grant.Project == "" || len(grant.Project) > maxGrantName || projects[grant.Project] || len(grant.Role) > maxGrantName || !roleName.MatchString(grant.Role) {
			return false
		}
		projects[grant.Project] = true
	}
	return grants == nil || len(grants) > 0 && len(grants) <= maxGrants
}

// bindGrants sets the uid of the project of each grant. It is false when the
// user does not hold one of the grants.
func bindGrants(ctx context.Context, deps Deps, user string, grants []iamv1.TokenGrant) (bool, error) {
	choices, err := choicesOf(ctx, deps, user)
	if err != nil {
		return false, err
	}
	for i, grant := range grants {
		at := slices.IndexFunc(choices, func(choice projectChoice) bool {
			return choice.Name == grant.Project && slices.Contains(choice.Roles, grant.Role)
		})
		if at < 0 {
			return false, nil
		}
		grants[i].ProjectUID = choices[at].uid
	}
	return true, nil
}

// choicesOf names, for each project, the roles that the user holds. A user that
// is disabled or that its identity provider does not confirm holds none.
func choicesOf(ctx context.Context, deps Deps, user string) ([]projectChoice, error) {
	choices := []projectChoice{}
	subject, err := deps.Store.Subject(ctx, user)
	if errors.Is(err, store.ErrUserDisabled) {
		return choices, nil
	}
	if err != nil {
		return nil, err
	}
	var projects iamv1.ProjectList
	var tenants iamv1.TenantList
	var roles iamv1.RoleList
	for _, list := range []client.ObjectList{&projects, &tenants, &roles} {
		if err := deps.Client.List(ctx, list); err != nil {
			return nil, err
		}
	}
	slices.SortFunc(projects.Items, func(a, b iamv1.Project) int { return cmp.Compare(a.Name, b.Name) })
	slices.SortFunc(roles.Items, func(a, b iamv1.Role) int { return cmp.Compare(a.Name, b.Name) })
	for _, project := range projects.Items {
		if choice, ok := choiceOf(subject, project, tenants.Items, roles.Items); ok {
			choices = append(choices, choice)
		}
	}
	return choices, nil
}

func choiceOf(subject methods.Subject, project iamv1.Project, tenants []iamv1.Tenant, roles []iamv1.Role) (projectChoice, bool) {
	at := slices.IndexFunc(tenants, func(tenant iamv1.Tenant) bool { return tenant.Name == project.Spec.TenantRef })
	if at < 0 {
		return projectChoice{}, false
	}
	names := []string{iamv1.MemberRoleOwner, iamv1.MemberRoleEditor, iamv1.MemberRoleViewer}
	for _, role := range roles {
		if policy.RoleUsable(role, project.Spec.TenantRef) && commonv1.IsConditionTrue(role.Status.Conditions, commonv1.ConditionReady) {
			names = append(names, role.Name)
		}
	}
	names = slices.DeleteFunc(names, func(role string) bool {
		return !policy.Holds(subject.User.Name, subject.Groups, tenants[at], project, role)
	})
	return projectChoice{Name: project.Name, DisplayName: project.Spec.DisplayName, Roles: names, uid: project.UID}, len(names) > 0
}
