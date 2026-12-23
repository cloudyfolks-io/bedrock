package compute

import (
	"context"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	storagev1 "github.com/cloudyfolks-io/bedrock/api/storage/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/settings"
)

var defaultVolumeTypeSetting = predicate.NewPredicateFuncs(func(obj client.Object) bool {
	return obj.GetName() == settings.StorageDefaultVolumeType
})

// claimClass is the StorageClass of the claim at key and whether there is a
// claim. A claim that exists keeps its class, whatever became of its type.
func claimClass(ctx context.Context, c client.Reader, key client.ObjectKey) (string, bool, error) {
	var pvc corev1.PersistentVolumeClaim
	err := c.Get(ctx, key, &pvc)
	if err == nil {
		if pvc.Spec.StorageClassName == nil {
			return "", true, nil
		}
		return *pvc.Spec.StorageClassName, true, nil
	}
	if !notFound(err) {
		return "", false, err
	}
	claim := emptyOf(dataVolumeGVK)
	if err := c.Get(ctx, key, claim); err != nil {
		return "", false, ignoreNotFound(err)
	}
	class, _, _ := unstructured.NestedString(claim.Object, "spec", "storage", "storageClassName")
	return class, true, nil
}

func defaultVolumeType(ctx context.Context, c client.Reader) (string, error) {
	var setting platformv1.Setting
	err := c.Get(ctx, client.ObjectKey{Name: settings.StorageDefaultVolumeType}, &setting)
	if client.IgnoreNotFound(err) != nil {
		return "", err
	}
	return settings.OrDefault(setting.Spec.Value, settings.StorageDefaultVolumeType), nil
}

// volumeTypeGate refuses a new disk of a type that cannot provide storage.
func volumeTypeGate(ctx context.Context, c client.Reader, name string) (*Gate, error) {
	var volumeType storagev1.VolumeType
	err := c.Get(ctx, client.ObjectKey{Name: name}, &volumeType)
	if notFound(err) {
		return gateOf(ReasonVolumeTypeNotFound, "the volume type %q does not exist", name), nil
	}
	if err != nil {
		return nil, err
	}
	if !volumeType.DeletionTimestamp.IsZero() || !meta.IsStatusConditionTrue(volumeType.Status.Conditions, commonv1.ConditionReady) {
		return gateOf(ReasonVolumeTypeNotReady, "the volume type %q is not ready", name), nil
	}
	return nil, nil
}

// waitingForType lists the virtual machines that a volume type holds back.
func (r *VirtualMachineReconciler) waitingForType(ctx context.Context, _ client.Object) []reconcile.Request {
	var vms computev1.VirtualMachineList
	if err := r.Client.List(ctx, &vms); err != nil {
		return nil
	}
	var requests []reconcile.Request
	for index := range vms.Items {
		ready := meta.FindStatusCondition(vms.Items[index].Status.Conditions, commonv1.ConditionReady)
		if ready != nil && (ready.Reason == ReasonVolumeTypeNotFound || ready.Reason == ReasonVolumeTypeNotReady) {
			requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&vms.Items[index])})
		}
	}
	return requests
}
