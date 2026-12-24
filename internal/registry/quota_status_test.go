package registry

import (
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	registryv1 "github.com/cloudyfolks-io/bedrock/api/registry/v1alpha1"
)

func TestRegistryShowsItsLimitAndWhetherItIsReached(t *testing.T) {
	gb := int64(2)
	limited := registry("acme-web", "images", "reg-a")
	limited.Spec.QuotaGB = &gb
	cluster := []client.Object{namespace("acme-web", "ns-a"), storeSecret(), addon(true), setting(hostSetting, "registry.example.com"),
		limited, project("acme", "web", "")}
	u := newUsage(t, cluster...)
	imageIn(u.bucket, "acme-web/images/app", "v1")
	check := func(status metav1.ConditionStatus, reason, message string) {
		t.Helper()
		key := types.NamespacedName{Namespace: "acme-web", Name: "images"}
		if _, err := u.reconciler.Reconcile(t.Context(), ctrl.Request{NamespacedName: key}); err != nil {
			t.Fatal(err)
		}
		var live registryv1.Registry
		if err := u.cluster.Get(t.Context(), key, &live); err != nil {
			t.Fatal(err)
		}
		condition := meta.FindStatusCondition(live.Status.Conditions, ConditionQuotaExceeded)
		if condition == nil || condition.Status != status || condition.Reason != reason || !strings.Contains(condition.Message, message) {
			t.Errorf("condition %+v", condition)
		}
		if !meta.IsStatusConditionTrue(live.Status.Conditions, ConditionSpecSupported) {
			t.Errorf("quotaGB applies: %+v", live.Status.Conditions)
		}
		if live.Status.HardBytes != 2<<30 {
			t.Errorf("hardBytes %d", live.Status.HardBytes)
		}
	}
	check(metav1.ConditionFalse, reasonWithinQuota, "")
	owner := project("acme", "web", "10")
	if err := u.cluster.Delete(t.Context(), owner); err != nil {
		t.Fatal(err)
	}
	if err := u.cluster.Create(t.Context(), owner); err != nil {
		t.Fatal(err)
	}
	check(metav1.ConditionTrue, reasonProjectLimit, "the storage limit of the project (registryStorage) is reached")
}

func TestRegistryWithoutALimitSaysSo(t *testing.T) {
	u := newUsage(t, append(platformOn(), registry("acme", "images", "reg-a"))...)
	u.reconcile("images")
	live, _ := u.live("images")
	if live.Status.HardBytes != -1 || meta.IsStatusConditionTrue(live.Status.Conditions, ConditionQuotaExceeded) ||
		meta.FindStatusCondition(live.Status.Conditions, ConditionQuotaExceeded) == nil {
		t.Fatalf("status %+v", live.Status)
	}
}
