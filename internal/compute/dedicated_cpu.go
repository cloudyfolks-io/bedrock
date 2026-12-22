package compute

import (
	"context"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
)

// labelCPUManager is the node label that virt-handler sets when the kubelet
// runs the static CPU manager policy.
const labelCPUManager = "kubevirt.io/cpumanager"

// awaitDedicatedCPUHost reports a virtual machine that waits for dedicated
// CPUs which no host offers. KubeVirt keeps it pending and starts it when a
// host appears.
func (r *VirtualMachineReconciler) awaitDedicatedCPUHost(ctx context.Context, vm computev1.VirtualMachine, phase string) (outcome, error) {
	if !vm.Spec.Running || (phase != computev1.VMPhaseStarting && phase != computev1.VMPhaseFailed) {
		return outcome{}, nil
	}
	dedicated, err := r.wantsDedicatedCPUs(ctx, vm)
	if err != nil || !dedicated {
		return outcome{}, err
	}
	var hosts corev1.NodeList
	if err := r.Client.List(ctx, &hosts, client.MatchingLabels{labelCPUManager: "true"}); err != nil {
		return outcome{}, err
	}
	if len(hosts.Items) > 0 {
		return outcome{}, nil
	}
	return outcome{
		Gate:         gateOf(ReasonNoDedicatedCPUHost, "no host offers dedicated CPUs: an administrator turns on the static CPU manager policy of the kubelet on a host, see docs/compute.md#dedicated-cpus"),
		RequeueAfter: applyFailureRetry,
	}, nil
}

func (r *VirtualMachineReconciler) wantsDedicatedCPUs(ctx context.Context, vm computev1.VirtualMachine) (bool, error) {
	if vm.Spec.CPU != nil && vm.Spec.CPU.Dedicated {
		return true, nil
	}
	if vm.Spec.InstanceType == "" {
		return false, nil
	}
	instanceType := emptyOf(instanceTypeGVK)
	err := r.Client.Get(ctx, client.ObjectKey{Name: vm.Spec.InstanceType}, instanceType)
	if err != nil {
		return false, client.IgnoreNotFound(err)
	}
	dedicated, _, _ := unstructured.NestedBool(instanceType.Object, "spec", "cpu", "dedicatedCPUPlacement")
	return dedicated, nil
}
