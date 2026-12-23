package tenancy

import (
	"context"
	"fmt"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var someOwner = metav1.OwnerReference{APIVersion: "v1", Kind: "ConfigMap", Name: "kept", UID: "0d5f1f0e-1111-2222-3333-444455556666"}

func kubeVirtVM(name string) *unstructured.Unstructured {
	vm := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "kubevirt.io/v1",
		"kind":       "VirtualMachine",
		"metadata":   map[string]any{"name": name, "namespace": "acme-shop"},
		"spec": map[string]any{"runStrategy": "Always", "template": map[string]any{"spec": map[string]any{
			"domain": map[string]any{"devices": map[string]any{}},
		}}},
	}}
	return vm
}

func requireRunField(t *testing.T, c client.Client, obj client.Object, want string) {
	t.Helper()
	var got string
	waitFor(t, func() bool {
		current := &unstructured.Unstructured{}
		kinds, _, err := c.Scheme().ObjectKinds(obj)
		if err != nil {
			t.Fatal(err)
		}
		current.SetGroupVersionKind(kinds[0])
		if err := c.Get(context.Background(), client.ObjectKeyFromObject(obj), current); err != nil {
			return false
		}
		strategy, found, _ := unstructured.NestedString(current.Object, "spec", "runStrategy")
		if !found {
			replicas, _, _ := unstructured.NestedInt64(current.Object, "spec", "replicas")
			strategy = fmt.Sprint(replicas)
		}
		got = strategy
		return got == want
	})
}

func TestSuspensionStopsTheBareWorkloadsAndAResumeRestoresThem(t *testing.T) {
	admin, cfg := suspensionWorld(t)
	ctx := context.Background()
	root := actingAs(t, cfg, "bedrock:root", "bedrock:bedrock-admins")
	shop := projectFor("shop", "acme")
	projectReady(t, admin, "shop", hasCondition(ConditionSuspended, metav1.ConditionFalse, ReasonNotSuspended))

	app := deploymentWith("app", "acme-shop", keep)
	app.Spec.Replicas = ptr.To(int32(3))
	owned := deploymentWith("owned", "acme-shop", keep)
	owned.OwnerReferences = []metav1.OwnerReference{someOwner}
	// A delete with the orphan policy leaves these without an owner.
	orphanSet := &appsv1.ReplicaSet{
		ObjectMeta: metav1.ObjectMeta{Name: "orphan", Namespace: "acme-shop"},
		Spec: appsv1.ReplicaSetSpec{Replicas: ptr.To(int32(2)), Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "orphan"}},
			Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "orphan"}}, Spec: podSpecWith(keep)}},
	}
	orphanVM, ownedVM := kubeVirtVM("orphan"), kubeVirtVM("owned")
	ownedVM.SetOwnerReferences([]metav1.OwnerReference{someOwner})
	barePod, ownedPod := plainPod("bare", "acme-shop", keep), plainPod("owned", "acme-shop", keep)
	ownedPod.OwnerReferences = []metav1.OwnerReference{someOwner}
	mustCreate(t, admin, app, owned, orphanSet, orphanVM, ownedVM, barePod, ownedPod)

	suspend := func(value string) {
		t.Helper()
		if err := patch(t, root, shop.DeepCopy(), `{"spec":{"suspended":`+value+`}}`); err != nil {
			t.Fatal(err)
		}
	}
	gone := func(pod *corev1.Pod) {
		t.Helper()
		waitFor(t, func() bool {
			return apierrors.IsNotFound(admin.Get(ctx, client.ObjectKeyFromObject(pod), &corev1.Pod{}))
		})
	}

	suspend("true")
	requireRunField(t, admin, app, "0")
	requireRunField(t, admin, orphanSet, "0")
	requireRunField(t, admin, orphanVM, "Halted")
	gone(barePod)
	requireRunField(t, admin, owned, "1")
	requireRunField(t, admin, ownedVM, "Always")
	if err := admin.Get(ctx, client.ObjectKeyFromObject(ownedPod), &corev1.Pod{}); err != nil {
		t.Errorf("a pod with an owner: %v", err)
	}

	late := plainPod("late", "acme-shop", keep)
	mustCreate(t, root, late)
	gone(late)
	if err := patch(t, root, app.DeepCopy(), `{"spec":{"replicas":5}}`); err != nil {
		t.Fatal(err)
	}
	requireRunField(t, admin, app, "0")

	suspend("false")
	requireRunField(t, admin, app, "5")
	requireRunField(t, admin, orphanSet, "2")
	requireRunField(t, admin, orphanVM, "Always")
	waitFor(t, func() bool {
		var current appsv1.Deployment
		return admin.Get(ctx, client.ObjectKeyFromObject(app), &current) == nil && current.Annotations[suspendedReplicas] == ""
	})

	suspend("true")
	suspend("false")
	projectReady(t, admin, "shop", hasCondition(ConditionSuspended, metav1.ConditionFalse, ReasonNotSuspended))
	requireRunField(t, admin, app, "5")
	requireRunField(t, admin, orphanVM, "Always")
}

func TestATenantCannotAddAnOwnerToAPodOrDeployment(t *testing.T) {
	w := newWorkloadWorld(t)
	ctx := context.Background()
	bare := deploymentWith("bare", "acme-shop", keep)
	barePod := plainPod("bare-pod", "acme-shop", keep)
	made := plainPod("made", "acme-shop", keep)
	made.OwnerReferences = []metav1.OwnerReference{someOwner}
	mustCreate(t, w.admin, made)
	mustCreate(t, w.eddie, bare, barePod)
	body := `{"metadata":{"ownerReferences":[{"apiVersion":"v1","kind":"ConfigMap","name":"kept","uid":"` + string(someOwner.UID) + `"}]}}`

	owned := plainPod("born-owned", "acme-shop", keep)
	owned.OwnerReferences = []metav1.OwnerReference{someOwner}
	if err := eventuallyForbidden(t, denyCreate(w.admin, w.eddie, owned)); err == nil {
		t.Fatal("a pod with an owner")
	}
	ownedDeployment := deploymentWith("born-owned", "acme-shop", keep)
	ownedDeployment.OwnerReferences = []metav1.OwnerReference{someOwner}
	requireDenied(t, w.eddie.Create(ctx, ownedDeployment), "owner references")
	requireDenied(t, patch(t, w.eddie, bare.DeepCopy(), body), "owner references")
	requireDenied(t, patch(t, w.eddie, barePod.DeepCopy(), body), "owner references")
	requireDenied(t, patch(t, w.eddie, made.DeepCopy(), `{"metadata":{"ownerReferences":null}}`), "owner references")
	if err := patch(t, w.eddie, made.DeepCopy(), `{"metadata":{"labels":{"seen":"yes"}}}`); err != nil {
		t.Errorf("label a pod of a controller: %v", err)
	}
}
