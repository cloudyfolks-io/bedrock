package operator

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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
