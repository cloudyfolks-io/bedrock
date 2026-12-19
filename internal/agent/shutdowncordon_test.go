package agent

import (
	"context"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func cordonClient(t *testing.T, node *corev1.Node) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(node).Build()
}

func getNode(t *testing.T, c client.Client) corev1.Node {
	t.Helper()
	var node corev1.Node
	if err := c.Get(context.Background(), client.ObjectKey{Name: "node-a"}, &node); err != nil {
		t.Fatal(err)
	}
	return node
}

// S1-C F-shutdown-podstorm: while the kubelet refused pods during a
// shutdown, Traefik and ovn-central got their next pod on the same host
// at once; 1,700 Failed pods after two reboots.
func TestShutdownSignalCordonsTheNodeAndTheNextBootUncordonsIt(t *testing.T) {
	c := cordonClient(t, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a"}})
	signals := make(chan struct{}, 1)
	signals <- struct{}{}
	close(signals)
	ctx, cancel := context.WithCancel(context.Background())
	deps := Deps{Node: "node-a", Now: time.Now, ShutdownSignals: func(context.Context) (<-chan struct{}, error) {
		defer cancel()
		return signals, nil
	}}
	watchShutdown(ctx, c, deps)
	node := getNode(t, c)
	if !node.Spec.Unschedulable || node.Annotations[AnnotationShutdownCordon] == "" {
		t.Fatalf("node after the shutdown signal: %+v", node)
	}
	if done, err := UncordonAfterShutdown(context.Background(), c, "node-a"); !done || err != nil {
		t.Fatalf("uncordon = %v, %v", done, err)
	}
	node = getNode(t, c)
	if node.Spec.Unschedulable || node.Annotations[AnnotationShutdownCordon] != "" {
		t.Fatalf("node after the boot: %+v", node)
	}
}

func TestShutdownLeavesACordonOfSomeoneElse(t *testing.T) {
	c := cordonClient(t, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a"}, Spec: corev1.NodeSpec{Unschedulable: true}})
	if err := CordonForShutdown(context.Background(), c, "node-a", time.Now()); err != nil {
		t.Fatal(err)
	}
	if done, err := UncordonAfterShutdown(context.Background(), c, "node-a"); !done || err != nil {
		t.Fatalf("uncordon = %v, %v", done, err)
	}
	if node := getNode(t, c); !node.Spec.Unschedulable || node.Annotations[AnnotationShutdownCordon] != "" {
		t.Fatalf("a maintenance cordon must stay: %+v", node)
	}
}

func TestPrepareForShutdownLine(t *testing.T) {
	for line, want := range map[string]bool{
		"/org/freedesktop/login1: org.freedesktop.login1.Manager.PrepareForShutdown (true,)":  true,
		"/org/freedesktop/login1: org.freedesktop.login1.Manager.PrepareForShutdown (false,)": false,
		"/org/freedesktop/login1: org.freedesktop.login1.Manager.PrepareForSleep (true,)":     false,
	} {
		if got := isPrepareForShutdown(line); got != want {
			t.Errorf("%q = %v", line, got)
		}
	}
}
