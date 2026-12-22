package addons

import (
	"context"
	"crypto/rand"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	sigyaml "sigs.k8s.io/yaml"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
)

func TestAuditConfigMapFollowsTheSetting(t *testing.T) {
	metadata, err := AuditConfigMap("Metadata")
	if err != nil {
		t.Fatal(err)
	}
	full, err := AuditConfigMap("RequestResponse")
	if err != nil {
		t.Fatal(err)
	}
	if metadata.Name != "bedrock-audit-policy" || metadata.Namespace != "bedrock-system" {
		t.Fatalf("object %s/%s", metadata.Namespace, metadata.Name)
	}
	a, b := strings.Split(metadata.Data["policy.yaml"], "\n"), strings.Split(full.Data["policy.yaml"], "\n")
	if len(a) != len(b) {
		t.Fatalf("policies differ in length: %d %d", len(a), len(b))
	}
	differing := 0
	for i := range a {
		if a[i] != b[i] {
			differing++
		}
	}
	if differing != 1 {
		t.Fatalf("the policies differ in %d lines, want the read rule only", differing)
	}
}

func TestAuditConfigMapRejectsAnInvalidLevel(t *testing.T) {
	if config, err := AuditConfigMap("Everything"); err == nil || config != nil {
		t.Fatalf("got %v %v", config, err)
	}
}

func alertmanagerConfig(t *testing.T, url string) map[string]any {
	t.Helper()
	secret, err := AlertmanagerSecret(AlertmanagerTargets{Default: url})
	if err != nil {
		t.Fatal(err)
	}
	var config map[string]any
	if err := sigyaml.Unmarshal(secret.Data["alertmanager.yaml"], &config); err != nil {
		t.Fatal(err)
	}
	return config
}

func receiverNames(config map[string]any) []string {
	var names []string
	for _, item := range config["receivers"].([]any) {
		names = append(names, item.(map[string]any)["name"].(string))
	}
	return names
}

func TestAlertmanagerSecretWithoutAWebhookRoutesToNull(t *testing.T) {
	config := alertmanagerConfig(t, "")
	if config["route"].(map[string]any)["receiver"] != "null" {
		t.Fatalf("route %v", config["route"])
	}
	if names := receiverNames(config); len(names) != 1 || names[0] != "null" {
		t.Fatalf("receivers %v", names)
	}
}

func TestAlertmanagerSecretWithAWebhook(t *testing.T) {
	config := alertmanagerConfig(t, "https://hooks.example.test/alert")
	route := config["route"].(map[string]any)
	if route["receiver"] != "bedrock-webhook" || route["group_wait"] != "30s" || route["group_interval"] != "5m" || route["repeat_interval"] != "12h" {
		t.Fatalf("route %v", route)
	}
	for _, item := range config["receivers"].([]any) {
		receiver := item.(map[string]any)
		if receiver["name"] != "bedrock-webhook" {
			continue
		}
		hook := receiver["webhook_configs"].([]any)[0].(map[string]any)
		if hook["url"] != "https://hooks.example.test/alert" || hook["send_resolved"] != true {
			t.Fatalf("hook %v", hook)
		}
		return
	}
	t.Fatal("no bedrock-webhook receiver")
}

func alertmanagerFor(t *testing.T, targets AlertmanagerTargets) (map[string]any, map[string]map[string]any) {
	t.Helper()
	secret, err := AlertmanagerSecret(targets)
	if err != nil {
		t.Fatal(err)
	}
	var config map[string]any
	if err := sigyaml.Unmarshal(secret.Data["alertmanager.yaml"], &config); err != nil {
		t.Fatal(err)
	}
	receivers := map[string]map[string]any{}
	for _, item := range config["receivers"].([]any) {
		receiver := item.(map[string]any)
		receivers[receiver["name"].(string)] = receiver
	}
	return config, receivers
}

func routeFor(config map[string]any, matcher string) map[string]any {
	for _, item := range config["route"].(map[string]any)["routes"].([]any) {
		route := item.(map[string]any)
		for _, m := range route["matchers"].([]any) {
			if m == matcher {
				return route
			}
		}
	}
	return nil
}

func TestAlertmanagerSecretSendsWatchdogAndInfoInhibitorToNullWithoutAHeartbeat(t *testing.T) {
	for _, url := range []string{"", "https://hooks.example.test/alert"} {
		config, _ := alertmanagerFor(t, AlertmanagerTargets{Default: url})
		for _, matcher := range []string{`alertname = "Watchdog"`, `alertname = "InfoInhibitor"`} {
			route := routeFor(config, matcher)
			if route == nil || route["receiver"] != "null" {
				t.Errorf("url %q matcher %s: route %v", url, matcher, route)
			}
		}
		if routeFor(config, `severity = "critical"`) != nil || routeFor(config, `severity = "warning"`) != nil {
			t.Errorf("url %q: severity routes without targets", url)
		}
	}
}

func TestAlertmanagerSecretRoutesBySeverityAndKeepsTheDefaultAsFallback(t *testing.T) {
	config, receivers := alertmanagerFor(t, AlertmanagerTargets{Default: "https://hooks.example.test/all", Critical: "https://hooks.example.test/critical", Warning: "https://hooks.example.test/warning"})
	if config["route"].(map[string]any)["receiver"] != "bedrock-webhook" {
		t.Fatalf("route %v", config["route"])
	}
	for matcher, want := range map[string]string{`severity = "critical"`: "bedrock-critical", `severity = "warning"`: "bedrock-warning"} {
		route := routeFor(config, matcher)
		if route == nil || route["receiver"] != want {
			t.Errorf("%s: route %v", matcher, route)
		}
	}
	hook := receivers["bedrock-critical"]["webhook_configs"].([]any)[0].(map[string]any)
	if hook["url"] != "https://hooks.example.test/critical" {
		t.Errorf("hook %v", hook)
	}
	only, _ := alertmanagerFor(t, AlertmanagerTargets{Default: "https://hooks.example.test/all", Critical: "https://hooks.example.test/critical"})
	if routeFor(only, `severity = "warning"`) != nil {
		t.Error("warning has a route without a warning target")
	}
}

func TestAlertmanagerSecretPostsTheWatchdogToTheHeartbeat(t *testing.T) {
	config, receivers := alertmanagerFor(t, AlertmanagerTargets{Heartbeat: "https://hc.example.test/ping/abc"})
	route := routeFor(config, `alertname = "Watchdog"`)
	if route == nil || route["receiver"] != "bedrock-heartbeat" || route["repeat_interval"] != "1m" || route["group_wait"] != "0s" {
		t.Fatalf("route %v", route)
	}
	hook := receivers["bedrock-heartbeat"]["webhook_configs"].([]any)[0].(map[string]any)
	if hook["url"] != "https://hc.example.test/ping/abc" || hook["send_resolved"] != false {
		t.Fatalf("hook %v", hook)
	}
	if config["route"].(map[string]any)["receiver"] != "null" {
		t.Fatalf("default receiver %v", config["route"])
	}
}

func TestAlertmanagerTargetsDropInvalidOptionalURLs(t *testing.T) {
	got := alertmanagerTargets(map[string]string{"alertmanager.critical-webhook-url": "not a url", "alertmanager.warning-webhook-url": "https://hooks.example.test/w", "alertmanager.heartbeat-url": "ftp://x"})
	if got.Critical != "" || got.Heartbeat != "" || got.Warning != "https://hooks.example.test/w" {
		t.Fatalf("got %+v", got)
	}
}

func newObservability(t *testing.T) (*ObservabilityReconciler, client.Client) {
	t.Helper()
	c := newClient(t)
	resetObservability(t, c)
	t.Cleanup(func() { resetObservability(t, c) })
	return &ObservabilityReconciler{Client: c, Random: rand.Reader}, c
}

func resetObservability(t *testing.T, c client.Client) {
	t.Helper()
	ctx := context.Background()
	resetAddonsAndSettings(t, c)
	for _, obj := range []client.Object{
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "monitoring", Name: "bedrock-grafana-admin"}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "monitoring", Name: "bedrock-alertmanager-config"}},
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "bedrock-system", Name: "bedrock-audit-policy"}},
	} {
		_ = c.Delete(ctx, obj)
	}
}

func runObservability(t *testing.T, r *ObservabilityReconciler) error {
	t.Helper()
	_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "observability"}})
	return err
}

func grafanaPassword(t *testing.T, c client.Client) string {
	t.Helper()
	var secret corev1.Secret
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: "monitoring", Name: "bedrock-grafana-admin"}, &secret); err != nil {
		t.Fatal(err)
	}
	return string(secret.Data["admin-password"])
}

func TestGrafanaAdminSecretIsCreatedOnce(t *testing.T) {
	r, c := newObservability(t)
	if err := runObservability(t, r); err != nil {
		t.Fatal(err)
	}
	first := grafanaPassword(t, c)
	if len(first) != 24 {
		t.Fatalf("password length %d", len(first))
	}
	for _, char := range first {
		if !strings.ContainsRune(passwordAlphabet, char) {
			t.Fatalf("character %q outside the alphabet", char)
		}
	}
	if err := runObservability(t, r); err != nil {
		t.Fatal(err)
	}
	if grafanaPassword(t, c) != first {
		t.Fatal("the password changed")
	}
	if err := c.Delete(context.Background(), &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "monitoring", Name: "bedrock-grafana-admin"}}); err != nil {
		t.Fatal(err)
	}
	if err := runObservability(t, r); err != nil {
		t.Fatal(err)
	}
	if second := grafanaPassword(t, c); second == first || len(second) != 24 {
		t.Fatalf("new password %q", second)
	}
}

func TestObservabilityAppliesAfterASettingChange(t *testing.T) {
	r, c := newObservability(t)
	ctx := context.Background()
	if err := runObservability(t, r); err != nil {
		t.Fatal(err)
	}
	setSetting(t, c, "audit.level", "RequestResponse")
	setSetting(t, c, "alertmanager.webhook-url", "http://hooks.example.test:9000/alerts")
	if err := runObservability(t, r); err != nil {
		t.Fatal(err)
	}
	var config corev1.ConfigMap
	if err := c.Get(ctx, client.ObjectKey{Namespace: "bedrock-system", Name: "bedrock-audit-policy"}, &config); err != nil {
		t.Fatal(err)
	}
	expected, _ := AuditConfigMap("RequestResponse")
	if config.Data["policy.yaml"] != expected.Data["policy.yaml"] {
		t.Error("the audit policy did not follow the setting")
	}
	var secret corev1.Secret
	if err := c.Get(ctx, client.ObjectKey{Namespace: "monitoring", Name: "bedrock-alertmanager-config"}, &secret); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(secret.Data["alertmanager.yaml"]), "http://hooks.example.test:9000/alerts") {
		t.Error("the alertmanager secret did not follow the setting")
	}
}

func removeMonitoringNamespace(t *testing.T, c client.Client) {
	t.Helper()
	ctx := context.Background()
	t.Cleanup(func() {
		_ = c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "monitoring"}})
	})
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "monitoring"}}
	if err := c.Delete(ctx, namespace); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(namespace), namespace); err != nil {
		t.Fatal(err)
	}
	namespace.Spec.Finalizers = nil
	if err := c.SubResource("finalize").Update(ctx, namespace); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(namespace), namespace); !apierrors.IsNotFound(err) {
		t.Fatalf("namespace monitoring is still there: %v", err)
	}
}

func TestObservabilityCreatesMonitoringNamespace(t *testing.T) {
	r, c := newObservability(t)
	removeMonitoringNamespace(t, c)
	if err := runObservability(t, r); err != nil {
		t.Fatal(err)
	}
	var namespace corev1.Namespace
	if err := c.Get(context.Background(), client.ObjectKey{Name: "monitoring"}, &namespace); err != nil {
		t.Fatalf("namespace monitoring: %v", err)
	}
	if grafanaPassword(t, c) == "" {
		t.Fatal("the Grafana admin Secret has no password")
	}
}

type missingMonitoring struct{ client.Client }

type namespaced interface{ GetNamespace() *string }

func (m missingMonitoring) Apply(ctx context.Context, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
	if ns, ok := obj.(namespaced); ok && ns.GetNamespace() != nil && *ns.GetNamespace() == "monitoring" {
		return apierrors.NewNotFound(schema.GroupResource{Resource: "namespaces"}, "monitoring")
	}
	return m.Client.Apply(ctx, obj, opts...)
}

func (m missingMonitoring) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if obj.GetNamespace() == "monitoring" {
		return apierrors.NewNotFound(schema.GroupResource{Resource: "namespaces"}, "monitoring")
	}
	return m.Client.Create(ctx, obj, opts...)
}

func TestObservabilityDoesNotWaitForTheMonitoringNamespace(t *testing.T) {
	r, c := newObservability(t)
	r.Client = missingMonitoring{c}
	err := runObservability(t, r)
	if err == nil || !strings.Contains(err.Error(), "monitoring") {
		t.Fatalf("error %v", err)
	}
	var config corev1.ConfigMap
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: "bedrock-system", Name: "bedrock-audit-policy"}, &config); err != nil {
		t.Fatalf("the audit ConfigMap is missing: %v", err)
	}
}

func webhookCondition(t *testing.T, c client.Client) metav1.Condition {
	t.Helper()
	var setting platformv1.Setting
	if err := c.Get(context.Background(), client.ObjectKey{Name: "alertmanager.webhook-url"}, &setting); err != nil {
		t.Fatal(err)
	}
	found := meta.FindStatusCondition(setting.Status.Conditions, "AlertmanagerWebhook")
	if found == nil {
		t.Fatal("no AlertmanagerWebhook condition")
	}
	return *found
}

func TestObservabilityKeepsTheLastValidWebhookForAnInvalidURL(t *testing.T) {
	r, c := newObservability(t)
	ctx := context.Background()
	setSetting(t, c, "alertmanager.webhook-url", "https://hooks.example.test/alert")
	if err := runObservability(t, r); err != nil {
		t.Fatal(err)
	}
	if got := webhookCondition(t, c); got.Status != metav1.ConditionTrue {
		t.Fatalf("condition %+v", got)
	}
	var setting platformv1.Setting
	if err := c.Get(ctx, client.ObjectKey{Name: "alertmanager.webhook-url"}, &setting); err != nil {
		t.Fatal(err)
	}
	setting.Spec.Value = "hooks.example.test/alert?token=s3cr3t-token"
	if err := c.Update(ctx, &setting); err != nil {
		t.Fatal(err)
	}
	if err := runObservability(t, r); err != nil {
		t.Fatal(err)
	}
	var secret corev1.Secret
	if err := c.Get(ctx, client.ObjectKey{Namespace: "monitoring", Name: "bedrock-alertmanager-config"}, &secret); err != nil {
		t.Fatal(err)
	}
	config := string(secret.Data["alertmanager.yaml"])
	if !strings.Contains(config, "https://hooks.example.test/alert") || strings.Contains(config, "s3cr3t-token") {
		t.Fatalf("the last valid config was not kept: %s", config)
	}
	got := webhookCondition(t, c)
	if got.Status != metav1.ConditionFalse || got.Reason != "InvalidURL" || strings.Contains(got.Message, "s3cr3t-token") {
		t.Fatalf("condition %+v", got)
	}
}

func TestObservabilityAppliesTheNullRouteWhenTheFirstURLIsInvalid(t *testing.T) {
	r, c := newObservability(t)
	setSetting(t, c, "alertmanager.webhook-url", "hooks.example.test/alert?token=s3cr3t-token")
	if err := runObservability(t, r); err != nil {
		t.Fatal(err)
	}
	var secret corev1.Secret
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: "monitoring", Name: "bedrock-alertmanager-config"}, &secret); err != nil {
		t.Fatalf("Alertmanager has no config: %v", err)
	}
	config := string(secret.Data["alertmanager.yaml"])
	if strings.Contains(config, "s3cr3t-token") || strings.Contains(config, "bedrock-webhook") || !strings.Contains(config, "receiver: \"null\"") {
		t.Fatalf("config %s", config)
	}
	if got := webhookCondition(t, c); got.Status != metav1.ConditionFalse || got.Reason != "InvalidURL" {
		t.Fatalf("condition %+v", got)
	}
}
