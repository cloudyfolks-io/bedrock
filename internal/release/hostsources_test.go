package release

import (
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/event"
)

func addressedNode(name string, addresses ...corev1.NodeAddress) corev1.Node {
	return corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}, Status: corev1.NodeStatus{Addresses: addresses}}
}

func internalIP(address string) corev1.NodeAddress {
	return corev1.NodeAddress{Type: corev1.NodeInternalIP, Address: address}
}

// A three-node cluster: the host sources are the InternalIP of every node,
// not the management network and not the external or host names.
func TestHostSourcesAreTheInternalIPOfEveryNode(t *testing.T) {
	nodes := []corev1.Node{
		addressedNode("e2e-2", internalIP("10.0.0.13"), corev1.NodeAddress{Type: corev1.NodeHostName, Address: "e2e-2"}),
		addressedNode("e2e-0", internalIP("10.0.0.11"), corev1.NodeAddress{Type: corev1.NodeExternalIP, Address: "203.0.113.9"}),
		addressedNode("e2e-1", internalIP("10.0.0.12"), internalIP("fd00::12")),
		addressedNode("joining"),
		addressedNode("again", internalIP("10.0.0.11")),
		addressedNode("broken", internalIP("not-an-address")),
	}
	got := HostSources(nodes)
	want := []string{"10.0.0.11/32", "10.0.0.12/32", "10.0.0.13/32", "fd00::12/128"}
	if !slices.Equal(got, want) {
		t.Fatalf("host sources %v, want %v", got, want)
	}
	if got := HostSources(nil); len(got) != 0 {
		t.Fatalf("no nodes: %v", got)
	}
}

func TestNodeAddressesChangedIgnoresStatusHeartbeats(t *testing.T) {
	old := addressedNode("e2e-1", internalIP("10.0.0.12"))
	heartbeat := old.DeepCopy()
	heartbeat.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}
	moved := addressedNode("e2e-1", internalIP("10.0.0.22"))
	predicate := NodeAddressesChanged()
	if predicate.Update(event.UpdateEvent{ObjectOld: &old, ObjectNew: heartbeat}) {
		t.Fatal("a status update that keeps the addresses must not trigger")
	}
	if !predicate.Update(event.UpdateEvent{ObjectOld: &old, ObjectNew: &moved}) {
		t.Fatal("a new InternalIP must trigger")
	}
	if !predicate.Create(event.CreateEvent{Object: &moved}) || !predicate.Delete(event.DeleteEvent{Object: &moved}) {
		t.Fatal("a joining or leaving node must trigger")
	}
}
