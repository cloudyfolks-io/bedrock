package release

import (
	"encoding/json"
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const monitoringSourceDir = "manifests/71-kube-prometheus-stack"

func sourceObjects(t *testing.T) []*unstructured.Unstructured {
	t.Helper()
	objects, err := loadObjects(os.DirFS("../.."), monitoringSourceDir, "kube-prometheus-stack")
	if err != nil {
		t.Fatal(err)
	}
	return objects
}

type meteringRule struct{ record, expr string }

func meteringRules(t *testing.T) []meteringRule {
	t.Helper()
	rule := objectNamed(sourceObjects(t), "PrometheusRule", "bedrock-metering")
	if rule == nil {
		t.Fatal("missing PrometheusRule bedrock-metering")
	}
	groups, _, _ := unstructured.NestedSlice(rule.Object, "spec", "groups")
	if len(groups) != 1 {
		t.Fatalf("groups %v", groups)
	}
	group := groups[0].(map[string]any)
	if group["name"] != "bedrock.metering" || group["interval"] != "1m" {
		t.Fatalf("group %v", group)
	}
	var rules []meteringRule
	for _, item := range group["rules"].([]any) {
		entry := item.(map[string]any)
		rules = append(rules, meteringRule{record: entry["record"].(string), expr: entry["expr"].(string)})
	}
	return rules
}

var meteringSeries = []string{
	"bedrock:project_vm_running:count",
	"bedrock:project_vm_vcpu:sum",
	"bedrock:project_vm_memory_bytes:sum",
	"bedrock:project_volume_requested_bytes:sum",
	"bedrock:project_vm_cpu_usage_cores:rate5m",
	"bedrock:project_vm_network_receive_bytes:rate5m",
	"bedrock:project_vm_network_transmit_bytes:rate5m",
	"bedrock:project_vm_network_receive_bytes:increase1h",
	"bedrock:project_vm_network_transmit_bytes:increase1h",
	"bedrock:project_pod_network_transmit_bytes:increase1h",
	"bedrock:project_pod_network_receive_bytes:increase1h",
}

var sourceMetrics = []string{
	"kubevirt_vmi_info",
	"kubevirt_vmi_vcpu_seconds_total",
	"kubevirt_vmi_memory_domain_bytes",
	"kube_persistentvolumeclaim_resource_requests_storage_bytes",
	"kubevirt_vmi_cpu_usage_seconds_total",
	"kubevirt_vmi_network_receive_bytes_total",
	"kubevirt_vmi_network_transmit_bytes_total",
	"kube_namespace_labels",
	"kube_ovn_interface_rx_bytes",
	"kube_ovn_interface_tx_bytes",
}

var metricIdentifier = regexp.MustCompile(`\b(?:kubevirt_|kube_)[a-z0-9_]+`)

func TestMeteringRulesNameEverySeries(t *testing.T) {
	var got []string
	for _, rule := range meteringRules(t) {
		got = append(got, rule.record)
	}
	want := slices.Clone(meteringSeries)
	sort.Strings(got)
	sort.Strings(want)
	if !slices.Equal(got, want) {
		t.Fatalf("series %v", got)
	}
}

func TestMeteringHourlyNetworkRulesSumTheIncreaseOfEachSeries(t *testing.T) {
	want := map[string]string{
		"bedrock:project_vm_network_receive_bytes:increase1h":  "sum (increase(kubevirt_vmi_network_receive_bytes_total[1h]) * on (namespace)",
		"bedrock:project_vm_network_transmit_bytes:increase1h": "sum (increase(kubevirt_vmi_network_transmit_bytes_total[1h]) * on (namespace)",
	}
	seen := 0
	for _, rule := range meteringRules(t) {
		prefix, ok := want[rule.record]
		if !ok {
			continue
		}
		seen++
		if !strings.HasPrefix(rule.expr, prefix) {
			t.Errorf("%s does not take the increase before the sum: %s", rule.record, rule.expr)
		}
	}
	if seen != len(want) {
		t.Fatalf("found %d of %d hourly network rules", seen, len(want))
	}
}

func TestMeteringRulesAreProjectScoped(t *testing.T) {
	for _, rule := range meteringRules(t) {
		for _, part := range []string{`kube_namespace_labels{label_bedrock_cloudyfolks_io_project!=""}`, "group_left (tenant, project)"} {
			if !strings.Contains(rule.expr, part) {
				t.Errorf("%s lacks %s", rule.record, part)
			}
		}
		if !strings.HasSuffix(rule.expr, "by (tenant, project)") {
			t.Errorf("%s does not end in a by (tenant, project) aggregation", rule.record)
		}
	}
}

func TestMeteringRulesDoNotMatchNamespaceNames(t *testing.T) {
	for _, rule := range meteringRules(t) {
		for _, forbidden := range []string{"namespace=~", "namespace=", "namespace!=", "t-["} {
			if strings.Contains(rule.expr, forbidden) {
				t.Errorf("%s contains %s", rule.record, forbidden)
			}
		}
	}
}

func TestMeteringRulesUseKnownSourceMetrics(t *testing.T) {
	for _, rule := range meteringRules(t) {
		for _, metric := range metricIdentifier.FindAllString(rule.expr, -1) {
			if !slices.Contains(sourceMetrics, metric) {
				t.Errorf("%s uses %s", rule.record, metric)
			}
		}
	}
}

func TestMeteringRulesHaveNoComments(t *testing.T) {
	raw, err := os.ReadFile("../../" + monitoringSourceDir + "/10-bedrock-metering.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if regexp.MustCompile(`(?m)^\s*#`).Match(raw) {
		t.Fatal("comment line found")
	}
}

func TestMeteringRulesReachTheBuiltStack(t *testing.T) {
	bundle, _ := buildStack(t)
	if objectNamed(groupObjects(bundle, "kube-prometheus-stack"), "PrometheusRule", "bedrock-metering") == nil {
		t.Fatal("bedrock-metering is not in the built group")
	}
	if _, err := json.Marshal(bundle.Groups); err != nil {
		t.Fatal(err)
	}
}

func dashboardPanels(t *testing.T, name string) (map[string]any, []any) {
	t.Helper()
	config := objectNamed(sourceObjects(t), "ConfigMap", name)
	if config == nil {
		t.Fatalf("missing ConfigMap %s", name)
	}
	if config.GetLabels()["grafana_dashboard"] != "1" || config.GetNamespace() != "monitoring" {
		t.Fatalf("%s labels %v", name, config.GetLabels())
	}
	data, _, _ := unstructured.NestedStringMap(config.Object, "data")
	if len(data) != 1 {
		t.Fatalf("%s data keys %d", name, len(data))
	}
	for _, raw := range data {
		var parsed map[string]any
		if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return parsed, parsed["panels"].([]any)
	}
	return nil, nil
}

func dashboardExprs(t *testing.T) []string {
	t.Helper()
	var exprs []string
	for _, name := range []string{"bedrock-dashboard-vms", "bedrock-dashboard-tenants"} {
		parsed, panels := dashboardPanels(t, name)
		for _, item := range panels {
			for _, target := range item.(map[string]any)["targets"].([]any) {
				exprs = append(exprs, target.(map[string]any)["expr"].(string))
			}
		}
		templating, _ := parsed["templating"].(map[string]any)
		variables, _ := templating["list"].([]any)
		for _, item := range variables {
			exprs = append(exprs, item.(map[string]any)["query"].(map[string]any)["query"].(string))
		}
	}
	return exprs
}

func TestDashboardsAreValidAndLabelled(t *testing.T) {
	want := map[string]string{"bedrock-dashboard-vms": "bedrock-vms", "bedrock-dashboard-tenants": "bedrock-tenants"}
	seen := map[string]bool{}
	for name, uid := range want {
		parsed, panels := dashboardPanels(t, name)
		if parsed["uid"] != uid || seen[uid] {
			t.Errorf("%s uid %v", name, parsed["uid"])
		}
		seen[uid] = true
		if title, _ := parsed["title"].(string); !strings.HasPrefix(title, "Bedrock / ") {
			t.Errorf("%s title %q", name, title)
		}
		if parsed["schemaVersion"].(float64) < 39 || parsed["refresh"] != "1m" || parsed["time"].(map[string]any)["from"] != "now-6h" {
			t.Errorf("%s time settings", name)
		}
		for _, item := range panels {
			panel := item.(map[string]any)
			if panel["datasource"].(map[string]any)["uid"] != "prometheus" {
				t.Errorf("%s panel %v datasource", name, panel["title"])
			}
			for _, target := range panel["targets"].([]any) {
				entry := target.(map[string]any)
				if expr, _ := entry["expr"].(string); expr == "" {
					t.Errorf("%s panel %v has an empty expr", name, panel["title"])
				}
				if entry["datasource"].(map[string]any)["uid"] != "prometheus" {
					t.Errorf("%s panel %v target datasource", name, panel["title"])
				}
			}
		}
	}
}

func TestDashboardsUseKnownMetrics(t *testing.T) {
	allowed := append(slices.Clone(sourceMetrics), meteringSeries...)
	allowed = append(allowed,
		"kubevirt_vmi_vcpu_delay_seconds_total",
		"kubevirt_vmi_memory_resident_bytes",
		"kubevirt_vmi_storage_read_traffic_bytes_total",
		"kubevirt_vmi_storage_write_traffic_bytes_total",
		"kube_namespace_status_phase",
	)
	identifier := regexp.MustCompile(`\b(?:kubevirt_|kube_)[a-z0-9_]+|\bbedrock:[a-z0-9_:]+`)
	for _, expr := range dashboardExprs(t) {
		for _, metric := range identifier.FindAllString(expr, -1) {
			if !slices.Contains(allowed, metric) {
				t.Errorf("unknown metric %s in %s", metric, expr)
			}
		}
	}
}

func TestDashboardsSelectProjectsThroughTheNamespaceLabels(t *testing.T) {
	for _, expr := range dashboardExprs(t) {
		if strings.Contains(expr, "namespace=") || strings.Contains(expr, "namespace=~") {
			t.Errorf("namespace name matcher in %s", expr)
		}
	}
}

func TestKubeVirtServiceMonitorScrapesTheMetricsService(t *testing.T) {
	monitor := objectNamed(sourceObjects(t), "ServiceMonitor", "bedrock-kubevirt")
	if monitor == nil {
		t.Fatal("missing ServiceMonitor bedrock-kubevirt")
	}
	selector, _, _ := unstructured.NestedStringMap(monitor.Object, "spec", "selector", "matchLabels")
	namespaces, _, _ := unstructured.NestedStringSlice(monitor.Object, "spec", "namespaceSelector", "matchNames")
	endpoints, _, _ := unstructured.NestedSlice(monitor.Object, "spec", "endpoints")
	if selector["prometheus.kubevirt.io"] != "true" || !slices.Equal(namespaces, []string{"kubevirt"}) || len(endpoints) != 1 {
		t.Fatalf("selector %v namespaces %v endpoints %v", selector, namespaces, endpoints)
	}
	endpoint := endpoints[0].(map[string]any)
	if endpoint["port"] != "metrics" || endpoint["scheme"] != "https" || endpoint["honorLabels"] != true {
		t.Fatalf("endpoint %v", endpoint)
	}
}

func TestPodEgressRuleReadsTheReceivedBytesOfThePodInterfaces(t *testing.T) {
	prefix := `sum (label_replace(increase(kube_ovn_interface_rx_bytes[1h]), "namespace", "$1", "pod_namespace", "(.*)") * on (namespace)`
	for _, rule := range meteringRules(t) {
		if rule.record == "bedrock:project_pod_network_transmit_bytes:increase1h" {
			if !strings.HasPrefix(rule.expr, prefix) {
				t.Fatalf("expr %s", rule.expr)
			}
			return
		}
	}
	t.Fatal("no pod egress rule")
}

func TestPodIngressRuleReadsTheTransmittedBytesOfThePodInterfaces(t *testing.T) {
	prefix := `sum (label_replace(increase(kube_ovn_interface_tx_bytes[1h]), "namespace", "$1", "pod_namespace", "(.*)") * on (namespace)`
	for _, rule := range meteringRules(t) {
		if rule.record == "bedrock:project_pod_network_receive_bytes:increase1h" {
			if !strings.HasPrefix(rule.expr, prefix) {
				t.Fatalf("expr %s", rule.expr)
			}
			return
		}
	}
	t.Fatal("no pod ingress rule")
}

func TestFabricPingerServiceMonitorScrapesTheInterfaceCounters(t *testing.T) {
	monitor := objectNamed(sourceObjects(t), "ServiceMonitor", "bedrock-fabric-pinger")
	if monitor == nil {
		t.Fatal("missing ServiceMonitor bedrock-fabric-pinger")
	}
	selector, _, _ := unstructured.NestedStringMap(monitor.Object, "spec", "selector", "matchLabels")
	namespaces, _, _ := unstructured.NestedStringSlice(monitor.Object, "spec", "namespaceSelector", "matchNames")
	endpoints, _, _ := unstructured.NestedSlice(monitor.Object, "spec", "endpoints")
	if selector["app.kubernetes.io/name"] != "fabric-pinger" || !slices.Equal(namespaces, []string{"kube-system"}) || len(endpoints) != 1 {
		t.Fatalf("selector %v namespaces %v endpoints %v", selector, namespaces, endpoints)
	}
	endpoint := endpoints[0].(map[string]any)
	if endpoint["port"] != "metrics" || endpoint["honorLabels"] != true {
		t.Fatalf("endpoint %v", endpoint)
	}
}

func readerPolicy(t *testing.T) *unstructured.Unstructured {
	t.Helper()
	policy := objectNamed(sourceObjects(t), "NetworkPolicy", "bedrock-metrics-readers")
	if policy == nil {
		t.Fatal("missing NetworkPolicy bedrock-metrics-readers")
	}
	if policy.GetNamespace() != "monitoring" {
		t.Fatalf("namespace %q", policy.GetNamespace())
	}
	return policy
}

func TestReaderPolicySelectsPrometheusAndLoki(t *testing.T) {
	policy := readerPolicy(t)
	selector, _, _ := unstructured.NestedMap(policy.Object, "spec", "podSelector")
	if len(selector) != 1 {
		t.Fatalf("selector %v", selector)
	}
	expressions := selector["matchExpressions"].([]any)
	if len(expressions) != 1 {
		t.Fatalf("expressions %v", expressions)
	}
	expression := expressions[0].(map[string]any)
	values := toStringSlice(expression["values"].([]any))
	slices.Sort(values)
	if expression["key"] != "app.kubernetes.io/name" || expression["operator"] != "In" || !slices.Equal(values, []string{"loki", "prometheus"}) {
		t.Fatalf("expression %v", expression)
	}
	types, _, _ := unstructured.NestedStringSlice(policy.Object, "spec", "policyTypes")
	if !slices.Equal(types, []string{"Ingress"}) {
		t.Fatalf("policyTypes %v: egress must stay open", types)
	}
}

func TestReaderPolicyAllowsOnlyPlatformSources(t *testing.T) {
	rules, _, _ := unstructured.NestedSlice(readerPolicy(t).Object, "spec", "ingress")
	if len(rules) != 1 {
		t.Fatalf("ingress rules %v", rules)
	}
	rule := rules[0].(map[string]any)
	if _, restricted := rule["ports"]; restricted {
		t.Errorf("ports %v", rule["ports"])
	}
	var namespaces []string
	var blocks []string
	for _, item := range rule["from"].([]any) {
		peer := item.(map[string]any)
		if _, pods := peer["podSelector"]; pods {
			if !kuredPeer(peer) {
				t.Fatalf("peer %v: only kured in kube-system may read Prometheus", peer)
			}
			continue
		}
		if len(peer) != 1 {
			t.Fatalf("peer %v mixes selectors", peer)
		}
		if selector, ok := peer["namespaceSelector"].(map[string]any); ok {
			expressions := selector["matchExpressions"].([]any)
			if len(selector) != 1 || len(expressions) != 1 {
				t.Fatalf("namespace selector %v", selector)
			}
			expression := expressions[0].(map[string]any)
			if expression["key"] != "kubernetes.io/metadata.name" || expression["operator"] != "In" {
				t.Fatalf("namespace expression %v", expression)
			}
			namespaces = append(namespaces, toStringSlice(expression["values"].([]any))...)
		}
		if block, ok := peer["ipBlock"].(map[string]any); ok {
			if _, excepted := block["except"]; excepted {
				t.Errorf("ipBlock %v", block)
			}
			blocks = append(blocks, block["cidr"].(string))
		}
	}
	slices.Sort(namespaces)
	if !slices.Equal(namespaces, []string{"bedrock-system", "monitoring"}) {
		t.Errorf("namespaces %v", namespaces)
	}
	if !slices.Equal(blocks, []string{"${" + VarJoinCIDR + "}"}) {
		t.Errorf("ip blocks %v: the policy must take the join network of the cluster", blocks)
	}
}

// kuredPeer is the one pod peer of the reader policy: kured asks Prometheus
// for the reboot gate alerts.
func kuredPeer(peer map[string]any) bool {
	namespaces, _ := peer["namespaceSelector"].(map[string]any)
	pods, _ := peer["podSelector"].(map[string]any)
	namespaceLabels, _ := namespaces["matchLabels"].(map[string]any)
	podLabels, _ := pods["matchLabels"].(map[string]any)
	return len(peer) == 2 && len(namespaces) == 1 && len(pods) == 1 && len(namespaceLabels) == 1 && len(podLabels) == 1 &&
		namespaceLabels["kubernetes.io/metadata.name"] == "kube-system" && podLabels["app.kubernetes.io/name"] == "kured"
}

func toStringSlice(values []any) []string {
	out := make([]string, 0, len(values))
	for _, value := range values {
		out = append(out, value.(string))
	}
	return out
}

func TestReaderPolicyReachesTheBuiltStack(t *testing.T) {
	bundle, _ := buildStack(t)
	if objectNamed(groupObjects(bundle, "kube-prometheus-stack"), "NetworkPolicy", "bedrock-metrics-readers") == nil {
		t.Fatal("bedrock-metrics-readers is not in the built group")
	}
}
