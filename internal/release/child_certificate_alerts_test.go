package release

import (
	"strings"
	"testing"
	"time"
)

func TestChildClusterCertificateAlertsWarnAtThirtyDaysAndPageAtSeven(t *testing.T) {
	alerts := alertsNamed(t, "bedrock-certificates")
	for name, want := range map[string][2]string{
		"BedrockClusterCertificateExpiringSoon":       {"bedrock_cluster_certificate_not_after_timestamp_seconds - time() < 30 * 24 * 3600", "warning"},
		"BedrockClusterCertificateExpiresInSevenDays": {"bedrock_cluster_certificate_not_after_timestamp_seconds - time() < 7 * 24 * 3600", "critical"},
	} {
		alert, ok := alerts[name]
		if !ok {
			t.Errorf("missing alert %s", name)
			continue
		}
		if expr, _ := alert["expr"].(string); !strings.Contains(expr, want[0]) {
			t.Errorf("%s expr %q", name, expr)
		}
		if severity := alert["labels"].(map[string]any)["severity"]; severity != want[1] {
			t.Errorf("%s severity %v", name, severity)
		}
	}
}

func TestChildClusterRenewalStalledAlertLeavesTheRenewalItsTime(t *testing.T) {
	alert, ok := alertsNamed(t, "bedrock-certificates")["BedrockClusterCertificateRenewalStalled"]
	if !ok {
		t.Fatal("missing alert BedrockClusterCertificateRenewalStalled")
	}
	expr, _ := alert["expr"].(string)
	for _, part := range []string{
		`bedrock_cluster_certificate_not_after_timestamp_seconds{kind!="CA"} - time() < 45 * 24 * 3600`,
		"time() - bedrock_cluster_certificate_renewal_phase_start_timestamp_seconds > 2 * 3600",
	} {
		if !strings.Contains(expr, part) {
			t.Errorf("expr %q lacks %q", expr, part)
		}
	}
	// clusters.CertificateRenewBefore (internal/clusters pins it; the
	// package imports release, so the value is repeated here).
	if renew := 60 * 24 * time.Hour; renew <= 45*24*time.Hour {
		t.Errorf("the renewal starts at %s: the alert at 45 days must leave it time", renew)
	}
}

func TestOVNTLSAlertsWatchTheKeptKeyTheRotationAndTheRenewal(t *testing.T) {
	alerts := alertsNamed(t, "bedrock-certificates")
	for name, want := range map[string]string{
		"BedrockOVNTLSCAKeyMissing":    "bedrock_ovn_tls_ca_key_kept == 0",
		"BedrockOVNTLSRotationStalled": "time() - bedrock_ovn_tls_rotation_phase_start_timestamp_seconds > 2 * 3600",
		"BedrockOVNTLSRenewalStalled":  `bedrock_ovn_tls_certificate_not_after_timestamp_seconds{certificate="leaf"} - time() < 395 * 24 * 3600`,
	} {
		alert, ok := alerts[name]
		if !ok {
			t.Errorf("missing alert %s", name)
			continue
		}
		if expr, _ := alert["expr"].(string); expr != want {
			t.Errorf("%s expr %q", name, expr)
		}
	}
	// network.OVNLeafRenewBefore is 425 days: the alert at 395 leaves the
	// renewal a month.
	if renew, alert := 425*24*time.Hour, 395*24*time.Hour; renew-alert < 30*24*time.Hour {
		t.Error("the alert must leave the renewal a month")
	}
}
