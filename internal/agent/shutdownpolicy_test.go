package agent

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"
)

const nodeShutdownPolicy = "../../manifests/90-bedrock/node-shutdown-policy.yaml"

func installNodeShutdownPolicy(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	raw, err := os.ReadFile(nodeShutdownPolicy)
	if err != nil {
		t.Fatal(err)
	}
	docs := strings.Split(string(raw), "\n---\n")
	var policy admissionregistrationv1.ValidatingAdmissionPolicy
	var binding admissionregistrationv1.ValidatingAdmissionPolicyBinding
	if err := yaml.UnmarshalStrict([]byte(docs[0]), &policy); err != nil {
		t.Fatal(err)
	}
	if err := yaml.UnmarshalStrict([]byte(docs[1]), &binding); err != nil {
		t.Fatal(err)
	}
	for _, obj := range []client.Object{&policy, &binding} {
		if err := k8sClient.Create(ctx, obj); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = k8sClient.Delete(ctx, obj) })
	}
}

func shutdownTestNode(t *testing.T, name, bootID string) {
	t.Helper()
	ctx := context.Background()
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}}
	if err := k8sClient.Create(ctx, node); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, node) })
	setBootID(t, name, bootID)
}

func setBootID(t *testing.T, name, bootID string) {
	t.Helper()
	var node corev1.Node
	if err := k8sClient.Get(context.Background(), client.ObjectKey{Name: name}, &node); err != nil {
		t.Fatal(err)
	}
	node.Status.NodeInfo.BootID = bootID
	if err := k8sClient.Status().Update(context.Background(), &node); err != nil {
		t.Fatal(err)
	}
}

// bindNewPod makes a pod and binds it to the node as the scheduler does; it
// returns the error of the binding.
func bindNewPod(t *testing.T, node string) error {
	t.Helper()
	ctx := context.Background()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", GenerateName: "shutdown-"},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "pause"}}},
	}
	if err := k8sClient.Create(ctx, pod); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, pod, client.GracePeriodSeconds(0)) })
	return k8sClient.SubResource("binding").Create(ctx, pod, &corev1.Binding{
		ObjectMeta: metav1.ObjectMeta{Namespace: pod.Namespace, Name: pod.Name},
		Target:     corev1.ObjectReference{Kind: "Node", Name: node},
	})
}

func eventually(t *testing.T, what string, condition func() bool) {
	t.Helper()
	err := wait.PollUntilContextTimeout(context.Background(), 200*time.Millisecond, 45*time.Second, true, func(context.Context) (bool, error) {
		return condition(), nil
	})
	if err != nil {
		t.Fatalf("%s: not in time", what)
	}
}

// lab.34: with the cordon alone, one plain reboot left 346 Failed pods
// (fabric-controller 136, Traefik 119, ovn-central 70): their controllers
// bound the next pod to the host that shut down, and its kubelet refused
// it. With the label of the agent, the policy bedrock-node-shutdown binds no
// pod to that node until it boots again.
func TestNoPodIsBoundToANodeThatShutsDown(t *testing.T) {
	ctx := context.Background()
	installNodeShutdownPolicy(t)
	shutdownTestNode(t, "shutdown-a", "boot-1")
	shutdownTestNode(t, "shutdown-b", "boot-7")

	if err := CordonForShutdown(ctx, k8sClient, "shutdown-a", time.Now()); err != nil {
		t.Fatal(err)
	}
	eventually(t, "a binding to the node that shuts down is refused", func() bool { return bindNewPod(t, "shutdown-a") != nil })
	err := bindNewPod(t, "shutdown-a")
	if !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), "shutdown-a is shutting down") {
		t.Fatalf("binding to the node that shuts down: %v", err)
	}
	if err := bindNewPod(t, "shutdown-b"); err != nil {
		t.Fatalf("another node must take pods: %v", err)
	}

	// The host boots again: the kubelet reports a new boot ID, so a label
	// that stayed behind refuses nothing, and the agent takes it off.
	setBootID(t, "shutdown-a", "boot-2")
	eventually(t, "a binding after the boot passes", func() bool { return bindNewPod(t, "shutdown-a") == nil })
	if done, err := UncordonAfterShutdown(ctx, k8sClient, "shutdown-a"); !done || err != nil {
		t.Fatalf("uncordon = %v, %v", done, err)
	}
	var node corev1.Node
	if err := k8sClient.Get(ctx, client.ObjectKey{Name: "shutdown-a"}, &node); err != nil {
		t.Fatal(err)
	}
	if _, labelled := node.Labels[LabelShuttingDown]; labelled || node.Spec.Unschedulable {
		t.Fatalf("node after the boot: %+v", node)
	}
}
