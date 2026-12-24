package policy

import (
	"context"
	"slices"
	"sort"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/release"
)

// Holds says whether a user with groups has role in project of tenant, as the
// role bindings of the project give it. Owners hold every role. An editor holds
// every custom role, because none may give more than an editor has.
func Holds(user string, groups []string, tenant iamv1.Tenant, project iamv1.Project, role string) bool {
	names := func(ref iamv1.SubjectRef) bool {
		switch ref.Kind {
		case iamv1.SubjectKindUser:
			return ref.Name == user
		case iamv1.SubjectKindGroup:
			return slices.Contains(groups, ref.Name)
		}
		return false
	}
	if slices.Contains(groups, iamv1.GroupAdmins) || slices.ContainsFunc(tenant.Spec.Owners, names) {
		return true
	}
	return slices.ContainsFunc(project.Spec.Members, func(member iamv1.ProjectMember) bool {
		return names(member.Ref) &&
			(member.Role == iamv1.MemberRoleOwner || member.Role == role || member.Role == iamv1.MemberRoleEditor && role != iamv1.MemberRoleOwner)
	})
}

// TokenUser is the identity of token, of a user with the claim groups groups.
// It is false for a token that does not work for user.
func TokenUser(token iamv1.APIToken, user iamv1.User, groups []string, now time.Time) (authenticationv1.UserInfo, bool) {
	expired := token.Spec.ExpiresAt != nil && !now.Before(token.Spec.ExpiresAt.Time)
	if user.Name == "" || token.Spec.UserRef != user.Name || user.Spec.Disabled || expired {
		return authenticationv1.UserInfo{}, false
	}
	name, uid := user.Name, user.UID
	if len(token.Spec.Grants) > 0 {
		name, uid = iamv1.SubjectToken+string(token.UID), token.UID
	}
	prefixed := make([]string, 0, len(groups))
	for _, group := range groups {
		prefixed = append(prefixed, iamv1.AuthnPrefix+group)
	}
	sort.Strings(prefixed)
	return authenticationv1.UserInfo{
		Username: iamv1.AuthnPrefix + name,
		UID:      string(uid),
		Groups:   prefixed,
		Extra: map[string]authenticationv1.ExtraValue{
			iamv1.ExtraAPIToken:  {token.Name},
			iamv1.ExtraTokenUser: {iamv1.AuthnPrefix + user.Name},
		},
	}, true
}

// TokenIdentity is who a request with token is at now. A token with grants has
// only the scope groups of the roles that its user holds at this moment.
func TokenIdentity(ctx context.Context, reader client.Reader, token iamv1.APIToken, now time.Time) (authenticationv1.UserInfo, bool, error) {
	none := authenticationv1.UserInfo{}
	var user iamv1.User
	err := reader.Get(ctx, client.ObjectKey{Namespace: release.SystemNamespace, Name: token.Spec.UserRef}, &user)
	if apierrors.IsNotFound(err) {
		return none, false, nil
	}
	if err != nil {
		return none, false, err
	}
	refused, err := CheckUpstream(ctx, reader, user, now)
	if err != nil || refused {
		return none, false, err
	}
	var list iamv1.GroupList
	if err := reader.List(ctx, &list, client.InNamespace(release.SystemNamespace)); err != nil {
		return none, false, err
	}
	groups := EffectiveGroups(user, list.Items)
	if len(token.Spec.Grants) > 0 {
		if groups, err = grantGroups(ctx, reader, user.Name, groups, token.Spec.Grants); err != nil {
			return none, false, err
		}
	}
	identity, ok := TokenUser(token, user, groups, now)
	return identity, ok, nil
}

// grantGroups names the scope groups of the grants that the user still holds.
func grantGroups(ctx context.Context, reader client.Reader, user string, groups []string, grants []iamv1.TokenGrant) ([]string, error) {
	held := []string{}
	for _, grant := range grants {
		var project iamv1.Project
		err := reader.Get(ctx, client.ObjectKey{Name: grant.Project}, &project)
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if project.UID != grant.ProjectUID {
			continue
		}
		var tenant iamv1.Tenant
		err = reader.Get(ctx, client.ObjectKey{Name: project.Spec.TenantRef}, &tenant)
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if Holds(user, groups, tenant, project, grant.Role) {
			held = append(held, iamv1.ScopeClaim(iamv1.ProjectNamespace(tenant.Name, project.Name), grant.Role))
		}
	}
	return held, nil
}

// RoleUsable says whether the projects of tenant may use role.
func RoleUsable(role iamv1.Role, tenant string) bool {
	return (role.Spec.TenantRef == "" || role.Spec.TenantRef == tenant) && role.DeletionTimestamp.IsZero()
}
