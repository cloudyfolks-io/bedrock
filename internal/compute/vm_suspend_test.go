package compute

import (
	"context"
	"errors"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
)

func setSuspended(t *testing.T, c client.Client, namespace string, suspended bool) {
	t.Helper()
	value := "null"
	if suspended {
		value = `"true"`
	}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}
	must(t, c.Patch(context.Background(), ns, client.RawPatch("application/merge-patch+json", []byte(`{"metadata":{"labels":{"`+commonv1.LabelSuspended+`":`+value+`}}}`))))
}

func requireRunStrategy(t *testing.T, c client.Client, namespace, name, want string) {
	t.Helper()
	got, _, _ := unstructured.NestedString(requirePresent(t, c, kubeVirtVMGVK, namespace, name).Object, "spec", "runStrategy")
	if got != want {
		t.Fatalf("runStrategy %q, want %q", got, want)
	}
}

func requireSuspendedReason(t *testing.T, vm computev1.VirtualMachine) {
	t.Helper()
	requireReason(t, vm, commonv1.ReasonProjectSuspended)
	if vm.Status.Phase != computev1.VMPhaseStopped {
		t.Fatalf("phase %q", vm.Status.Phase)
	}
}

func TestSuspensionHaltsTheVMAndAResumeStartsIt(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	createVM(t, c, ns, "web-1", noMutation)
	reconcileVM(t, newVMReconciler(c), ns, "web-1")
	requireRunStrategy(t, c, ns, "web-1", "Always")

	setSuspended(t, c, ns, true)
	reconcileVM(t, newVMReconciler(c), ns, "web-1")
	requireRunStrategy(t, c, ns, "web-1", "Halted")
	vm := getVM(t, c, ns, "web-1")
	requireSuspendedReason(t, vm)
	if !vm.Spec.Running {
		t.Fatal("the suspension wrote spec.running")
	}

	setSuspended(t, c, ns, false)
	reconcileVM(t, newVMReconciler(c), ns, "web-1")
	requireRunStrategy(t, c, ns, "web-1", "Always")
	requireReason(t, getVM(t, c, ns, "web-1"), "Starting")
}

func TestSuspensionHaltsAVMThatNoLongerRenders(t *testing.T) {
	for name, change := range map[string]func(*computev1.VirtualMachine){
		"a gate": func(vm *computev1.VirtualMachine) { vm.Spec.SSHKeys = []string{"gone"} },
		"a restore": func(vm *computev1.VirtualMachine) {
			vm.Annotations = map[string]string{commonv1.AnnotationRestoreHold: "recover"}
		},
	} {
		t.Run(name, func(t *testing.T) {
			c, _ := startEnv(t)
			ns := seedPlatform(t, c)
			createVM(t, c, ns, "web-1", noMutation)
			reconcileVM(t, newVMReconciler(c), ns, "web-1")
			vm := getVM(t, c, ns, "web-1")
			change(&vm)
			must(t, c.Update(context.Background(), &vm))

			setSuspended(t, c, ns, true)
			reconcileVM(t, newVMReconciler(c), ns, "web-1")
			requireRunStrategy(t, c, ns, "web-1", "Halted")
		})
	}
}

func TestSuspensionShowsAStopThatFails(t *testing.T) {
	c, cfg := startEnv(t)
	ns := seedPlatform(t, c)
	createVM(t, c, ns, "web-1", noMutation)
	reconcileVM(t, newVMReconciler(c), ns, "web-1")
	setSuspended(t, c, ns, true)
	base, err := client.NewWithWatch(cfg, client.Options{Scheme: testScheme(t)})
	must(t, err)
	refused := interceptor.NewClient(base, interceptor.Funcs{Patch: func(ctx context.Context, under client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
		if obj.GetObjectKind().GroupVersionKind() == kubeVirtVMGVK {
			return errors.New("the webhook does not answer")
		}
		return under.Patch(ctx, obj, patch, opts...)
	}})

	result := reconcileVM(t, newVMReconciler(refused), ns, "web-1")

	condition := meta.FindStatusCondition(getVM(t, c, ns, "web-1").Status.Conditions, commonv1.ConditionReady)
	if condition == nil || condition.Reason != ReasonApplyFailed || result.RequeueAfter == 0 {
		t.Fatalf("condition %+v, requeue %v", condition, result.RequeueAfter)
	}
}

func TestAResumeStartsAVMBehindAGate(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	createVM(t, c, ns, "web-1", noMutation)
	reconcileVM(t, newVMReconciler(c), ns, "web-1")
	vm := getVM(t, c, ns, "web-1")
	vm.Spec.SSHKeys = []string{"gone"}
	must(t, c.Update(context.Background(), &vm))
	setSuspended(t, c, ns, true)
	reconcileVM(t, newVMReconciler(c), ns, "web-1")

	setSuspended(t, c, ns, false)
	reconcileVM(t, newVMReconciler(c), ns, "web-1")

	requireRunStrategy(t, c, ns, "web-1", "Always")
	if _, marked := requirePresent(t, c, kubeVirtVMGVK, ns, "web-1").GetAnnotations()[commonv1.AnnotationStoppedBySuspension]; marked {
		t.Fatal("the mark of the suspension stays")
	}
}

func TestAResumeWaitsForTheRestoreThatHoldsTheVM(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	createVM(t, c, ns, "web-1", noMutation)
	reconcileVM(t, newVMReconciler(c), ns, "web-1")
	vm := getVM(t, c, ns, "web-1")
	vm.Annotations = map[string]string{commonv1.AnnotationRestoreHold: "recover"}
	must(t, c.Update(context.Background(), &vm))
	setSuspended(t, c, ns, true)
	reconcileVM(t, newVMReconciler(c), ns, "web-1")

	setSuspended(t, c, ns, false)
	reconcileVM(t, newVMReconciler(c), ns, "web-1")

	requireRunStrategy(t, c, ns, "web-1", "Halted")
}

func TestSuspensionHaltsAVMThatWaitsForItsDeletion(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	createVM(t, c, ns, "web-1", noMutation)
	reconcileVM(t, newVMReconciler(c), ns, "web-1")
	vm := getVM(t, c, ns, "web-1")
	vm.Finalizers = []string{"example.com/keep"}
	must(t, c.Update(context.Background(), &vm))
	must(t, c.Delete(context.Background(), &vm))

	setSuspended(t, c, ns, true)
	reconcileVM(t, newVMReconciler(c), ns, "web-1")

	requireRunStrategy(t, c, ns, "web-1", "Halted")
}
