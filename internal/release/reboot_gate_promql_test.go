package release

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"sigs.k8s.io/yaml"
)

// TestRebootGateLetsTheHostInMaintenanceReboot evaluates the alert
// BedrockRebootBlockedByCeph with promtool. kured reboots no host while it
// fires, and a host in maintenance keeps Ceph HEALTH_WARN on purpose (its
// monitor and OSDs are down, noout is set), so the alert must stay quiet
// while exactly one host is InMaintenance and only a host down explains
// the Ceph checks; anything else still holds the reboots.
func TestRebootGateLetsTheHostInMaintenanceReboot(t *testing.T) {
	promtoolRuleTest(t, "bedrock-reboot-gate", "reboot-gate.test.yaml")
}

// TestCephMonitorAlertsNameTheHostOfTheRookPod evaluates the monitor host
// (bedrock:ceph_mon_host:info) and CephMonQuorumAtRisk with promtool. After
// a monitor replacement the active mgr exports the hostnames of
// ceph_mon_metadata in the old rank order (round 6: mon.c and mon.d
// swapped), so the alert takes the host from the Node of the Rook pod of
// the monitor, and from the last Node of its pod while the pod is Pending
// (the monitor of a host in maintenance); without a pod it fires without
// host.
func TestCephMonitorAlertsNameTheHostOfTheRookPod(t *testing.T) {
	promtoolRuleTest(t, "bedrock-ceph", "ceph-mon-host.test.yaml")
}

// promtoolRuleTest runs the promtool unit tests of testdata/<cases> on the
// groups of the PrometheusRule <name> of the built stack.
func promtoolRuleTest(t *testing.T, name, casesFile string) {
	t.Helper()
	if _, err := exec.LookPath("docker"); err != nil {
		t.Fatalf("docker is required to run promtool from the Prometheus image: %v", err)
	}
	bundle, _ := buildStack(t)
	image, err := prometheusImage(bundle.Images)
	if err != nil {
		t.Fatal(err)
	}
	rule := objectNamed(groupObjects(bundle, "kube-prometheus-stack"), "PrometheusRule", name)
	if rule == nil {
		t.Fatalf("the built stack has no PrometheusRule %s", name)
	}
	groups, _ := rule.Object["spec"].(map[string]any)["groups"].([]any)
	// The cases check the expression and the labels, not the texts.
	for _, group := range groups {
		for _, rule := range group.(map[string]any)["rules"].([]any) {
			delete(rule.(map[string]any), "annotations")
		}
	}
	rules, err := yaml.Marshal(map[string]any{"groups": groups})
	if err != nil {
		t.Fatal(err)
	}
	cases, err := os.ReadFile(filepath.Join("testdata", casesFile))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for name, content := range map[string][]byte{"rules.yaml": rules, casesFile: cases} {
		if err := os.WriteFile(filepath.Join(dir, name), content, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	command := promtoolCommand(dir, image)
	command.Args[len(command.Args)-1] = casesFile
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("promtool %s: %v\n%s", image, err, output)
	}
}
