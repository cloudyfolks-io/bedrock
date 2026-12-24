package compute

import (
	"context"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/cloudyfolks-io/bedrock/internal/storagequota"
)

// growthRefusal is the sentence of the quota when err is its refusal of a larger claim.
func growthRefusal(err error) (string, bool) {
	if !apierrors.IsForbidden(err) {
		return "", false
	}
	return storagequota.Sentence(err.Error())
}

// refusedGrowth is the error of a VM whose root disk the quota keeps small.
type refusedGrowth struct{ message string }

func (e refusedGrowth) Error() string {
	return e.message
}

// beingFilled says whether CDI may still need a temporary claim for a disk:
// the claim of the disk stays unbound until it is filled.
func beingFilled(claim *corev1.PersistentVolumeClaim, dataVolumePhase string) bool {
	return claim != nil && claim.Status.Phase != corev1.ClaimBound && dataVolumePhase != "WaitForFirstConsumer"
}

// claimsOutcome says why the quota refuses a disk of the VM, and looks again
// while one of them is filled: CDI reports a refused temporary claim in an
// event only.
func (r *VirtualMachineReconciler) claimsOutcome(ctx context.Context, claims []*unstructured.Unstructured) (outcome, error) {
	done := outcome{}
	for _, desired := range claims {
		claim := emptyOf(dataVolumeGVK)
		if err := r.Client.Get(ctx, client.ObjectKeyFromObject(desired), claim); err != nil {
			return done, ignoreNotFound(err)
		}
		phase, _, _ := unstructured.NestedString(claim.Object, "status", "phase")
		if phase == "Succeeded" {
			continue
		}
		refused, err := storagequota.OfClaim(ctx, r.events(), claim)
		if err != nil {
			return done, err
		}
		if refused != "" {
			return outcome{Gate: gateOf(ReasonQuotaExceeded, "%s", refused), RequeueAfter: applyFailureRetry}, nil
		}
		var pvc corev1.PersistentVolumeClaim
		err = r.Client.Get(ctx, client.ObjectKeyFromObject(desired), &pvc)
		if ignoreNotFound(err) != nil {
			return done, err
		}
		if err == nil && beingFilled(&pvc, phase) {
			done.RequeueAfter = applyFailureRetry
		}
	}
	return done, nil
}
