package clusters

import (
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
)

// oneWorker provisions the cluster prod with the worker a and its VM.
func oneWorker(t *testing.T, h *harness) {
	t.Helper()
	cluster := testCluster2("prod")
	cluster.Spec.Workers = cluster.Spec.Workers[:1]
	h.create(cluster)
	provisioned(t, h, "prod")
	h.reconcile("prod")
	h.issueToken("prod", "a", "TOKEN-A")
	h.reconcile("prod")
	if _, found := h.vm("prod-a"); !found {
		t.Fatal("no worker VM")
	}
}

// legacyWorker turns the worker a of prod into the state of an older Bedrock:
// the VM reads the Secret prod-a-cloudinit, which the cluster owns.
func legacyWorker(t *testing.T, h *harness) {
	t.Helper()
	ctx := context.Background()
	join, _ := h.secret("prod-a-join")
	if err := h.client.Delete(ctx, &join); err != nil {
		t.Fatal(err)
	}
	h.create(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: fixtureNamespace, Name: "prod-a-cloudinit", OwnerReferences: []metav1.OwnerReference{OwnerRef(h.cluster("prod"))}},
		Data:       map[string][]byte{"userdata": []byte("#cloud-config legacy TOKEN-A")},
	})
	vm, _ := h.vm("prod-a")
	vm.Spec.CloudInit = &computev1.VMCloudInit{SecretRef: "prod-a-cloudinit"}
	if err := h.client.Update(ctx, &vm); err != nil {
		t.Fatal(err)
	}
}

func TestAnUpgradedOperatorMovesTheLegacyJoinSecret(t *testing.T) {
	h := newHarness(t)
	oneWorker(t, h)
	legacyWorker(t, h)
	h.reconcile("prod")
	if _, found := h.secret("prod-a-cloudinit"); found {
		t.Fatal("the legacy Secret of the cluster must go, so the VM can own its Secret")
	}
	join, found := h.secret("prod-a-join")
	if !found || string(join.Data["userdata"]) != "#cloud-config legacy TOKEN-A" {
		t.Fatalf("the join Secret must carry the legacy cloud-init data: %v %q", found, join.Data["userdata"])
	}
	if len(join.OwnerReferences) != 1 || join.OwnerReferences[0].Name != "prod" {
		t.Fatalf("join owners %+v", join.OwnerReferences)
	}
	vm, _ := h.vm("prod-a")
	if vm.Spec.CloudInit == nil || vm.Spec.CloudInit.SecretRef != "prod-a-join" {
		t.Fatalf("the VM must read the join Secret: %+v", vm.Spec.CloudInit)
	}
}

func TestTheSecretOfTheWorkerVMIsNeverDeleted(t *testing.T) {
	h := newHarness(t)
	oneWorker(t, h)
	vm, _ := h.vm("prod-a")
	vmOwned := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: fixtureNamespace, Name: "prod-a-cloudinit", OwnerReferences: []metav1.OwnerReference{{
		APIVersion: computev1.GroupVersion.String(), Kind: "VirtualMachine", Name: vm.Name, UID: "uid-vm-prod-a", Controller: ptr.To(true),
	}}}}
	h.create(vmOwned)
	h.reconcile("prod")
	if _, found := h.secret("prod-a-cloudinit"); !found {
		t.Fatal("the Secret of the VM must stay")
	}
	h.setSpec("prod", func(c *computev1.KubernetesCluster) { c.Spec.Workers = nil })
	h.reconcile("prod")
	h.reconcile("prod")
	if _, found := h.secret("prod-a-cloudinit"); !found {
		t.Fatal("the removal of the worker leaves the Secret of the VM to the VM")
	}
	if _, found := h.secret("prod-a-join"); found {
		t.Fatal("the join Secret of the removed worker must go")
	}
}

func TestALostVMOfAnOlderOperatorLosesTheLegacySecretBeforeTheNewVM(t *testing.T) {
	h := newHarness(t)
	oneWorker(t, h)
	legacyWorker(t, h)
	vm, _ := h.vm("prod-a")
	if err := h.client.Delete(context.Background(), &vm); err != nil {
		t.Fatal(err)
	}
	h.reconcile("prod")
	h.reconcile("prod")
	if _, found := h.secret("prod-a-cloudinit"); found {
		t.Fatal("the legacy Secret must go before the new VM, or the VM gets a NameConflict")
	}
	vm, found := h.vm("prod-a")
	if !found || vm.Spec.CloudInit == nil || vm.Spec.CloudInit.SecretRef != "prod-a-join" {
		t.Fatalf("the new VM must read the join Secret: %v %+v", found, vm.Spec.CloudInit)
	}
}

func TestAForeignSecretWithTheJoinNameIsAConflict(t *testing.T) {
	h := newHarness(t, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: fixtureNamespace, Name: "prod-a-join"}, Data: map[string][]byte{"userdata": []byte("tenant")}})
	cluster := testCluster2("prod")
	cluster.Spec.Workers = cluster.Spec.Workers[:1]
	h.create(cluster)
	provisioned(t, h, "prod")
	h.reconcile("prod")
	h.issueToken("prod", "a", "TOKEN-A")
	h.reconcile("prod")
	if _, reason := h.readyReason("prod"); reason != ReasonNameConflict {
		t.Fatalf("reason %s", reason)
	}
	secret, _ := h.secret("prod-a-join")
	if string(secret.Data["userdata"]) != "tenant" || strings.Contains(string(secret.Data["userdata"]), "TOKEN-A") {
		t.Fatal("the foreign Secret must stay as it is")
	}
	if _, found := h.vm("prod-a"); found {
		t.Fatal("no VM while the join Secret is not the cluster's")
	}
	h.setSpec("prod", func(c *computev1.KubernetesCluster) { c.Spec.Workers = nil })
	h.reconcile("prod")
	if _, found := h.secret("prod-a-join"); !found {
		t.Fatal("the removal of the worker must not delete a foreign Secret")
	}
}
