package tenancy

import (
	"context"
	"fmt"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
)

func TestProjectQuotaHoldsTheClassKeysOfItsTypes(t *testing.T) {
	c, _ := projectWorld(t)
	project := projectFor("shop", "acme")
	project.Spec.Quota.StorageByType = typed(map[string]string{"fast": "0", "block": "10Gi"})
	mustCreate(t, c, tenantWith("acme", "10.100.0.0/16"), project)
	waitFor(t, func() bool {
		quota := &unstructured.Unstructured{}
		quota.SetGroupVersionKind(QuotaGVK)
		if c.Get(context.Background(), client.ObjectKey{Namespace: "acme-shop", Name: QuotaName}, quota) != nil {
			return false
		}
		hard, _, _ := unstructured.NestedStringMap(quota.Object, "spec", "hard")
		return hard["vt-fast.storageclass.storage.k8s.io/requests.storage"] == "0" &&
			hard["block.storageclass.storage.k8s.io/requests.storage"] == "10Gi"
	})
}

func TestTypeLimitsAreValidated(t *testing.T) {
	c, _ := startEnv(t)
	many := map[string]string{}
	for i := range 17 {
		many[fmt.Sprintf("type-%d", i)] = "1Gi"
	}
	for name, limits := range map[string]map[string]string{
		"negative": {"fast": "-1Gi"},
		"badkey":   {"Not_A_Type": "1Gi"},
		"toomany":  many,
	} {
		tenant := &iamv1.Tenant{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: tenantWith(name, "10.100.0.0/16").Spec}
		tenant.Spec.Quota.StorageByType = typed(limits)
		if err := c.Create(context.Background(), tenant); err == nil {
			t.Errorf("tenant with %s limits was accepted", name)
		}
		project := projectFor(name, "acme")
		project.Spec.Quota.StorageByType = typed(limits)
		if err := c.Create(context.Background(), project); err == nil {
			t.Errorf("project with %s limits was accepted", name)
		}
	}
	closed := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "iam.cloudyfolks.io/v1alpha1", "kind": "Project",
		"metadata": map[string]any{"name": "closed"},
		"spec":     map[string]any{"tenantRef": "acme", "quota": map[string]any{"storageByType": map[string]any{"fast": int64(0), "block": "0"}}},
	}}
	if err := c.Create(context.Background(), closed); err != nil {
		t.Fatalf("a limit of zero was refused: %v", err)
	}
}
