package release

import (
	"strings"
	"testing"
	"time"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
)

func alertsNamed(t *testing.T, rule string) map[string]map[string]any {
	t.Helper()
	object := objectNamed(sourceObjects(t), "PrometheusRule", rule)
	if object == nil {
		t.Fatalf("missing PrometheusRule %s", rule)
	}
	out := map[string]map[string]any{}
	for _, alert := range alertsOf(t, object) {
		out[alert["alert"].(string)] = alert
	}
	return out
}

func TestEtcdMemberAlertsCoverQuorumLeaderAndStaleMembers(t *testing.T) {
	alerts := alertsNamed(t, "bedrock-etcd-members")
	for name, metric := range map[string]string{
		"EtcdNoLeader":                  "etcd_server_has_leader == 0",
		"EtcdInsufficientMembers":       "floor(max(bedrock_etcd_cluster_members) / 2) + 1",
		"EtcdMembersDown":               "etcd_network_active_peers",
		"EtcdHighNumberOfLeaderChanges": "etcd_server_leader_changes_seen_total",
		"EtcdMemberCountMismatch":       "bedrock_controller_hosts",
		"BedrockEtcdUnreachable":        "bedrock_host_etcd_healthy == 0",
		"BedrockEtcdMetricsUnavailable": "bedrock_etcd_metrics_up == 0",
	} {
		alert, ok := alerts[name]
		if !ok {
			t.Errorf("missing %s", name)
			continue
		}
		if expr := alert["expr"].(string); !strings.Contains(expr, metric) {
			t.Errorf("%s: expr %q lacks %q", name, expr, metric)
		}
	}
	// etcd counts a peer twice in etcd_network_active_peers on a member that
	// joined: the catch-up remote and the peer activate the same series, and
	// the remote never takes its count back. A member with every peer up must
	// not page, so a peer is up at any count above zero.
	if expr := alerts["EtcdMembersDown"]["expr"].(string); !strings.Contains(expr, "etcd_network_active_peers > 0") || strings.Contains(expr, "etcd_network_active_peers == 1") {
		t.Errorf("EtcdMembersDown must count a peer with any active connection: %q", expr)
	}
	if severity := alerts["EtcdInsufficientMembers"]["labels"].(map[string]any)["severity"]; severity != "critical" {
		t.Errorf("quorum loss severity %v", severity)
	}
	if expr := alerts["EtcdInsufficientMembers"]["expr"].(string); !strings.Contains(expr, "or vector(0)") {
		t.Errorf("a cluster with no leader anywhere must still alert: %q", expr)
	}
}

func TestOVNRaftAlertsUseTheFabricMonitorSeries(t *testing.T) {
	alerts := alertsNamed(t, "bedrock-ovn-raft")
	for name, metric := range map[string]string{
		"OVNDatabaseDown":               "kube_ovn_db_status == 0",
		"OVNRaftServerNotClusterMember": `server_status!="cluster member"`,
		"OVNRaftElectionsFrequent":      "kube_ovn_cluster_term",
	} {
		if alert, ok := alerts[name]; !ok || !strings.Contains(alert["expr"].(string), metric) {
			t.Errorf("%s: %v", name, alert)
		}
	}
}

func TestBackupTargetUnsetAlertsOnTheClusterCondition(t *testing.T) {
	alert, ok := alertsNamed(t, "bedrock-backup")["BedrockBackupTargetUnset"]
	if !ok || !strings.Contains(alert["expr"].(string), `type="BackupTargetConfigured"`) {
		t.Fatalf("alert %v", alert)
	}
}

func TestOVNBackupAlertsReadTheAgentMetrics(t *testing.T) {
	alerts := alertsNamed(t, "bedrock-backup")
	for name, metric := range map[string]string{
		"BedrockOVNBackupFailing": "bedrock_ovn_backup_failing == 1",
		"BedrockOVNBackupStale":   "bedrock_ovn_backup_last_success_timestamp_seconds > 0 and",
	} {
		alert, ok := alerts[name]
		if !ok {
			t.Errorf("missing alert %s", name)
			continue
		}
		if expr, _ := alert["expr"].(string); !strings.Contains(expr, metric) {
			t.Errorf("%s expr %q", name, expr)
		}
	}
}

func TestCertificateAlertsWarnAtThirtyDaysAndPageAtSeven(t *testing.T) {
	alerts := alertsNamed(t, "bedrock-certificates")
	for name, want := range map[string][2]string{
		"BedrockCertificateExpiringSoon":       {"< 30 * 24 * 3600", "warning"},
		"BedrockCertificateExpiresInSevenDays": {"< 7 * 24 * 3600", "critical"},
	} {
		alert, ok := alerts[name]
		if !ok {
			t.Errorf("missing alert %s", name)
			continue
		}
		expr, _ := alert["expr"].(string)
		if !strings.Contains(expr, "bedrock_certificate_not_after_timestamp_seconds - time() "+want[0]) {
			t.Errorf("%s expr %q", name, expr)
		}
		if severity := alert["labels"].(map[string]any)["severity"]; severity != want[1] {
			t.Errorf("%s severity %v", name, severity)
		}
	}
}

func TestCertificateRenewalStalledAlertFiresBetweenTheRenewalAndTheExpiryAlert(t *testing.T) {
	alert, ok := alertsNamed(t, "bedrock-certificates")["BedrockCertificateRenewalStalled"]
	if !ok {
		t.Fatal("missing alert BedrockCertificateRenewalStalled")
	}
	expr, _ := alert["expr"].(string)
	if !strings.Contains(expr, "bedrock_certificate_renewable_not_after_timestamp_seconds - time() < 45 * 24 * 3600") {
		t.Errorf("expr %q", expr)
	}
	if severity := alert["labels"].(map[string]any)["severity"]; severity != "warning" {
		t.Errorf("severity %v", severity)
	}
	if renew := platformv1.CertificateRenewBefore; renew <= 45*24*time.Hour {
		t.Errorf("the renewal starts at %s: the alert at 45 days must leave it time", renew)
	}
}

func TestFencingAlertsReadTheOperatorSeries(t *testing.T) {
	alerts := alertsNamed(t, "bedrock-fencing")
	for name, want := range map[string]struct{ metric, severity string }{
		"BedrockHostFencingAwaitingConfirmation": {`bedrock_host_fencing_phase{phase="AwaitingConfirmation"} == 1`, "critical"},
		"BedrockHostFencingFailed":               {"bedrock_host_fencing_failures > 0", "critical"},
		"BedrockHostFenced":                      {`bedrock_host_fencing_phase{phase=~"Isolating|Fenced|Recovering"}`, "warning"},
		"BedrockHostBMCUnverified":               {`type="BMCVerified"} == 0`, "warning"},
	} {
		alert, ok := alerts[name]
		if !ok {
			t.Errorf("missing alert %s", name)
			continue
		}
		if expr, _ := alert["expr"].(string); !strings.Contains(expr, want.metric) {
			t.Errorf("%s: expr %q lacks %q", name, expr, want.metric)
		}
		if severity := alert["labels"].(map[string]any)["severity"]; severity != want.severity {
			t.Errorf("%s: severity %v", name, severity)
		}
	}
}

func TestBackupTargetUnavailableAlertsOnTheClusterCondition(t *testing.T) {
	alert, ok := alertsNamed(t, "bedrock-backup")["BedrockBackupTargetUnavailable"]
	if !ok || !strings.Contains(alert["expr"].(string), `type="BackupTargetAvailable"} == 0`) {
		t.Fatalf("alert %v", alert)
	}
}
