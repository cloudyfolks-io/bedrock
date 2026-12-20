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

func nodeOfBoot(bootID string, unschedulable bool) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "node-a"},
		Spec:       corev1.NodeSpec{Unschedulable: unschedulable},
		Status:     corev1.NodeStatus{NodeInfo: corev1.NodeSystemInfo{BootID: bootID}},
	}
}

func signalsOf(cancel context.CancelFunc, values ...bool) func(context.Context) (<-chan bool, error) {
	return func(context.Context) (<-chan bool, error) {
		defer cancel()
		signals := make(chan bool, len(values))
		for _, v := range values {
			signals <- v
		}
		close(signals)
		return signals, nil
	}
}

// S1-C F-shutdown-podstorm: while the kubelet refused pods during a
// shutdown, Traefik and ovn-central got their next pod on the same host
// at once; 1,700 Failed pods after two reboots. The cordon alone left 346
// in one reboot on lab.34 (DaemonSets tolerate it, ovn-central and
// fabric-controller tolerate every NoSchedule taint), so the agent also
// labels the node with its boot ID, and the policy bedrock-node-shutdown
// binds no pod to it.
func TestShutdownSignalMarksTheNodeAndTheNextBootTakesTheMarksOff(t *testing.T) {
	c := cordonClient(t, nodeOfBoot("boot-1", false))
	ctx, cancel := context.WithCancel(context.Background())
	watchShutdown(ctx, c, Deps{Node: "node-a", Now: time.Now, ShutdownSignals: signalsOf(cancel, true)})
	node := getNode(t, c)
	if !node.Spec.Unschedulable || node.Annotations[AnnotationShutdownCordon] == "" || node.Labels[LabelShuttingDown] != "boot-1" {
		t.Fatalf("node after the shutdown signal: %+v", node)
	}
	if done, err := UncordonAfterShutdown(context.Background(), c, "node-a"); !done || err != nil {
		t.Fatalf("uncordon = %v, %v", done, err)
	}
	node = getNode(t, c)
	if _, labelled := node.Labels[LabelShuttingDown]; node.Spec.Unschedulable || node.Annotations[AnnotationShutdownCordon] != "" || labelled {
		t.Fatalf("node after the boot: %+v", node)
	}
}

func TestShutdownLeavesACordonOfSomeoneElseAndLabelsTheNodeAllTheSame(t *testing.T) {
	c := cordonClient(t, nodeOfBoot("boot-1", true))
	if err := CordonForShutdown(context.Background(), c, "node-a", time.Now()); err != nil {
		t.Fatal(err)
	}
	if node := getNode(t, c); node.Labels[LabelShuttingDown] != "boot-1" || node.Annotations[AnnotationShutdownCordon] != "" {
		t.Fatalf("a cordoned node must get the label, not the cordon annotation: %+v", node)
	}
	if done, err := UncordonAfterShutdown(context.Background(), c, "node-a"); !done || err != nil {
		t.Fatalf("uncordon = %v, %v", done, err)
	}
	node := getNode(t, c)
	if _, labelled := node.Labels[LabelShuttingDown]; !node.Spec.Unschedulable || labelled {
		t.Fatalf("a maintenance cordon must stay, the label must go: %+v", node)
	}
}

// logind takes a shutdown back with PrepareForShutdown false; the kubelet
// admits pods again then, so the node must not stay marked.
func TestAShutdownTakenBackTakesTheMarksOff(t *testing.T) {
	c := cordonClient(t, nodeOfBoot("boot-1", false))
	ctx, cancel := context.WithCancel(context.Background())
	watchShutdown(ctx, c, Deps{Node: "node-a", Now: time.Now, ShutdownSignals: signalsOf(cancel, true, false)})
	node := getNode(t, c)
	if _, labelled := node.Labels[LabelShuttingDown]; node.Spec.Unschedulable || labelled {
		t.Fatalf("node after the shutdown was taken back: %+v", node)
	}
}

func TestPrepareForShutdownLine(t *testing.T) {
	type result struct{ active, ok bool }
	for line, want := range map[string]result{
		"/org/freedesktop/login1: org.freedesktop.login1.Manager.PrepareForShutdown (true,)":  {true, true},
		"/org/freedesktop/login1: org.freedesktop.login1.Manager.PrepareForShutdown (false,)": {false, true},
		"/org/freedesktop/login1: org.freedesktop.login1.Manager.PrepareForSleep (true,)":     {false, false},
	} {
		if active, ok := prepareForShutdown(line); active != want.active || ok != want.ok {
			t.Errorf("%q = %v, %v", line, active, ok)
		}
	}
}
