package release

import (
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
	if expr, _ := ceph["expr"].(string); !strings.Contains(expr, "max(ceph_health_status) > 0") || !strings.Contains(expr, "absent(ceph_health_status)") {
		t.Errorf("ceph gate expr %q", expr)
	}
}

func TestKuredRendersThePrometheusGate(t *testing.T) {
	bundle, _ := buildReal(t, "kured")
	daemonSet := objectNamed(groupObjects(bundle, "kured"), "DaemonSet", "kured")
	if daemonSet == nil {
		t.Fatal("missing DaemonSet kured")
	}
	raw, _ := yaml.Marshal(daemonSet.Object)
	for _, want := range []string{"--prometheus-url=http://prometheus-operated.monitoring.svc:9090", "--alert-filter-regexp=^BedrockRebootBlocked.*$", "--alert-filter-match-only=true", "--alert-firing-only=true", "--concurrency=1", "--lock-release-delay=5m"} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("kured lacks %s", want)
		}
	}
}
