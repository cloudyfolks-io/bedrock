package proxy

import (
	"context"
	"net/http"
	"testing"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/authn/secret"
)

func TestTheAccessOfATokenWithGrantsEndsWithItsUser(t *testing.T) {
	startEnv(t)
	privileged := proxyRights(t)
	const namespace = "forward-granted"
	const token = "brk_0123456789abcdefghijABCDEFGHIJ0123456789"
	createIfMissing(t, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}})
	alice := &iamv1.User{ObjectMeta: metav1.ObjectMeta{Name: "alice", Namespace: "bedrock-system"}, Spec: iamv1.UserSpec{Username: "alice"}}
	tenant := &iamv1.Tenant{ObjectMeta: metav1.ObjectMeta{Name: "forward"}, Spec: iamv1.TenantSpec{Network: iamv1.TenantNetworkSpec{VPCCIDR: "10.30.0.0/16"}}}
	project := &iamv1.Project{ObjectMeta: metav1.ObjectMeta{Name: "granted"}, Spec: iamv1.ProjectSpec{
		TenantRef: "forward",
		Members:   []iamv1.ProjectMember{{Ref: iamv1.SubjectRef{Kind: iamv1.SubjectKindUser, Name: "alice"}, Role: iamv1.MemberRoleOwner}},
	}}
	stored := &iamv1.APIToken{
		ObjectMeta: metav1.ObjectMeta{Name: secret.SHA256Hex(token), Namespace: "bedrock-system"},
		Spec:       iamv1.APITokenSpec{UserRef: "alice", Grants: []iamv1.TokenGrant{{Project: "granted", Role: iamv1.MemberRoleViewer}}},
	}
	createIfMissing(t, project)
	stored.Spec.Grants[0].ProjectUID = project.UID
	t.Cleanup(func() { _ = testClient.Delete(context.Background(), project) })
	group := iamv1.ScopeGroup(namespace, iamv1.MemberRoleViewer)
	role := &rbacv1.Role{
		ObjectMeta: metav1.ObjectMeta{Name: "forward", Namespace: namespace},
		Rules:      []rbacv1.PolicyRule{{APIGroups: []string{"compute.cloudyfolks.io"}, Resources: []string{"virtualmachines/portforward"}, Verbs: []string{"get"}}},
	}
	binding := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "forward", Namespace: namespace},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: "forward"},
		Subjects:   []rbacv1.Subject{{APIGroup: rbacv1.GroupName, Kind: "Group", Name: group}},
	}
	for _, obj := range []client.Object{alice, tenant, stored, role, binding} {
		createIfMissing(t, obj)
		t.Cleanup(func() { _ = testClient.Delete(context.Background(), obj) })
	}
	user := User{Name: "bedrock:token:" + string(stored.UID), Groups: []string{group, "system:authenticated"}}
	attributes := subresourceAttributes(subresourceTarget{plural: "virtualmachines", subresource: "portforward", key: client.ObjectKey{Namespace: namespace, Name: "vm1"}}, http.MethodGet)
	allowed := func(as User, attributes authorizationv1.ResourceAttributes) bool {
		t.Helper()
		answer, err := accessLeft(privileged, token, as, attributes)(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		return answer
	}
	update := func(obj client.Object, change func()) {
		t.Helper()
		if err := testClient.Get(context.Background(), client.ObjectKeyFromObject(obj), obj); err != nil {
			t.Fatal(err)
		}
		change()
		if err := testClient.Update(context.Background(), obj); err != nil {
			t.Fatal(err)
		}
	}
	// The authorizer of the API server learns of a binding a moment later.
	for deadline := time.Now().Add(30 * time.Second); !allowed(user, attributes); time.Sleep(100 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the token never gets the right of its grant")
		}
	}
	// A connection that opened before has the scope group, and the user still has its own rights.
	if allowed(User{Name: "bedrock:alice", Groups: user.Groups}, attributes) {
		t.Fatal("a token with grants must not stand for its user")
	}

	members := project.Spec.Members
	update(project, func() { project.Spec.Members = nil })
	if allowed(user, attributes) {
		t.Fatal("the token keeps the right of a removed member")
	}
	update(project, func() { project.Spec.Members = members })
	if !allowed(user, attributes) {
		t.Fatal("the token does not get the right back")
	}
	update(alice, func() { alice.Spec.Disabled = true })
	if allowed(user, attributes) {
		t.Fatal("the token keeps the right of a disabled user")
	}
	update(alice, func() { alice.Spec.Disabled = false })
	// Alice may suspend nothing, and neither may her token.
	suspended := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}
	update(suspended, func() { suspended.Labels[commonv1.LabelSuspended] = "true" })
	if allowed(user, attributes) {
		t.Fatal("the token keeps its right in a suspended project")
	}
	update(suspended, func() { delete(suspended.Labels, commonv1.LabelSuspended) })
	update(stored, func() { stored.Spec.ExpiresAt = &metav1.Time{Time: time.Now().Add(-time.Minute)} })
	if allowed(user, attributes) {
		t.Fatal("an expired token keeps its right")
	}
}
