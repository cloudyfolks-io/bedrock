package release

import (
	"strconv"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// ovsOvnEnv returns the value of an environment variable of a container of the ovs-ovn DaemonSet.
func ovsOvnEnv(t *testing.T, objects []*unstructured.Unstructured, name string) string {
	t.Helper()
	for _, obj := range objects {
		if obj.GetKind() != "DaemonSet" || obj.GetName() != "ovs-ovn" {
			continue
		}
		containers, _, _ := unstructured.NestedSlice(obj.Object, "spec", "template", "spec", "containers")
		for _, container := range containers {
			envs, _, _ := unstructured.NestedSlice(container.(map[string]any), "env")
			for _, env := range envs {
				if fields := env.(map[string]any); fields["name"] == name {
					value, _ := fields["value"].(string)
					return value
				}
			}
		}
	}
	t.Fatalf("no %s in the ovs-ovn DaemonSet", name)
	return ""
}

// When the gateway host dies and it also served the SB database session of the host that takes over, the new
// gateway claims the port at once (BFD, about 3 s) but cannot commit it until ovn-controller notices the dead SB
// session. With the chart default of 10 s the gateway address was lost for 13.6 s on the simulator (S1-23a);
// the failover budget is 10 s.
func TestOVNControllerNoticesADeadSBServerWithinTheFailoverBudget(t *testing.T) {
	bundle, _ := buildReal(t, "fabric")
	value := ovsOvnEnv(t, groupObjects(bundle, "fabric"), "OVN_REMOTE_PROBE_INTERVAL")
	ms, err := strconv.Atoi(value)
	if err != nil {
		t.Fatalf("OVN_REMOTE_PROBE_INTERVAL %q: %v", value, err)
	}
	if ms <= 0 || ms > 5000 {
		t.Fatalf("OVN_REMOTE_PROBE_INTERVAL is %d ms; want 1..5000 so a gateway failover that loses the SB server stays within 10 s", ms)
	}
}
