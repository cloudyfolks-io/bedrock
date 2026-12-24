package images

import (
	"context"
	"fmt"
	"slices"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/container"
)

// annotationUsePopulator set to false makes CDI copy every byte.
const annotationUsePopulator = "cdi.kubevirt.io/storage.usePopulator"

// observeVolumeSource says whether the import of a volume has to copy every
// byte, because a clone would keep its blocks in the pools of the volume. CDI
// copies only a source that nothing writes.
func observeVolumeSource(ctx context.Context, c client.Reader, claim corev1.PersistentVolumeClaim, world *World) error {
	other, err := otherPools(ctx, c, claim)
	if err != nil || !other {
		return err
	}
	world.FullCopy = true
	world.SourceInUse, err = sourceUse(ctx, c, claim.Namespace, claim.Name)
	return err
}

func otherPools(ctx context.Context, c client.Reader, claim corev1.PersistentVolumeClaim) (bool, error) {
	// A claim without a class has no pool to leave.
	if claim.Spec.StorageClassName == nil || *claim.Spec.StorageClassName == "" || *claim.Spec.StorageClassName == StorageClass {
		return false, nil
	}
	var from, to storagev1.StorageClass
	if err := c.Get(ctx, client.ObjectKey{Name: *claim.Spec.StorageClassName}, &from); client.IgnoreNotFound(err) != nil {
		return false, err
	}
	if err := c.Get(ctx, client.ObjectKey{Name: StorageClass}, &to); client.IgnoreNotFound(err) != nil {
		return false, err
	}
	same := from.Parameters["pool"] == to.Parameters["pool"] && from.Parameters["dataPool"] == to.Parameters["dataPool"] && to.Name != ""
	return !same, nil
}

// sourceUse is why the claim cannot be copied now, or empty.
func sourceUse(ctx context.Context, c client.Reader, namespace, claim string) (string, error) {
	detach := func(holder string) string {
		return fmt.Sprintf("detach the volume %q from %q to copy it to other pools", claim, holder)
	}
	instances, err := container.ListInstances(ctx, c, namespace)
	if err != nil {
		return "", err
	}
	if holder := container.InstanceMounting(instances, claim); holder != "" {
		return detach(holder), nil
	}
	var vms computev1.VirtualMachineList
	if err := c.List(ctx, &vms, client.InNamespace(namespace)); err != nil {
		return "", err
	}
	for _, vm := range vms.Items {
		if slices.Contains(computev1.VolumeRefs(vm), claim) {
			return detach(vm.Name), nil
		}
	}
	var pods corev1.PodList
	if err := c.List(ctx, &pods, client.InNamespace(namespace)); err != nil {
		return "", err
	}
	for _, pod := range pods.Items {
		if pod.Status.Phase != corev1.PodSucceeded && pod.Status.Phase != corev1.PodFailed && mountsClaim(pod, claim) {
			return fmt.Sprintf("the pod %q uses the volume %q, which must be detached to copy it to other pools", pod.Name, claim), nil
		}
	}
	return "", nil
}

func mountsClaim(pod corev1.Pod, claim string) bool {
	return slices.ContainsFunc(pod.Spec.Volumes, func(v corev1.Volume) bool {
		return v.PersistentVolumeClaim != nil && v.PersistentVolumeClaim.ClaimName == claim
	})
}
