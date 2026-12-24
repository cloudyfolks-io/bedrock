package account

import (
	"context"
	"net/http"
	"reflect"
	"strconv"
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
)

// seedProjects gives alice the role editor in web and viewer in db, and no role
// in hidden. The tenant has one Ready role and one that is not.
func seedProjects(t *testing.T, h harness) map[string]types.UID {
	t.Helper()
	ref := iamv1.SubjectRef{Kind: iamv1.SubjectKindUser, Name: "alice"}
	project := func(name, role string) *iamv1.Project {
		p := &iamv1.Project{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID("uid-" + name)}, Spec: iamv1.ProjectSpec{TenantRef: "acme", DisplayName: "The " + name}}
		if role != "" {
			p.Spec.Members = []iamv1.ProjectMember{{Ref: ref, Role: role}}
		}
		return p
	}
	tenant := &iamv1.Tenant{ObjectMeta: metav1.ObjectMeta{Name: "acme"}, Spec: iamv1.TenantSpec{Network: iamv1.TenantNetworkSpec{VPCCIDR: "10.20.0.0/16"}}}
	role := func(name string) *iamv1.Role {
		return &iamv1.Role{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: iamv1.RoleSpec{
			TenantRef: "acme",
			Rules:     []rbacv1.PolicyRule{{APIGroups: []string{"compute.cloudyfolks.io"}, Resources: []string{"virtualmachines"}, Verbs: []string{"get"}}},
		}}
	}
	ready, broken := role("acme-operator"), role("acme-broken")
	web, db := project("web", iamv1.MemberRoleEditor), project("db", iamv1.MemberRoleViewer)
	create(t, h.client, tenant, web, db, project("hidden", ""), ready, broken)
	ready.Status.Conditions = []metav1.Condition{{Type: commonv1.ConditionReady, Status: metav1.ConditionTrue, Reason: "Applied", LastTransitionTime: metav1.Now()}}
	if err := h.client.Status().Update(context.Background(), ready); err != nil {
		t.Fatal(err)
	}
	return map[string]types.UID{"web": web.UID, "db": db.UID}
}

func TestCreateTokenWithGrants(t *testing.T) {
	h := newHarness(t)
	alice := createUser(t, h, "alice", "")
	uids := seedProjects(t, h)
	cookie := loginAs(t, h, alice)
	csrf := accountOf(t, h, cookie).CSRF

	choices := decode[grantChoices](t, call(t, h, http.MethodGet, "/api/v1/account/grants", cookie, "", nil), http.StatusOK)
	want := grantChoices{Projects: []projectChoice{
		{Name: "db", DisplayName: "The db", Roles: []string{"viewer"}},
		{Name: "web", DisplayName: "The web", Roles: []string{"editor", "viewer", "acme-operator"}},
	}}
	if !reflect.DeepEqual(choices, want) {
		t.Fatalf("choices %+v, want %+v", choices, want)
	}

	post := func(grants []iamv1.TokenGrant) *http.Response {
		return call(t, h, http.MethodPost, "/api/v1/account/tokens", cookie, csrf, map[string]any{"description": "ci", "grants": grants})
	}
	refused := map[string]iamv1.TokenGrant{
		"a higher role":         {Project: "db", Role: "editor"},
		"owner as editor":       {Project: "web", Role: "owner"},
		"a project of others":   {Project: "hidden", Role: "viewer"},
		"no such project":       {Project: "gone", Role: "viewer"},
		"no such role":          {Project: "web", Role: "acme-none"},
		"a role that is broken": {Project: "web", Role: "acme-broken"},
	}
	for name, grant := range refused {
		if code := errorOf(t, post([]iamv1.TokenGrant{grant}), http.StatusBadRequest); code != "grant_not_held" {
			t.Errorf("%s: %q", name, code)
		}
	}
	many := make([]iamv1.TokenGrant, 17)
	for i := range many {
		many[i] = iamv1.TokenGrant{Project: "p" + strconv.Itoa(i), Role: "viewer"}
	}
	invalid := map[string][]iamv1.TokenGrant{
		"two for one project": {{Project: "web", Role: "viewer"}, {Project: "web", Role: "editor"}},
		"no project":          {{Role: "viewer"}},
		"no role":             {{Project: "web"}},
		"too many":            many,
		"an empty list":       {},
	}
	for name, grants := range invalid {
		if code := errorOf(t, post(grants), http.StatusBadRequest); code != "invalid_request" {
			t.Errorf("%s: %q", name, code)
		}
	}

	// The server says which project a grant is for, not the caller.
	grants := []iamv1.TokenGrant{{Project: "web", Role: "viewer", ProjectUID: "of-the-caller"}, {Project: "db", Role: "viewer"}}
	id := decode[map[string]string](t, post(grants), http.StatusCreated)["id"]
	grants[0].ProjectUID, grants[1].ProjectUID = uids["web"], uids["db"]
	var stored iamv1.APIToken
	if err := h.client.Get(context.Background(), clientKey(id), &stored); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(stored.Spec.Grants, grants) {
		t.Fatalf("stored grants %+v", stored.Spec.Grants)
	}
	listed := decode[[]tokenView](t, call(t, h, http.MethodGet, "/api/v1/account/tokens", cookie, "", nil), http.StatusOK)
	if len(listed) != 1 || !reflect.DeepEqual(listed[0].Grants, grants) {
		t.Fatalf("listed %+v", listed)
	}
}
