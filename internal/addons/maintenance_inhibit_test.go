package addons

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	sigyaml "sigs.k8s.io/yaml"
)

// amMatcher is one Alertmanager matcher such as `alertname =~ "A|B"`.
type amMatcher struct {
	name, op, value string
}

var amMatcherPattern = regexp.MustCompile(`^\s*([a-zA-Z_][a-zA-Z0-9_]*)\s*(=~|!~|!=|=)\s*"(.*)"\s*$`)

func parseAMMatchers(t *testing.T, raw any) []amMatcher {
	t.Helper()
	var out []amMatcher
	items, _ := raw.([]any)
	for _, item := range items {
		parts := amMatcherPattern.FindStringSubmatch(item.(string))
		if parts == nil {
			t.Fatalf("matcher %q", item)
		}
		out = append(out, amMatcher{parts[1], parts[2], parts[3]})
	}
	return out
}

func (m amMatcher) matches(labels map[string]string) bool {
	value := labels[m.name]
	switch m.op {
	case "=":
		return value == m.value
	case "!=":
		return value != m.value
	}
	matched := regexp.MustCompile("^(?:" + m.value + ")$").MatchString(value)
	return matched == (m.op == "=~")
}

func matchAll(matchers []amMatcher, labels map[string]string) bool {
	for _, m := range matchers {
		if !m.matches(labels) {
			return false
		}
	}
	return true
}

// inhibited applies the inhibit rules of an Alertmanager configuration as
// Alertmanager does: a firing source alert mutes a target alert when both
// match their matchers and agree on the labels of equal (a missing label
// is the empty value).
func inhibited(t *testing.T, config map[string]any, firing []map[string]string, target map[string]string) bool {
	t.Helper()
	for _, item := range config["inhibit_rules"].([]any) {
		rule := item.(map[string]any)
		sources, targets := parseAMMatchers(t, rule["source_matchers"]), parseAMMatchers(t, rule["target_matchers"])
		if !matchAll(targets, target) {
			continue
		}
		equal, _ := rule["equal"].([]any)
	sources:
		for _, source := range firing {
			if !matchAll(sources, source) || matchAll(sources, target) {
				continue
			}
			for _, name := range equal {
				if source[name.(string)] != target[name.(string)] {
					continue sources
				}
			}
			return true
		}
	}
	return false
}

// During the maintenance of e2e-2 Alertmanager holds exactly the Ceph
// alerts that the maintenance of that one host explains, in both routing
// profiles.
func TestMaintenanceInhibitsOnlyWhatTheMaintenanceExplains(t *testing.T) {
	profiles := map[string]AlertmanagerTargets{
		"bedrock": {Default: "https://hooks.example.test/all"},
		"legacy": {
			RoutingProfile: "legacy", Warning: "https://hooks.example.test/warning", Critical: "https://hooks.example.test/critical",
			Info: "https://hooks.example.test/info", Heartbeat: "https://heartbeat.example.test/watchdog",
		},
	}
	maintenance := map[string]string{"alertname": "BedrockHostInMaintenance", "severity": "info", "name": "e2e-2", "host": "e2e-2"}
	alert := func(name, severity string, labels ...string) map[string]string {
		out := map[string]string{"alertname": name, "severity": severity, "namespace": "rook-ceph"}
		for i := 0; i+1 < len(labels); i += 2 {
			out[labels[i]] = labels[i+1]
		}
		return out
	}
	cases := map[string]struct {
		target map[string]string
		held   bool
	}{
		"an OSD of the host":                          {alert("CephOSDDown", "warning", "ceph_daemon", "osd.1", "host", "e2e-2"), true},
		"the monitor of the host":                     {alert("CephMonQuorumAtRisk", "warning", "ceph_daemon", "mon.h", "host", "e2e-2"), true},
		"PGs degraded":                                {alert("CephPGsNotClean", "warning"), true},
		"HEALTH_WARN of a host down":                  {alert("CephHealthWarning", "warning", "checks", "host-down"), true},
		"an OSD of another host":                      {alert("CephOSDDown", "warning", "ceph_daemon", "osd.2", "host", "e2e-1"), false},
		"an OSD without metadata":                     {alert("CephOSDDown", "warning", "ceph_daemon", "osd.7"), false},
		"the monitor of another host":                 {alert("CephMonQuorumAtRisk", "warning", "ceph_daemon", "mon.g", "host", "e2e-1"), false},
		"HEALTH_WARN with another check":              {alert("CephHealthWarning", "warning", "checks", "other"), false},
		"HEALTH_ERR":                                  {alert("CephHealthError", "critical"), false},
		"the monitor quorum lost":                     {alert("CephMonQuorumLost", "critical"), false},
		"PGs inactive":                                {alert("CephPGsNotActive", "critical"), false},
		"slow operations":                             {alert("CephSlowOps", "warning"), false},
		"an OSD full":                                 {alert("CephOSDFull", "critical"), false},
		"no Ceph metrics":                             {alert("CephMetricsAbsent", "warning"), false},
		"the maintenance stuck":                       {alert("BedrockHostMaintenanceStuck", "warning", "name", "e2e-2"), false},
		"the maintenance itself is not muted by kind": {maintenance, false},
		"storage with OSDs down":                      {alert("BedrockClusterConditionFalse", "warning", "namespace", "bedrock-system", "type", "StorageReady", "reason", "OSDsNotUp"), true},
		"storage for another reason":                  {alert("BedrockClusterConditionFalse", "warning", "namespace", "bedrock-system", "type", "StorageReady", "reason", "NotReady"), false},
		"another condition":                           {alert("BedrockClusterConditionFalse", "warning", "namespace", "bedrock-system", "type", "VirtualizationReady", "reason", "OSDsNotUp"), false},
		"the OSD Deployment":                          {alert("KubeDeploymentReplicasMismatch", "warning", "deployment", "rook-ceph-osd-1"), true},
		"the monitor Deployment":                      {alert("KubeDeploymentReplicasMismatch", "warning", "deployment", "rook-ceph-mon-h"), true},
		"the mgr Deployment":                          {alert("KubeDeploymentReplicasMismatch", "warning", "deployment", "rook-ceph-mgr-a"), false},
		"a Deployment elsewhere":                      {alert("KubeDeploymentReplicasMismatch", "warning", "namespace", "tenant-a", "deployment", "rook-ceph-osd-1"), false},
		"the Pending OSD pod":                         {alert("KubePodNotReady", "warning", "pod", "rook-ceph-osd-1-57cf77df46-n6xqm"), true},
		"a pod elsewhere":                             {alert("KubePodNotReady", "warning", "namespace", "kube-system", "pod", "coredns-1"), false},
		"the monitor budget":                          {alert("KubePdbNotEnoughHealthyPods", "warning", "poddisruptionbudget", "rook-ceph-mon-pdb"), true},
		"the mds budget":                              {alert("KubePdbNotEnoughHealthyPods", "warning", "poddisruptionbudget", "rook-ceph-mds-bedrock-fs"), false},
		"a crash looping OSD container":               {alert("KubePodCrashLooping", "warning", "pod", "rook-ceph-osd-2-abc"), false},
	}
	for profile, targets := range profiles {
		config, _ := alertmanagerFor(t, targets)
		for name, tc := range cases {
			if got := inhibited(t, config, []map[string]string{maintenance}, tc.target); got != tc.held {
				t.Errorf("%s: %s: held %v, want %v", profile, name, got, tc.held)
			}
			if inhibited(t, config, nil, tc.target) && tc.target["alertname"] != "BedrockHostInMaintenance" {
				t.Errorf("%s: %s: held without a maintenance", profile, name)
			}
		}
	}
}

func prometheusAlerts(t *testing.T, files ...string) map[string]map[string]any {
	t.Helper()
	out := map[string]map[string]any{}
	for _, file := range files {
		raw, err := os.ReadFile(filepath.Join("..", "..", "manifests", "71-kube-prometheus-stack", file))
		if err != nil {
			t.Fatal(err)
		}
		var rule struct {
			Spec struct {
				Groups []struct {
					Rules []map[string]any `json:"rules"`
				} `json:"groups"`
			} `json:"spec"`
		}
		if err := sigyaml.Unmarshal(raw, &rule); err != nil {
			t.Fatal(err)
		}
		for _, group := range rule.Spec.Groups {
			for _, alert := range group.Rules {
				if name, ok := alert["alert"].(string); ok {
					out[name] = alert
				}
			}
		}
	}
	return out
}

// The operator ends a maintenance when ceph status says the host is back.
// The alerts it held (CephOSDDown, CephMonQuorumAtRisk, StorageReady)
// resolve a scrape and an evaluation later, StorageReady up to two
// minutes later: on the lab they were active, not inhibited, for 20 s to
// 80 s after the maintenance ended. The source must keep firing longer.
func TestMaintenanceInhibitionOutlastsTheMaintenance(t *testing.T) {
	source := prometheusAlerts(t, "41-bedrock-alerts.yaml")["BedrockHostInMaintenance"]
	value, _ := source["keep_firing_for"].(string)
	keep, err := time.ParseDuration(value)
	if err != nil || keep < 5*time.Minute {
		t.Fatalf("BedrockHostInMaintenance keep_firing_for %q, want at least 5m", value)
	}
}

// The inhibit rules name labels that the alert rules must carry: the
// source alert fires at once with the label host, the per-host Ceph alerts
// carry host from the Ceph metadata (and still fire without it), and
// CephHealthWarning says with checks whether a host down explains it.
func TestMaintenanceInhibitRulesMatchTheAlertRules(t *testing.T) {
	alerts := prometheusAlerts(t, "40-ceph-alerts.yaml", "41-bedrock-alerts.yaml")
	source, ok := alerts["BedrockHostInMaintenance"]
	if !ok {
		t.Fatal("missing BedrockHostInMaintenance")
	}
	if source["for"] != nil || source["labels"].(map[string]any)["severity"] != "info" {
		t.Errorf("the source fires at once, as info: %v", source)
	}
	if expr := source["expr"].(string); !strings.Contains(expr, "bedrock_host_maintenance_phase_start_timestamp_seconds") || !strings.Contains(expr, `"host", "$1", "name"`) || !strings.Contains(expr, "max by (name)") {
		t.Errorf("source expr %q", expr)
	}
	for name, metadata := range map[string]string{"CephOSDDown": "ceph_osd_metadata", "CephMonQuorumAtRisk": "ceph_mon_metadata"} {
		expr := alerts[name]["expr"].(string)
		if !strings.Contains(expr, "group_left(host)") || !strings.Contains(expr, `label_replace(`+metadata+`, "host", "$1", "hostname", "(.*)")`) || !strings.Contains(expr, "unless on(ceph_daemon) "+metadata) || !strings.Contains(expr, "topk by (ceph_daemon) (1,") {
			t.Errorf("%s: expr %q", name, expr)
		}
	}
	health := alerts["CephHealthWarning"]["expr"].(string)
	if !strings.Contains(health, `"checks", "host-down"`) || !strings.Contains(health, `"checks", "other"`) {
		t.Errorf("CephHealthWarning: %q", health)
	}
	for _, check := range []string{"OSD_DOWN", "OSD_HOST_DOWN", "PG_DEGRADED", "MON_DOWN", "OSD_FLAGS"} {
		if !strings.Contains(health, check) {
			t.Errorf("CephHealthWarning: a host down explains %s", check)
		}
	}
	for _, check := range []string{"PG_AVAILABILITY", "SLOW_OPS", "OSDMAP_FLAGS", "RECENT_CRASH"} {
		if strings.Contains(health, check) {
			t.Errorf("CephHealthWarning: %s is not explained by a host down", check)
		}
	}
	// The Kubernetes alerts come from the rules of the kube-prometheus-stack
	// chart.
	charted, err := filepath.Glob(filepath.Join("..", "..", "charts", "kube-prometheus-stack", "templates", "prometheus", "rules-1.14", "*.yaml"))
	if err != nil || len(charted) == 0 {
		t.Fatalf("chart rules %v %v", charted, err)
	}
	alertLine := regexp.MustCompile(`(?m)^\s*- alert: (\w+)\s*$`)
	for _, file := range charted {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, match := range alertLine.FindAllStringSubmatch(string(raw), -1) {
			alerts[match[1]] = map[string]any{}
		}
	}
	for _, rule := range maintenanceInhibitRules() {
		for _, matcher := range append(rule["source_matchers"].([]string), rule["target_matchers"].([]string)...) {
			parts := amMatcherPattern.FindStringSubmatch(matcher)
			if parts[1] != "alertname" {
				continue
			}
			for _, name := range strings.Split(parts[3], "|") {
				if _, ok := alerts[name]; !ok {
					t.Errorf("inhibit rule names the unknown alert %s", name)
				}
			}
		}
	}
}
