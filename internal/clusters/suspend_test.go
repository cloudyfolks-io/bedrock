package clusters

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
)

func (h *harness) suspendProject(value string) {
	h.t.Helper()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: fixtureNamespace}}
	patch := client.RawPatch("application/merge-patch+json", []byte(`{"metadata":{"labels":{"`+commonv1.LabelSuspended+`":`+value+`}}}`))
	if err := h.client.Patch(context.Background(), ns, patch); err != nil {
		h.t.Fatal(err)
	}
}

// The compute controller stops the workers from the label of the namespace, so
// the cluster only says so.
func TestAClusterOfASuspendedProjectIsSuspended(t *testing.T) {
	h := newHarness(t)
	cluster := testCluster2("prod")
	cluster.Spec.Workers = cluster.Spec.Workers[:1]
	h.create(cluster)
	provisioned(t, h, "prod")
	h.reconcile("prod")
	h.issueToken("prod", "a", "TOKEN-A")
	h.reconcile("prod")
	h.setVMPhase("prod-a", "Running")
	h.reconcile("prod")
	require := func(phase, reason string) {
		t.Helper()
		status := h.cluster("prod").Status
		ready := meta.FindStatusCondition(status.Conditions, commonv1.ConditionReady)
		if status.Phase != phase || ready == nil || ready.Reason != reason {
			t.Fatalf("phase %s, ready %+v; want %s %s", status.Phase, ready, phase, reason)
		}
	}

	h.suspendProject(`"true"`)
	h.reconcile("prod")
	require(computev1.KubernetesClusterPhaseProvisioning, commonv1.ReasonProjectSuspended)
	h.setVMPhase("prod-a", "Stopped")
	h.reconcile("prod")
	require(computev1.KubernetesClusterPhaseSuspended, commonv1.ReasonProjectSuspended)
	if vm, _ := h.vm("prod-a"); !vm.Spec.Running || h.cluster("prod").Spec.Suspended {
		t.Fatal("the suspension of the project wrote a spec")
	}

	h.suspendProject("null")
	h.setVMPhase("prod-a", "Running")
	h.reconcile("prod")
	require(computev1.KubernetesClusterPhaseReady, ReasonReady)
}
