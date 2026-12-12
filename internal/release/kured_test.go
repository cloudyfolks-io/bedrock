package release

import (
	"encoding/json"
	"os"
	"regexp"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

func kuredConfiguration(t *testing.T) map[string]any {
	t.Helper()
	raw, err := os.ReadFile("../../release/values/kured.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var values map[string]any
	if err := yaml.Unmarshal(raw, &values); err != nil {
		t.Fatal(err)
	}
	return values["configuration"].(map[string]any)
}

func TestKuredRebootsOneHostAtATimeAndAsksPrometheus(t *testing.T) {
	config := kuredConfiguration(t)
	if config["concurrency"] != float64(1) {
		t.Errorf("concurrency %v", config["concurrency"])
	}
	if config["prometheusUrl"] != "http://prometheus-operated.monitoring.svc:9090" {
		t.Errorf("prometheusUrl %v", config["prometheusUrl"])
	}
	if config["alertFilterMatchOnly"] != true || config["alertFiringOnly"] != true {
		t.Errorf("kured must block only on the firing gate alerts: %v", config)
	}
	if config["lockReleaseDelay"] == nil || config["lockReleaseDelay"] == "0" {
		t.Errorf("lockReleaseDelay %v", config["lockReleaseDelay"])
	}
	// The Prometheus gate runs before the lock and lags Ceph by a scrape:
	// on the 3-node lab e2e-2 rebooted in that gap. The reboot itself
	// waits for a fresh check of the operator.
	// kured enters only the mount namespace of the host; the gate reads
	// kubelet.conf, whose server is https://localhost:6443 on a controller,
	// so it must also run in the network namespace of the host.
	if config["rebootCommand"] != "/usr/bin/nsenter -t 1 -n -u -- /usr/local/bin/bedrock reboot-gate -- /bin/systemctl reboot" {
		t.Errorf("rebootCommand %v", config["rebootCommand"])
	}
}

// kured 1.23 takes the lock and drains the host before its reboot command:
// a refusal of the post-drain gate left e2e-2 drained for 15 minutes and
// kured did it again every period. The sentinel command runs before the
// lock, in the network and hostname of the host like the reboot command.
// The chart passes it only when the sentinel is not mounted from the host.
func TestKuredAsksTheOperatorBeforeTheLock(t *testing.T) {
	config := kuredConfiguration(t)
	if config["rebootSentinelCommand"] != "/usr/bin/nsenter -t 1 -n -u -- /usr/local/bin/bedrock reboot-gate --check" {
		t.Errorf("rebootSentinelCommand %v", config["rebootSentinelCommand"])
	}
	if config["useRebootSentinelHostPath"] != false {
		t.Errorf("useRebootSentinelHostPath %v: the chart drops the sentinel command with the hostPath sentinel", config["useRebootSentinelHostPath"])
	}
	bundle, _ := buildReal(t, "kured")
	daemonSet := objectNamed(groupObjects(bundle, "kured"), "DaemonSet", "kured")
	if daemonSet == nil {
		t.Fatal("missing DaemonSet kured")
	}
	raw, _ := json.Marshal(daemonSet.Object)
	if !strings.Contains(string(raw), `"--reboot-sentinel-command=/usr/bin/nsenter -t 1 -n -u -- /usr/local/bin/bedrock reboot-gate --check"`) {
		t.Errorf("kured lacks the sentinel command: %s", raw)
	}
}

func TestKuredFilterMatchesTheRebootGateAlerts(t *testing.T) {
	filter := regexp.MustCompile(kuredConfiguration(t)["alertFilterRegexp"].(string))
	gate := alertsNamed(t, "bedrock-reboot-gate")
	if len(gate) == 0 {
		t.Fatal("no reboot gate alert")
	}
	for name, alert := range gate {
		if !filter.MatchString(name) {
			t.Errorf("%s does not match the kured filter %s", name, filter)
		}
		labels := alert["labels"].(map[string]any)
		if labels["purpose"] != "reboot-gate" {
			t.Errorf("%s: labels %v", name, labels)
		}
		if alert["for"] != nil {
			t.Errorf("%s must fire at once: for %v", name, alert["for"])
		}
	}
	for _, object := range ruleObjects(t, alertRuleSources...) {
		for _, alert := range alertsOf(t, object) {
			name := alert["alert"].(string)
			if _, inGate := gate[name]; !inGate && filter.MatchString(name) {
				t.Errorf("%s matches the kured filter but is not a gate alert", name)
			}
		}
	}
	ceph := gate["BedrockRebootBlockedByCeph"]
	// The gate holds for 2 minutes after Ceph was last not HEALTH_OK, so
	// a host does not reboot while the previous one still recovers.
	if expr, _ := ceph["expr"].(string); !strings.Contains(expr, "max(max_over_time(ceph_health_status[2m])) > 0") || !strings.Contains(expr, "absent(ceph_health_status)") {
		t.Errorf("ceph gate expr %q", expr)
	}
}

func TestKuredRendersThePrometheusGate(t *testing.T) {
	bundle, _ := buildReal(t, "kured")
	daemonSet := objectNamed(groupObjects(bundle, "kured"), "DaemonSet", "kured")
	if daemonSet == nil {
		t.Fatal("missing DaemonSet kured")
	}
	// JSON, not YAML: the YAML encoder folds the long reboot command.
	raw, _ := json.Marshal(daemonSet.Object)
	for _, want := range []string{"--prometheus-url=http://prometheus-operated.monitoring.svc:9090", "--alert-filter-regexp=^BedrockRebootBlocked.*$", "--alert-filter-match-only=true", "--alert-firing-only=true", "--concurrency=1", "--lock-release-delay=5m", "--reboot-command=/usr/bin/nsenter -t 1 -n -u -- /usr/local/bin/bedrock reboot-gate -- /bin/systemctl reboot"} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("kured lacks %s", want)
		}
	}
}
