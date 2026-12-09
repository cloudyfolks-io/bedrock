package addons

import (
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	sigyaml "sigs.k8s.io/yaml"

	"github.com/cloudyfolks-io/bedrock/api/v1alpha1"
)

func TestAlertmanagerMailsCriticalAndWarningAlertsAndKeepsTheWebhooks(t *testing.T) {
	email := &EmailTarget{To: "ops@example.test, oncall@example.test", Smarthost: "smtp.example.test:587", From: "bedrock@example.test", Username: "bedrock", Password: "s3cret", RequireTLS: true}
	config, receivers := alertmanagerFor(t, AlertmanagerTargets{Default: "https://hooks.example.test/alert", Email: email})
	global := config["global"].(map[string]any)
	if global["smtp_smarthost"] != "smtp.example.test:587" || global["smtp_from"] != "bedrock@example.test" || global["smtp_require_tls"] != true || global["smtp_auth_username"] != "bedrock" || global["smtp_auth_password"] != "s3cret" {
		t.Fatalf("global %v", global)
	}
	mail := receivers[emailReceiver]["email_configs"].([]any)[0].(map[string]any)
	if mail["to"] != email.To || mail["send_resolved"] != true {
		t.Fatalf("email receiver %v", receivers[emailReceiver])
	}
	route := routeFor(config, `severity =~ "critical|warning"`)
	if route == nil || route["receiver"] != emailReceiver || route["continue"] != true {
		t.Fatalf("email route %v: it must continue so the webhooks still get the alert", route)
	}
	if config["route"].(map[string]any)["receiver"] != "bedrock-webhook" {
		t.Fatalf("default receiver %v", config["route"])
	}
}

func TestAlertmanagerMailWithoutALoginSendsNoAuth(t *testing.T) {
	config, _ := alertmanagerFor(t, AlertmanagerTargets{Email: &EmailTarget{To: "ops@example.test", Smarthost: "smtp.example.test:25", From: "bedrock@example.test"}})
	global := config["global"].(map[string]any)
	if _, ok := global["smtp_auth_username"]; ok || global["smtp_require_tls"] != false {
		t.Fatalf("global %v", global)
	}
	if config["route"].(map[string]any)["receiver"] != "null" {
		t.Fatalf("without a webhook the default receiver stays null, mail goes through its own route")
	}
}

func TestAlertmanagerSendsTheRebootGateToNull(t *testing.T) {
	for _, targets := range []AlertmanagerTargets{{}, {Default: "https://hooks.example.test/alert", Email: &EmailTarget{To: "a@example.test", Smarthost: "s:25", From: "b@example.test"}}} {
		config, _ := alertmanagerFor(t, targets)
		gate := routeFor(config, `purpose = "reboot-gate"`)
		if gate == nil || gate["receiver"] != "null" {
			t.Fatalf("reboot gate route %v", gate)
		}
		routes := config["route"].(map[string]any)["routes"].([]any)
		for i, item := range routes {
			if item.(map[string]any)["receiver"] == emailReceiver && i < 3 {
				t.Fatalf("the mail route must come after the null routes: %v", routes)
			}
		}
	}
}

func TestAlertmanagerTargetsNeedACompleteMailRoute(t *testing.T) {
	if targets := alertmanagerTargets(map[string]string{"alertmanager.email-to": "ops@example.test", "alertmanager.smtp-smarthost": "smtp.example.test:587"}); targets.Email != nil {
		t.Fatalf("no sender: %+v", targets.Email)
	}
	if targets := alertmanagerTargets(map[string]string{"alertmanager.email-to": "not a mail", "alertmanager.smtp-smarthost": "smtp.example.test:587", "alertmanager.smtp-from": "b@example.test"}); targets.Email != nil {
		t.Fatalf("invalid address: %+v", targets.Email)
	}
	targets := alertmanagerTargets(map[string]string{"alertmanager.email-to": "ops@example.test", "alertmanager.smtp-smarthost": "smtp.example.test:587", "alertmanager.smtp-from": "b@example.test", "alertmanager.smtp-require-tls": "true"})
	if targets.Email == nil || !targets.Email.RequireTLS {
		t.Fatalf("email %+v", targets.Email)
	}
	if targets := alertmanagerTargets(map[string]string{"alertmanager.routing-profile": "legacy", "alertmanager.email-to": "ops@example.test", "alertmanager.smtp-smarthost": "smtp.example.test:587", "alertmanager.smtp-from": "b@example.test"}); targets.Email != nil {
		t.Fatal("the legacy profile keeps its own receivers")
	}
}

func TestObservabilityMailsWithTheSMTPLoginFromTheSecret(t *testing.T) {
	r, c := newObservability(t)
	ctx := context.Background()
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "bedrock-system", Name: "smtp-login"}, Data: map[string][]byte{"username": []byte("mailer"), "password": []byte("pw")}}
	if err := c.Create(ctx, secret); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Delete(ctx, secret) })
	setSetting(t, c, "alertmanager.email-to", "ops@example.test")
	if err := runObservability(t, r); err != nil {
		t.Fatal(err)
	}
	assertEmailCondition(t, c, metav1.ConditionFalse, "Incomplete")
	setSetting(t, c, "alertmanager.smtp-smarthost", "smtp.example.test:587")
	setSetting(t, c, "alertmanager.smtp-from", "bedrock@example.test")
	setSetting(t, c, "alertmanager.smtp-credentials-secret", "smtp-login")
	if err := runObservability(t, r); err != nil {
		t.Fatal(err)
	}
	assertEmailCondition(t, c, metav1.ConditionTrue, "Applied")
	var config corev1.Secret
	if err := c.Get(ctx, client.ObjectKey{Namespace: "monitoring", Name: "bedrock-alertmanager-config"}, &config); err != nil {
		t.Fatal(err)
	}
	var parsed map[string]any
	if err := sigyaml.Unmarshal(config.Data["alertmanager.yaml"], &parsed); err != nil {
		t.Fatal(err)
	}
	global, _ := parsed["global"].(map[string]any)
	if global["smtp_auth_username"] != "mailer" || global["smtp_auth_password"] != "pw" || !strings.Contains(string(config.Data["alertmanager.yaml"]), "ops@example.test") {
		t.Fatalf("config %s", config.Data["alertmanager.yaml"])
	}
}

func assertEmailCondition(t *testing.T, c client.Client, status metav1.ConditionStatus, reason string) {
	t.Helper()
	var setting v1alpha1.Setting
	if err := c.Get(context.Background(), client.ObjectKey{Name: "alertmanager.email-to"}, &setting); err != nil {
		t.Fatal(err)
	}
	condition := meta.FindStatusCondition(setting.Status.Conditions, conditionEmail)
	if condition == nil || condition.Status != status || condition.Reason != reason {
		t.Fatalf("condition %+v, want %s %s", condition, status, reason)
	}
}
