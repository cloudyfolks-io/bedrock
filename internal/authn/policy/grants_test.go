package policy

import (
	"context"
	"slices"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/release"
)

func TestHolds(t *testing.T) {
	const custom = "acme-operator"
	ref := func(kind, name string) iamv1.SubjectRef { return iamv1.SubjectRef{Kind: kind, Name: name} }
	tenant := iamv1.Tenant{ObjectMeta: metav1.ObjectMeta{Name: "acme"}, Spec: iamv1.TenantSpec{
		Owners: []iamv1.SubjectRef{ref(iamv1.SubjectKindUser, "boss"), ref(iamv1.SubjectKindGroup, "founders")},
	}}
	project := iamv1.Project{Spec: iamv1.ProjectSpec{TenantRef: "acme", Members: []iamv1.ProjectMember{
		{Ref: ref(iamv1.SubjectKindUser, "olga"), Role: iamv1.MemberRoleOwner},
		{Ref: ref(iamv1.SubjectKindUser, "eve"), Role: iamv1.MemberRoleEditor},
		{Ref: ref(iamv1.SubjectKindUser, "vic"), Role: iamv1.MemberRoleViewer},
		{Ref: ref(iamv1.SubjectKindUser, "carl"), Role: custom},
		{Ref: ref(iamv1.SubjectKindGroup, "ops"), Role: iamv1.MemberRoleViewer},
		// A user that is named like a group is not the group.
		{Ref: ref(iamv1.SubjectKindUser, "devs"), Role: iamv1.MemberRoleOwner},
	}}}
	roles := []string{iamv1.MemberRoleOwner, iamv1.MemberRoleEditor, iamv1.MemberRoleViewer, custom}
	cases := []struct {
		user   string
		groups []string
		want   []string
	}{
		{"root", []string{iamv1.GroupAdmins}, roles},
		{"boss", nil, roles},
		{"frank", []string{"founders"}, roles},
		{"olga", nil, roles},
		{"eve", nil, []string{iamv1.MemberRoleEditor, iamv1.MemberRoleViewer, custom}},
		{"vic", nil, []string{iamv1.MemberRoleViewer}},
		{"carl", nil, []string{custom}},
		{"oscar", []string{"ops"}, []string{iamv1.MemberRoleViewer}},
		{"dana", []string{"devs"}, nil},
		{"nobody", nil, nil},
		{"ops", nil, nil},
	}
	for _, tc := range cases {
		for _, role := range roles {
			want := false
			for _, held := range tc.want {
				want = want || held == role
			}
			if got := Holds(tc.user, tc.groups, tenant, project, role); got != want {
				t.Errorf("%s with groups %v holds %s = %v, want %v", tc.user, tc.groups, role, got, want)
			}
		}
	}
}

func TestAGrantEndsWithItsProject(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	if err := iamv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	tenant := func(name string) *iamv1.Tenant { return &iamv1.Tenant{ObjectMeta: metav1.ObjectMeta{Name: name}} }
	project := func(uid, tenantRef string) *iamv1.Project {
		return &iamv1.Project{ObjectMeta: metav1.ObjectMeta{Name: "web", UID: types.UID(uid)}, Spec: iamv1.ProjectSpec{TenantRef: tenantRef}}
	}
	root := &iamv1.User{ObjectMeta: metav1.ObjectMeta{Name: "root", Namespace: release.SystemNamespace}, Spec: iamv1.UserSpec{Groups: []string{iamv1.GroupAdmins}}}
	first := project("first", "acme")
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(root, tenant("acme"), tenant("other"), first).Build()
	token := iamv1.APIToken{Spec: iamv1.APITokenSpec{UserRef: "root", Grants: []iamv1.TokenGrant{{Project: "web", ProjectUID: "first", Role: iamv1.MemberRoleOwner}}}}
	groups := func() []string {
		t.Helper()
		identity, ok, err := TokenIdentity(ctx, c, token, time.Now())
		if err != nil || !ok {
			t.Fatal(ok, err)
		}
		return identity.Groups
	}
	if got, want := groups(), []string{"bedrock:scope:acme-web:owner"}; !slices.Equal(got, want) {
		t.Fatalf("groups %v, want %v", got, want)
	}
	if err := c.Delete(ctx, first); err != nil {
		t.Fatal(err)
	}
	if err := c.Create(ctx, project("second", "other")); err != nil {
		t.Fatal(err)
	}
	if got := groups(); len(got) != 0 {
		t.Fatalf("a new project of the same name gives %v", got)
	}
}
