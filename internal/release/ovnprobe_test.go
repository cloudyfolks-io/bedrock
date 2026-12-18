package release

import (
	"os"
	"strconv"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"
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
// gateway claims the port at once (BFD) but forwards for it only once ovn-controller drops the dead SB session:
// the inactivity probe idles for one interval and waits for one more. On the simulator (S1-B, SB leader and
// gateway on the dead host) the loss was 7.4 to 13 s with 5 s, up to 5.9 s with 2 s and up to 3.4 s with 1 s;
// the BGP gateway failover budget is 5 s.
func TestOVNControllerNoticesADeadSBServerWithinTheFailoverBudget(t *testing.T) {
	bundle, _ := buildReal(t, "fabric")
	value := ovsOvnEnv(t, groupObjects(bundle, "fabric"), "OVN_REMOTE_PROBE_INTERVAL")
	ms, err := strconv.Atoi(value)
	if err != nil {
		t.Fatalf("OVN_REMOTE_PROBE_INTERVAL %q: %v", value, err)
	}
	if ms <= 0 || ms > 1000 {
		t.Fatalf("OVN_REMOTE_PROBE_INTERVAL is %d ms; want 1..1000 so a gateway failover that loses the SB server stays within 5 s", ms)
	}
}

// The commit of the new gateway waits for a new raft leader when the dead host held the SB leader. The
// election timer of the cluster was 5 s; 2 s keeps the election within the failover budget. The Fabric v1.2.8
// chart passes central.electionTimer to the leader checker (OVN_ELECTION_TIMER); the v1.2.7 chart ignores it.
func TestOVNCentralElectsANewLeaderWithinTheFailoverBudget(t *testing.T) {
	raw, err := os.ReadFile("../../release/values/fabric.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var values struct {
		Central struct {
			ElectionTimer int `json:"electionTimer"`
		} `json:"central"`
	}
	if err := yaml.Unmarshal(raw, &values); err != nil {
		t.Fatal(err)
	}
	if ms := values.Central.ElectionTimer; ms <= 0 || ms > 1000 {
		t.Fatalf("central.electionTimer is %d ms; want 1..1000 (0 keeps the 5 s timer of the cluster)", ms)
	}
}
