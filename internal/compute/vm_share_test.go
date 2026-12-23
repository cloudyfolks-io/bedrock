package compute

import (
	"context"
	"reflect"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
	storagev1 "github.com/cloudyfolks-io/bedrock/api/storage/v1alpha1"
)

func withShares(names ...string) func(*computev1.VirtualMachine) {
	return func(vm *computev1.VirtualMachine) {
		for _, name := range names {
			vm.Spec.Shares = append(vm.Spec.Shares, computev1.VMShare{ShareRef: name})
		}
	}
}

func readyShare(t *testing.T, c client.Client, ns, name string) {
	t.Helper()
	createShare(t, c, ns, name, 1)
	reconcileShare(t, c, ns, name)
	bindClaim(t, c, ns, storagev1.FileShareClaimName(name), 1)
	share, _ := reconcileShare(t, c, ns, name)
	requireShare(t, share, metav1.ConditionTrue, "Bound", storagev1.FileSharePhaseAvailable)
}

func deleteShare(t *testing.T, c client.Client, ns, name string) {
	t.Helper()
	must(t, c.Delete(context.Background(), &storagev1.FileShare{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name}}))
}

func requireShareHeld(t *testing.T, c client.Client, ns, name, user string) {
	t.Helper()
	share, _ := reconcileShare(t, c, ns, name)
	requireShare(t, share, metav1.ConditionFalse, ReasonInUse, storagev1.FileSharePhaseAvailable)
	if message := meta.FindStatusCondition(share.Status.Conditions, commonv1.ConditionReady).Message; !strings.Contains(message, user) {
		t.Fatalf("message %q does not name %s", message, user)
	}
	requireKept(t, c, &corev1.PersistentVolumeClaim{}, ns, storagev1.FileShareClaimName(name))
}

func TestRenderAddsAVirtiofsDeviceForEachShare(t *testing.T) {
	in := renderFixture()
	withShares("media", "docs")(&in.VirtualMachine)
	spec := templateSpec(t, mustRender(t, in))
	want := []any{
		map[string]any{"name": "media", "virtiofs": map[string]any{}},
		map[string]any{"name": "docs", "virtiofs": map[string]any{}},
	}
	if got := list(t, spec, "domain", "devices", "filesystems"); !reflect.DeepEqual(got, want) {
		t.Fatalf("filesystems %+v", got)
	}
	claims := map[string]string{}
	for _, item := range list(t, spec, "volumes") {
		volume := item.(map[string]any)
		claim, _, _ := unstructured.NestedMap(volume, "persistentVolumeClaim")
		if claim["hotpluggable"] == nil && claim["claimName"] != nil {
			claims[volume["name"].(string)] = claim["claimName"].(string)
		}
	}
	if !reflect.DeepEqual(claims, map[string]string{"media": "share-media", "docs": "share-docs"}) {
		t.Fatalf("claims %+v", claims)
	}
}

func TestVMRefusesAShareNamedLikeADeviceOfTheMachine(t *testing.T) {
	for _, name := range []string{"rootdisk", "cloudinit", "cdrom-0", "vol-" + DiskKey("data1"), "private", "public", "sockets", "usr", "var"} {
		vm := fixtureVM("acme-web", "web-1")
		vm.Spec.CDROMs = []computev1.VMCDROM{{ImageRef: "install-iso"}}
		withShares(name)(&vm)
		issues := ValidateVirtualMachine(vm)
		if len(issues) != 1 || issues[0].Field != "spec.shares[0].shareRef" {
			t.Errorf("%s: issues %+v", name, issues)
		}
	}
	vm := fixtureVM("acme-web", "web-1")
	withShares("media", "data1")(&vm)
	if issues := ValidateVirtualMachine(vm); len(issues) != 0 {
		t.Errorf("issues %+v", issues)
	}
}

func TestVMSchemaListsAShareOnce(t *testing.T) {
	c, _ := startEnv(t)
	ns := uniqueNamespace(t, c)
	vm := fixtureVM(ns, "web-1")
	withShares("media", "media")(&vm)
	if err := c.Create(context.Background(), &vm); err == nil {
		t.Fatal("a share listed twice must be refused")
	}
}

func TestVMWaitsForItsShares(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	r := newVMReconciler(c)
	createVM(t, c, ns, "web-1", withShares("media"))
	reconcileVM(t, r, ns, "web-1")
	requireReason(t, getVM(t, c, ns, "web-1"), ReasonShareNotFound)
	createShare(t, c, ns, "media", 1)
	reconcileVM(t, r, ns, "web-1")
	requireReason(t, getVM(t, c, ns, "web-1"), ReasonShareNotReady)
	requireAbsent(t, c, kubeVirtVMGVK, ns, "web-1")
	reconcileShare(t, c, ns, "media")
	bindClaim(t, c, ns, "share-media", 1)
	reconcileShare(t, c, ns, "media")
	reconcileVM(t, r, ns, "web-1")
	requireReason(t, getVM(t, c, ns, "web-1"), "Starting")
	requirePresent(t, c, kubeVirtVMGVK, ns, "web-1")
}

func TestVMStillChangesWhileTheDeleteOfItsShareWaits(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	r := newVMReconciler(c)
	readyShare(t, c, ns, "media")
	createVM(t, c, ns, "web-1", withShares("media"))
	reconcileVM(t, r, ns, "web-1")
	deleteShare(t, c, ns, "media")
	requireShareHeld(t, c, ns, "media", `"web-1"`)

	vm := getVM(t, c, ns, "web-1")
	vm.Spec.Running = false
	must(t, c.Update(context.Background(), &vm))
	reconcileVM(t, r, ns, "web-1")
	strategy, _, _ := unstructured.NestedString(requirePresent(t, c, kubeVirtVMGVK, ns, "web-1").Object, "spec", "runStrategy")
	if strategy != "Halted" {
		t.Fatalf("run strategy %q", strategy)
	}
}

func TestFileShareDeleteWaitsForAStoppedVM(t *testing.T) {
	c, _ := startEnv(t)
	ns := uniqueNamespace(t, c)
	readyShare(t, c, ns, "media")
	createVM(t, c, ns, "web-1", func(vm *computev1.VirtualMachine) {
		withShares("media")(vm)
		vm.Spec.Running = false
	})
	deleteShare(t, c, ns, "media")
	requireShareHeld(t, c, ns, "media", `virtual machine "web-1"`)
	must(t, c.Delete(context.Background(), &computev1.VirtualMachine{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "web-1"}}))
	reconcileShare(t, c, ns, "media")
	requireDeleted(t, c, &storagev1.FileShare{}, ns, "media")
	requireDeleted(t, c, &corev1.PersistentVolumeClaim{}, ns, "share-media")
}

// A share that was taken off a running VM stays mounted until the VM restarts.
func TestFileShareDeleteWaitsForTheRunningMachineThatStillMountsIt(t *testing.T) {
	c, _ := startEnv(t)
	ns := uniqueNamespace(t, c)
	readyShare(t, c, ns, "media")
	instance := emptyOf(kubeVirtVMIGVK)
	instance.SetNamespace(ns)
	instance.SetName("web-1")
	instance.Object["spec"] = map[string]any{
		"domain":  map[string]any{"devices": map[string]any{}},
		"volumes": []any{map[string]any{"name": "media", "persistentVolumeClaim": map[string]any{"claimName": "share-media"}}},
	}
	must(t, c.Create(context.Background(), instance))
	deleteShare(t, c, ns, "media")
	requireShareHeld(t, c, ns, "media", `virtual machine "web-1"`)

	instance = requirePresent(t, c, kubeVirtVMIGVK, ns, "web-1")
	instance.Object["status"] = map[string]any{"phase": "Succeeded"}
	must(t, c.Update(context.Background(), instance))
	reconcileShare(t, c, ns, "media")
	requireDeleted(t, c, &storagev1.FileShare{}, ns, "media")
}
