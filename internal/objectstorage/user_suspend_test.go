package objectstorage

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	storagev1 "github.com/cloudyfolks-io/bedrock/api/storage/v1alpha1"
)

func suspendProjectNamespace(t *testing.T, namespace, value string) {
	t.Helper()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}
	patch := client.RawPatch("application/merge-patch+json", []byte(`{"metadata":{"labels":{"`+commonv1.LabelSuspended+`":`+value+`}}}`))
	if err := testClient.Patch(context.Background(), ns, patch); err != nil {
		t.Fatal(err)
	}
}

func requireKeysBlocked(t *testing.T, rgwName string, blocked bool) {
	t.Helper()
	mask, found, _ := unstructured.NestedSlice(mustRookUser(t, rgwName).Object, "spec", "opMask")
	if found != blocked || len(mask) != 0 {
		t.Fatalf("opMask %v found %v, want blocked %v", mask, found, blocked)
	}
}

func TestSuspendedProjectBlocksTheKeysOfItsUsers(t *testing.T) {
	fresh(t)
	_, url := newFakeIAM(t)
	r := userReconcilerAt(url)
	readyUser(t, r, "acme-prod", "app", storagev1.BucketUserSpec{Permission: "read"})
	t.Cleanup(func() { suspendProjectNamespace(t, "acme-prod", "null") })

	suspendProjectNamespace(t, "acme-prod", `"true"`)
	reconcileUserWith(t, r, "acme-prod", "app")

	requireKeysBlocked(t, "acme-prod.app", true)
	requireUserReason(t, "acme-prod", "app", metav1.ConditionTrue, commonv1.ReasonProjectSuspended)
	if readUser(t, "acme-prod", "app").Spec.Suspended {
		t.Fatal("the suspension of the project wrote spec.suspended")
	}

	suspendProjectNamespace(t, "acme-prod", "null")
	reconcileUserWith(t, r, "acme-prod", "app")

	requireKeysBlocked(t, "acme-prod.app", false)
	requireUserReason(t, "acme-prod", "app", metav1.ConditionTrue, "Ready")
}

// The keys must not stay usable because a gate stops the render.
func TestSuspendedProjectBlocksTheKeysBehindAGate(t *testing.T) {
	fresh(t)
	_, url := newFakeIAM(t)
	r := userReconcilerAt(url)
	readyUser(t, r, "acme-prod", "app", storagev1.BucketUserSpec{Permission: "read"})
	t.Cleanup(func() { suspendProjectNamespace(t, "acme-prod", "null") })
	store := &unstructured.Unstructured{}
	store.SetGroupVersionKind(cephObjectStoreGVK)
	if err := testClient.Get(context.Background(), client.ObjectKey{Namespace: StoreNamespace, Name: StoreName}, store); err != nil {
		t.Fatal(err)
	}
	setRookPhase(t, store, "Failure")

	suspendProjectNamespace(t, "acme-prod", `"true"`)
	reconcileUserWith(t, r, "acme-prod", "app")

	requireKeysBlocked(t, "acme-prod.app", true)
}

// Without the finalizer of Bedrock the deletion releases nothing.
func TestSuspendedProjectBlocksTheKeysOfAUserThatWaitsForItsDeletion(t *testing.T) {
	fresh(t)
	_, url := newFakeIAM(t)
	r := userReconcilerAt(url)
	readyUser(t, r, "acme-prod", "app", storagev1.BucketUserSpec{Permission: "read"})
	t.Cleanup(func() { suspendProjectNamespace(t, "acme-prod", "null") })
	user := readUser(t, "acme-prod", "app")
	user.Finalizers = []string{"example.com/keep"}
	if err := testClient.Update(context.Background(), user); err != nil {
		t.Fatal(err)
	}
	if err := testClient.Delete(context.Background(), user); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		user := readUser(t, "acme-prod", "app")
		user.Finalizers = nil
		if err := testClient.Update(context.Background(), user); err != nil {
			t.Error(err)
		}
	})

	suspendProjectNamespace(t, "acme-prod", `"true"`)
	reconcileUserWith(t, r, "acme-prod", "app")

	requireKeysBlocked(t, "acme-prod.app", true)
}
