package compute

import (
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
)

func TestDedicatedCPUsWithoutAHostThatOffersThemShowTheReason(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	ensureUnstructured(t, c, instanceTypeGVK, "cx1.dedicated-test", map[string]any{"cpu": map[string]any{"guest": int64(1), "dedicatedCPUPlacement": true}, "memory": map[string]any{"guest": "1Gi"}})
	createVM(t, c, ns, "by-field", func(vm *computev1.VirtualMachine) { vm.Spec.CPU = &computev1.VMCPU{Dedicated: true} })
	createVM(t, c, ns, "by-type", func(vm *computev1.VirtualMachine) {
		vm.Spec.InstanceType, vm.Spec.Compute = "cx1.dedicated-test", nil
		vm.Spec.Networks, vm.Spec.Disks = nil, nil
	})
	r := newVMReconciler(c)
	for _, name := range []string{"by-field", "by-type"} {
		result := reconcileVM(t, r, ns, name)
		vm := getVM(t, c, ns, name)
		requireReason(t, vm, "NoDedicatedCPUHost")
		if !strings.Contains(readyOf(vm).Message, "docs/compute.md#dedicated-cpus") || result.RequeueAfter == 0 {
			t.Fatalf("%s: message %q, requeue %s", name, readyOf(vm).Message, result.RequeueAfter)
		}
		// KubeVirt keeps the machine pending and starts it when a host appears.
		requirePresent(t, c, kubeVirtVMGVK, ns, name)
	}

	createObject(t, c, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "pinning-" + ns, Labels: map[string]string{"kubevirt.io/cpumanager": "true"}}})
	t.Cleanup(func() {
		_ = c.Delete(context.Background(), &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "pinning-" + ns}})
	})
	reconcileVM(t, r, ns, "by-field")
	requireReason(t, getVM(t, c, ns, "by-field"), "Starting")
}
