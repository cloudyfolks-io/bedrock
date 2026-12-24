package policy

import (
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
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
