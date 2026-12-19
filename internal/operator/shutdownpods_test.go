package operator

import (
	"context"
	"fmt"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func shutdownPod(name, reason string, owned bool, phase corev1.PodPhase, conditions ...corev1.PodCondition) *corev1.Pod {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "kube-system", UID: types.UID("uid-" + name)},
		Status:     corev1.PodStatus{Phase: phase, Reason: reason, Conditions: conditions},
	}
	if owned {
		yes := true
		pod.OwnerReferences = []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "ovn-central-1", UID: "rs", Controller: &yes}}
	}
	return pod
}

// S1-C: two reboots with the graceful node shutdown left 865 ovn-central and
// 816 Traefik pods in Failed with the reason NodeShutdown.
func TestShutdownPodCollectorDeletesThePodsANodeShutdownLeft(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	byKubelet := corev1.PodCondition{Type: corev1.DisruptionTarget, Status: corev1.ConditionTrue, Reason: "TerminationByKubelet"}
	pods := []client.Object{
		shutdownPod("rejected", "NodeShutdown", true, corev1.PodFailed),
		shutdownPod("stopped", "Terminated", true, corev1.PodFailed, byKubelet),
		shutdownPod("bare", "NodeShutdown", false, corev1.PodFailed),
		shutdownPod("evicted", "Evicted", true, corev1.PodFailed),
		shutdownPod("terminated-otherwise", "Terminated", true, corev1.PodFailed),
		shutdownPod("running", "", true, corev1.PodRunning),
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(pods...).
		WithIndex(&corev1.Pod{}, "status.phase", func(o client.Object) []string { return []string{string(o.(*corev1.Pod).Status.Phase)} }).Build()
	n, err := (&ShutdownPodCollector{Client: c}).Collect(context.Background())
	if err != nil || n != 2 {
		t.Fatalf("Collect = %d, %v; want 2", n, err)
	}
	for _, name := range []string{"rejected", "stopped"} {
		if err := c.Get(context.Background(), client.ObjectKey{Namespace: "kube-system", Name: name}, &corev1.Pod{}); !apierrors.IsNotFound(err) {
			t.Fatalf("%s: %v, want deleted", name, err)
		}
	}
	for _, name := range []string{"bare", "evicted", "terminated-otherwise", "running"} {
		if err := c.Get(context.Background(), client.ObjectKey{Namespace: "kube-system", Name: name}, &corev1.Pod{}); err != nil {
			t.Fatalf("%s: %v, want kept", name, err)
		}
	}
}

type pageCounter struct {
	client.Reader
	pages  int
	limits []int64
}

func (p *pageCounter) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	p.pages++
	o := (&client.ListOptions{}).ApplyOptions(opts)
	p.limits = append(p.limits, o.Limit)
	return p.Reader.List(ctx, list, opts...)
}

// The lab.30 operator (limit 256 MiB) was OOMKilled listing 1,500 Failed
// pods at once.
func TestShutdownPodCollectorListsInPagesAndCapsTheDeletes(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	var pods []client.Object
	for i := range shutdownPodBatch + 20 {
		pods = append(pods, shutdownPod(fmt.Sprintf("rejected-%d", i), "NodeShutdown", true, corev1.PodFailed))
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(pods...).
		WithIndex(&corev1.Pod{}, "status.phase", func(o client.Object) []string { return []string{string(o.(*corev1.Pod).Status.Phase)} }).Build()
	reader := &pageCounter{Reader: c}
	n, err := (&ShutdownPodCollector{Client: c, Reader: reader}).Collect(context.Background())
	if err != nil || n != shutdownPodBatch {
		t.Fatalf("Collect = %d, %v; want %d", n, err, shutdownPodBatch)
	}
	for _, limit := range reader.limits {
		if limit != shutdownPodPage {
			t.Fatalf("list limits %v, want pages of %d", reader.limits, shutdownPodPage)
		}
	}
	var left corev1.PodList
	if err := c.List(context.Background(), &left); err != nil || len(left.Items) != 20 {
		t.Fatalf("left %d pods, %v; want 20", len(left.Items), err)
	}
}

// 5cfc64d8 left Failed and Succeeded pods out of the cache; the Build
// controller reads the result of a finished build pod through the cache.
func TestThePodCacheKeepsEndedPodsAndDropsManagedFields(t *testing.T) {
	scheme, err := Scheme()
	if err != nil {
		t.Fatal(err)
	}
	for obj, by := range managerOptions(scheme).Cache.ByObject {
		if _, ok := obj.(*corev1.Pod); !ok {
			continue
		}
		if by.Field != nil && !by.Field.Matches(fields.Set{"status.phase": string(corev1.PodSucceeded)}) {
			t.Fatalf("the pod cache leaves out Succeeded pods: %v", by.Field)
		}
		if by.Field != nil && !by.Field.Matches(fields.Set{"status.phase": string(corev1.PodFailed)}) {
			t.Fatalf("the pod cache leaves out Failed pods: %v", by.Field)
		}
		if by.Transform == nil {
			t.Fatal("the pod cache keeps managed fields")
		}
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{ManagedFields: []metav1.ManagedFieldsEntry{{Manager: "kubelet"}}}}
		out, err := by.Transform(pod)
		if err != nil || len(out.(*corev1.Pod).ManagedFields) != 0 {
			t.Fatalf("transform = %+v, %v", out, err)
		}
		return
	}
	t.Fatal("the manager has no Pod cache options")
}
