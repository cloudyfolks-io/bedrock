package compute

import (
	"context"
	"strconv"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/settings"
)

const (
	settingMaxCores         = "compute.max-cores"
	settingMaxMemoryMiB     = "compute.max-memory-mib"
	settingEvictionStrategy = "virt.eviction-strategy"
)

func isSizeLimitSetting(name string) bool {
	return name == settingMaxCores || name == settingMaxMemoryMiB
}

func isVMSetting(name string) bool {
	return isSizeLimitSetting(name) || name == settingEvictionStrategy
}

func (r *VirtualMachineReconciler) settingValue(ctx context.Context, key string) (string, error) {
	def, _ := settings.Lookup(key)
	var setting platformv1.Setting
	err := r.Client.Get(ctx, client.ObjectKey{Name: key}, &setting)
	if err != nil && !notFound(err) {
		return "", err
	}
	if err == nil && def.Validate(setting.Spec.Value) == nil {
		return settings.OrDefault(setting.Spec.Value, key), nil
	}
	return settings.OrDefault("", key), nil
}

func (r *VirtualMachineReconciler) sizeLimit(ctx context.Context, key string) (int32, error) {
	value, err := r.settingValue(ctx, key)
	if err != nil {
		return 0, err
	}
	parsed, err := strconv.ParseInt(value, 10, 32)
	return int32(parsed), err
}

func (r *VirtualMachineReconciler) stepEvictionStrategy(ctx context.Context, _ computev1.VirtualMachine, in RenderInput) (RenderInput, *Gate, error) {
	value, err := r.settingValue(ctx, settingEvictionStrategy)
	in.EvictionStrategy = value
	return in, nil, err
}

func (r *VirtualMachineReconciler) computeLimits(ctx context.Context) (ComputeLimits, error) {
	cores, err := r.sizeLimit(ctx, settingMaxCores)
	if err != nil {
		return ComputeLimits{}, err
	}
	memory, err := r.sizeLimit(ctx, settingMaxMemoryMiB)
	return ComputeLimits{MaxCores: cores, MaxMemoryMiB: memory}, err
}

func (r *VirtualMachineReconciler) stepCompute(ctx context.Context, vm computev1.VirtualMachine, in RenderInput) (RenderInput, *Gate, error) {
	if vm.Spec.Compute == nil {
		return in, nil, nil
	}
	limits, err := r.computeLimits(ctx)
	if err != nil {
		return in, nil, err
	}
	if issues := ComputeIssues(vm.Spec.Compute, limits); len(issues) > 0 {
		return in, &Gate{Reason: ReasonInvalidSpec, Message: issueMessage(issues)}, nil
	}
	return in, nil, nil
}

func (r *VirtualMachineReconciler) affectedBySetting(ctx context.Context, obj client.Object) []reconcile.Request {
	if obj.GetName() == settings.StorageDefaultVolumeType {
		return r.waitingForType(ctx, obj)
	}
	if !isVMSetting(obj.GetName()) {
		return nil
	}
	var vms computev1.VirtualMachineList
	if err := r.Client.List(ctx, &vms); err != nil {
		return nil
	}
	var requests []reconcile.Request
	for _, vm := range vms.Items {
		if vm.Spec.Compute != nil || vm.Spec.EvictionStrategy == "" {
			requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&vm)})
		}
	}
	return requests
}
