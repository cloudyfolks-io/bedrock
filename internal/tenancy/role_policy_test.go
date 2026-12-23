package tenancy

import (
	"context"
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
)

func TestOwnerWritesOnlyTheRolesOfItsTenant(t *testing.T) {
	admin, cfg := startEnv(t)
	ctx := context.Background()
	acme := tenantWith("acme", "10.100.0.0/16")
	mustCreate(t, admin, acme, tenantWith("other", "10.200.0.0/16"))
	ownerRole, binding := OwnerRole(*acme, nil, nil, []string{"auditor", "acme-old"}), OwnerBinding(*acme)
	global, rival := roleOf("auditor", "", startRule()), roleOf("other-operator", "other", startRule())
	mustCreate(t, admin, &ownerRole, &binding, global, rival, roleOf("acme-old", "acme", startRule()))
	applyFile(t, admin, manifestPath("86-tenancy", "20-ownership-policy.yaml"))
	alice := actingAs(t, cfg, "bedrock:alice")
	if err := eventuallyForbidden(t, denyCreate(admin, alice, roleOf("other-probe", "other", startRule()))); err == nil {
		t.Fatal("the ownership policy never denied")
	}

	own := roleOf("acme-operator", "acme", startRule())
	waitFor(t, func() bool { return alice.Create(ctx, own.DeepCopy()) == nil })
	relabel := client.RawPatch("application/merge-patch+json", []byte(`{"metadata":{"labels":{"x":"y"}},"spec":{"description":"taken"}}`))
	for _, role := range []*iamv1.Role{global, rival} {
		if err := alice.Patch(ctx, role.DeepCopy(), relabel); !apierrors.IsForbidden(err) {
			t.Errorf("patch %s: %v", role.Name, err)
		}
		if err := alice.Delete(ctx, role.DeepCopy()); !apierrors.IsForbidden(err) {
			t.Errorf("delete %s: %v", role.Name, err)
		}
	}
	if err := alice.DeleteAllOf(ctx, &iamv1.Role{}); !apierrors.IsForbidden(err) {
		t.Errorf("delete all: %v", err)
	}
	if err := alice.Create(ctx, roleOf("sneak", "", startRule())); !apierrors.IsForbidden(err) {
		t.Errorf("a global role: %v", err)
	}
	if err := alice.Get(ctx, client.ObjectKey{Name: "auditor"}, &iamv1.Role{}); err != nil {
		t.Errorf("read a global role: %v", err)
	}
	if err := alice.Get(ctx, client.ObjectKey{Name: "other-operator"}, &iamv1.Role{}); !apierrors.IsForbidden(err) {
		t.Errorf("read the role of another tenant: %v", err)
	}
	if err := alice.Create(ctx, &rbacv1.ClusterRole{}); !apierrors.IsForbidden(err) {
		t.Errorf("a ClusterRole: %v", err)
	}
	old := roleOf("acme-old", "acme")
	if err := alice.Patch(ctx, old, relabel); err != nil {
		t.Errorf("patch the own role: %v", err)
	}
	if err := alice.Delete(ctx, old); err != nil {
		t.Errorf("delete the own role: %v", err)
	}
	if err := admin.Patch(ctx, global, relabel); err != nil {
		t.Errorf("admin patch: %v", err)
	}
	if err := admin.Create(ctx, roleOf("second", "", startRule())); err != nil {
		t.Errorf("admin create: %v", err)
	}
}
