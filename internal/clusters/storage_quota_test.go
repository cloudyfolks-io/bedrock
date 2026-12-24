package clusters

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
)

func TestControlPlaneWaitsForRoomInTheQuotaOfItsVolumeType(t *testing.T) {
	key := corev1.ResourceName("block.storageclass.storage.k8s.io/requests.storage")
	quota := &corev1.ResourceQuota{
		ObjectMeta: metav1.ObjectMeta{Namespace: fixtureNamespace, Name: "project-quota"},
		Status: corev1.ResourceQuotaStatus{
			Hard: corev1.ResourceList{key: resource.MustParse("12Gi")},
			Used: corev1.ResourceList{key: resource.MustParse("5Gi")},
		},
	}
	h := newHarness(t, quota)
	h.create(testCluster2("prod"))
	h.reconcile("prod")
	h.reconcile("prod")
	condition := meta.FindStatusCondition(h.cluster("prod").Status.Conditions, commonv1.ConditionReady)
	want := `the quota of the project for the volume type "block" is too small: 10Gi more are requested and 5Gi of 12Gi are used`
	if condition == nil || condition.Reason != ReasonQuotaExceeded || condition.Message != want {
		t.Fatalf("Ready %+v", condition)
	}
	if _, found := h.k0smotronCluster("prod"); found {
		t.Fatal("a control plane whose claim the quota refuses was applied")
	}

	quota.Status.Hard[key] = resource.MustParse("20Gi")
	if err := h.client.Update(t.Context(), quota); err != nil {
		t.Fatal(err)
	}
	h.reconcile("prod")
	if _, found := h.k0smotronCluster("prod"); !found {
		t.Fatal("no control plane after the quota was raised")
	}
}
