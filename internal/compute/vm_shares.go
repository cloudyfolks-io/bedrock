package compute

import (
	"context"
	"fmt"
	"slices"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
	storagev1 "github.com/cloudyfolks-io/bedrock/api/storage/v1alpha1"
)

// The name of a share is the virtiofs tag, so it is also the name of the volume
// in the launcher pod and the path where virtiofsd mounts it. These names are
// taken there: the volumes of the pod and the directories of the launcher image.
var reservedShareNames = []string{
	"rootdisk", "cloudinit", "cloudinit-udata", "cloudinit-ndata", "vm-state",
	"private", "public", "sockets", "virt-bin-share-dir", "libvirt-runtime", "ephemeral-disks",
	"private-libvirt", "private-libvirt-qemu", "container-disks", "hotplug-disks", "virtiofs-containers",
	"hook-sidecar-sockets", "kubevirt-plugin-sockets", "hugepages", "hugetblfs-dir",
	"bin", "boot", "dev", "etc", "lib", "lib64", "proc", "run", "sbin", "sys", "usr", "var",
}

func shareIssues(spec computev1.VirtualMachineSpec) []Issue {
	taken := slices.Clone(reservedShareNames)
	for index := range spec.CDROMs {
		taken = append(taken, cdromDiskName(index))
	}
	for _, disk := range spec.Disks {
		taken = append(taken, dataDiskName(disk.VolumeRef))
	}
	var issues []Issue
	for index, share := range spec.Shares {
		if slices.Contains(taken, share.ShareRef) {
			field := fmt.Sprintf("spec.shares[%d].shareRef", index)
			issues = append(issues, invalid(field, fmt.Sprintf("the name %q is used by a device of the virtual machine", share.ShareRef)))
		}
	}
	return issues
}

func filesystemsOf(shares []computev1.VMShare) []any {
	out := make([]any, 0, len(shares))
	for _, share := range shares {
		out = append(out, map[string]any{"name": share.ShareRef, "virtiofs": map[string]any{}})
	}
	return out
}

func shareVolumesOf(shares []computev1.VMShare) []any {
	out := make([]any, 0, len(shares))
	for _, share := range shares {
		out = append(out, map[string]any{
			"name":                  share.ShareRef,
			"persistentVolumeClaim": map[string]any{"claimName": storagev1.FileShareClaimName(share.ShareRef)},
		})
	}
	return out
}

func (r *VirtualMachineReconciler) stepShares(ctx context.Context, vm computev1.VirtualMachine, in RenderInput) (RenderInput, *Gate, error) {
	for _, mount := range vm.Spec.Shares {
		var share storagev1.FileShare
		err := r.Client.Get(ctx, client.ObjectKey{Namespace: vm.Namespace, Name: mount.ShareRef}, &share)
		if notFound(err) {
			return in, gateOf(ReasonShareNotFound, "the file share %q does not exist", mount.ShareRef), nil
		}
		if err != nil {
			return in, nil, err
		}
		if share.DeletionTimestamp.IsZero() && meta.IsStatusConditionTrue(share.Status.Conditions, commonv1.ConditionReady) {
			continue
		}
		// A share that the machine already mounts holds back no change: the
		// machine must still stop and change while the delete of its share
		// waits for it.
		mounted, err := r.mountsClaim(ctx, vm, storagev1.FileShareClaimName(mount.ShareRef))
		if err != nil {
			return in, nil, err
		}
		if !mounted {
			return in, gateOf(ReasonShareNotReady, "the file share %q is not ready", mount.ShareRef), nil
		}
	}
	return in, nil, nil
}

func (r *VirtualMachineReconciler) mountsClaim(ctx context.Context, vm computev1.VirtualMachine, claim string) (bool, error) {
	machine := emptyOf(kubeVirtVMGVK)
	err := r.Client.Get(ctx, client.ObjectKeyFromObject(&vm), machine)
	if notFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return slices.Contains(claimsOfVolumes(machine, "spec", "template", "spec", "volumes"), claim), nil
}

func claimsOfVolumes(obj *unstructured.Unstructured, path ...string) []string {
	volumes, _, _ := unstructured.NestedSlice(obj.Object, path...)
	var claims []string
	for _, item := range volumes {
		entry, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if claim, _, _ := unstructured.NestedString(entry, "persistentVolumeClaim", "claimName"); claim != "" {
			claims = append(claims, claim)
		}
	}
	return claims
}

func runningInstances(ctx context.Context, c client.Client, namespace string) ([]unstructured.Unstructured, error) {
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(kubeVirtVMIGVK.GroupVersion().WithKind("VirtualMachineInstanceList"))
	if err := c.List(ctx, list, client.InNamespace(namespace)); err != nil && !notFound(err) {
		return nil, err
	}
	return slices.DeleteFunc(list.Items, func(instance unstructured.Unstructured) bool {
		phase, _, _ := unstructured.NestedString(instance.Object, "status", "phase")
		return phase == "Succeeded" || phase == "Failed"
	}), nil
}

// shareMachines names the virtual machines that hold a share: those that list
// it, stopped ones too, and those whose running instance still mounts it,
// because a change of the list applies at the next start.
func shareMachines(ctx context.Context, c client.Client, namespace, share string) ([]string, error) {
	var vms computev1.VirtualMachineList
	if err := c.List(ctx, &vms, client.InNamespace(namespace)); err != nil {
		return nil, err
	}
	var names []string
	for _, vm := range vms.Items {
		if slices.ContainsFunc(vm.Spec.Shares, func(mount computev1.VMShare) bool { return mount.ShareRef == share }) {
			names = append(names, vm.Name)
		}
	}
	instances, err := runningInstances(ctx, c, namespace)
	if err != nil {
		return nil, err
	}
	for _, instance := range instances {
		if slices.Contains(claimsOfVolumes(&instance, "spec", "volumes"), storagev1.FileShareClaimName(share)) {
			names = append(names, instance.GetName())
		}
	}
	slices.Sort(names)
	return slices.Compact(names), nil
}
