package release

import (
	"strings"
	"testing"
)

// P4: a BGP session of a gateway node that goes down was visible only in
// the metric fabric_frr_bgp_peer_up; nothing alerted.
func TestFabricBGPAlertsReadThePeerMetricOfTheFRRAgent(t *testing.T) {
	alerts := alertsNamed(t, "bedrock-fabric-bgp")
	if alert, ok := alerts["FabricProviderUplinkDown"]; !ok || !strings.Contains(alert["expr"].(string), "bedrock_fabric_provider_uplink_down") {
		t.Errorf("FabricProviderUplinkDown: %v", alert)
	}
	for name, severity := range map[string]string{"FabricBGPPeerDown": "warning", "FabricBGPNodeIsolated": "critical"} {
		alert, ok := alerts[name]
		if !ok {
			t.Errorf("missing %s", name)
			continue
		}
		if expr := alert["expr"].(string); !strings.Contains(expr, "fabric_frr_bgp_peer_up") || !strings.Contains(expr, "== 0") {
			t.Errorf("%s: expr %q", name, expr)
		}
		if got := alert["labels"].(map[string]any)["severity"]; got != severity {
			t.Errorf("%s: severity %v, want %s", name, got, severity)
		}
	}
}

// TestFabricBGPAlertsFireOnADownSession evaluates the alerts with promtool.
func TestFabricBGPAlertsFireOnADownSession(t *testing.T) {
	promtoolRuleTest(t, "bedrock-fabric-bgp", "fabric-bgp.test.yaml")
}
