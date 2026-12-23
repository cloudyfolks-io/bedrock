package addons

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	sigyaml "sigs.k8s.io/yaml"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/audit"
	"github.com/cloudyfolks-io/bedrock/internal/release"
	"github.com/cloudyfolks-io/bedrock/internal/settings"
	"github.com/cloudyfolks-io/bedrock/internal/ssa"
)

const (
	monitoringNamespace      = "monitoring"
	alertmanagerSecret       = "bedrock-alertmanager-config"
	alertmanagerKey          = "alertmanager.yaml"
	grafanaAdminSecret       = "bedrock-grafana-admin"
	webhookSetting           = "alertmanager.webhook-url"
	criticalSetting          = "alertmanager.critical-webhook-url"
	warningSetting           = "alertmanager.warning-webhook-url"
	heartbeatSetting         = "alertmanager.heartbeat-url"
	infoSetting              = "alertmanager.info-webhook-url"
	heartbeatProxySetting    = "alertmanager.heartbeat-proxy-url"
	routingProfileSetting    = "alertmanager.routing-profile"
	conditionWebhook         = "AlertmanagerWebhook"
	conditionEmail           = "AlertmanagerEmail"
	alertmanagerInputsDigest = "bedrock.cloudyfolks.io/alertmanager-inputs-sha256"
	passwordLength           = 24
	passwordAlphabet         = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
)

var secretTypeMeta = metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"}

func AuditConfigMap(level string) (*corev1.ConfigMap, error) {
	policy, err := audit.Policy(level)
	if err != nil {
		return nil, err
	}
	return &corev1.ConfigMap{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"},
		ObjectMeta: metav1.ObjectMeta{
			Namespace: release.SystemNamespace,
			Name:      audit.ConfigMapName,
			Labels:    map[string]string{commonv1.LabelKind: "Setting", commonv1.LabelName: "audit.level"},
		},
		Data: map[string]string{audit.PolicyFile: string(policy)},
	}, nil
}

type AlertmanagerTargets struct {
	Default        string
	Critical       string
	Warning        string
	Heartbeat      string
	Info           string
	HeartbeatProxy string
	RoutingProfile string
	Email          *EmailTarget
}

// EmailTarget is the SMTP route for critical and warning alerts.
type EmailTarget struct {
	To         string
	Smarthost  string
	From       string
	Username   string
	Password   string
	RequireTLS bool
}

const emailReceiver = "bedrock-email"

func webhookReceiver(name, url string, resolved bool) map[string]any {
	return map[string]any{"name": name, "webhook_configs": []map[string]any{{"url": url, "send_resolved": resolved}}}
}

func alertmanagerRoutes(targets AlertmanagerTargets) []map[string]any {
	watchdog := map[string]any{"receiver": "null", "matchers": []string{`alertname = "Watchdog"`}}
	if targets.Heartbeat != "" {
		watchdog = map[string]any{"receiver": "bedrock-heartbeat", "matchers": []string{`alertname = "Watchdog"`}, "group_wait": "0s", "group_interval": "1m", "repeat_interval": "1m"}
	}
	routes := []map[string]any{watchdog, {"receiver": "null", "matchers": []string{`alertname = "InfoInhibitor"`}}}
	if targets.Email != nil {
		routes = append(routes, map[string]any{"receiver": emailReceiver, "matchers": []string{`severity =~ "critical|warning"`}, "continue": true})
	}
	if targets.Critical != "" {
		routes = append(routes, map[string]any{"receiver": "bedrock-critical", "matchers": []string{`severity = "critical"`}})
	}
	if targets.Warning != "" {
		routes = append(routes, map[string]any{"receiver": "bedrock-warning", "matchers": []string{`severity = "warning"`}})
	}
	return routes
}

// maintenanceInhibitRules hold the Ceph alerts that the planned
// maintenance of one host explains while BedrockHostInMaintenance fires
// for it (docs/alerts.md#bedrockhostinmaintenance):
//
//   - CephOSDDown and CephMonQuorumAtRisk of that host (label host): the
//     maintenance stops its OSDs and its monitor. The same alerts of any
//     other host still fire.
//   - CephPGsNotClean: every PG with a copy on the host is undersized for
//     the whole maintenance. A cause that the maintenance does not explain
//     fires its own alert: an OSD or monitor of another host down,
//     PGs not active, full OSDs, HEALTH_ERR.
//   - CephHealthWarning with checks="host-down": every Ceph check is one
//     that a host down explains (OSD_DOWN, OSD_HOST_DOWN, PG_DEGRADED,
//     MON_DOWN, OSD_FLAGS for the noout flags). Any other check makes it
//     checks="other", which still fires.
//   - BedrockClusterConditionFalse of StorageReady with the reason
//     OSDsNotUp: the OSDs of the host are down.
//   - The Kubernetes alerts on the Deployments, pods and the
//     PodDisruptionBudgets of the Ceph monitors and OSDs in rook-ceph: Rook
//     pins each to its host, so their pods stay Pending on the cordoned
//     Node. The Ceph alerts above still name a monitor or OSD of another
//     host that is down.
//
// CephHealthError, CephMonQuorumLost, CephPGsNotActive, CephSlowOps and
// the capacity alerts are never held. BedrockHostMaintenanceStuck catches
// a maintenance that never ends.
func maintenanceInhibitRules() []map[string]any {
	source := []string{`alertname = "BedrockHostInMaintenance"`}
	return []map[string]any{
		{"source_matchers": source, "target_matchers": []string{`alertname =~ "CephOSDDown|CephMonQuorumAtRisk"`}, "equal": []string{"host"}},
		{"source_matchers": source, "target_matchers": []string{`alertname = "CephPGsNotClean"`}},
		{"source_matchers": source, "target_matchers": []string{`alertname = "CephHealthWarning"`, `checks = "host-down"`}},
		{"source_matchers": source, "target_matchers": []string{`alertname = "BedrockClusterConditionFalse"`, `type = "StorageReady"`, `reason = "OSDsNotUp"`}},
		{"source_matchers": source, "target_matchers": []string{`alertname =~ "KubeDeploymentReplicasMismatch|KubeDeploymentRolloutStuck"`, `namespace = "rook-ceph"`, `deployment =~ "rook-ceph-(mon|osd)-.+"`}},
		{"source_matchers": source, "target_matchers": []string{`alertname = "KubePodNotReady"`, `namespace = "rook-ceph"`, `pod =~ "rook-ceph-(mon|osd)-.+"`}},
		{"source_matchers": source, "target_matchers": []string{`alertname = "KubePdbNotEnoughHealthyPods"`, `namespace = "rook-ceph"`, `poddisruptionbudget =~ "rook-ceph-(mon|osd).*"`}},
	}
}

func standardAlertmanagerConfig(targets AlertmanagerTargets) map[string]any {
	receiver := "null"
	receivers := []map[string]any{{"name": "null"}}
	if targets.Default != "" {
		receiver = "bedrock-webhook"
		receivers = append(receivers, webhookReceiver("bedrock-webhook", targets.Default, true))
	}
	if targets.Critical != "" {
		receivers = append(receivers, webhookReceiver("bedrock-critical", targets.Critical, true))
	}
	if targets.Warning != "" {
		receivers = append(receivers, webhookReceiver("bedrock-warning", targets.Warning, true))
	}
	if targets.Heartbeat != "" {
		receivers = append(receivers, webhookReceiver("bedrock-heartbeat", targets.Heartbeat, false))
	}
	config := map[string]any{
		"route": map[string]any{
			"receiver":        receiver,
			"group_by":        []string{"alertname", "namespace"},
			"group_wait":      "30s",
			"group_interval":  "5m",
			"repeat_interval": "12h",
			"routes":          alertmanagerRoutes(targets),
		},
		"receivers":     receivers,
		"inhibit_rules": append([]map[string]any{{"source_matchers": []string{`severity = "critical"`}, "target_matchers": []string{`severity = "warning"`}, "equal": []string{"alertname", "namespace"}}}, maintenanceInhibitRules()...),
	}
	if email := targets.Email; email != nil {
		global := map[string]any{"smtp_smarthost": email.Smarthost, "smtp_from": email.From, "smtp_require_tls": email.RequireTLS}
		if email.Username != "" {
			global["smtp_auth_username"] = email.Username
			global["smtp_auth_password"] = email.Password
		}
		config["global"] = global
		config["receivers"] = append(receivers, map[string]any{"name": emailReceiver, "email_configs": []map[string]any{{"to": email.To, "send_resolved": true}}})
	}
	return config
}

func AlertmanagerSecret(targets AlertmanagerTargets) (*corev1.Secret, error) {
	var config map[string]any
	switch targets.RoutingProfile {
	case "", "bedrock":
		config = standardAlertmanagerConfig(targets)
	case "legacy":
		if err := validateLegacyAlertmanagerTargets(targets); err != nil {
			return nil, err
		}
		config = legacyAlertmanagerConfig(targets)
	default:
		return nil, errors.New("unknown Alertmanager routing profile")
	}
	raw, err := sigyaml.Marshal(config)
	if err != nil {
		return nil, err
	}
	return &corev1.Secret{
		TypeMeta: secretTypeMeta,
		ObjectMeta: metav1.ObjectMeta{
			Namespace: monitoringNamespace,
			Name:      alertmanagerSecret,
			Labels:    map[string]string{commonv1.LabelKind: "Setting", commonv1.LabelName: "alertmanager.webhook-url"},
		},
		Data: map[string][]byte{alertmanagerKey: raw},
	}, nil
}

func GrafanaAdminSecret(random io.Reader) (*corev1.Secret, error) {
	password, err := randomPassword(random)
	if err != nil {
		return nil, err
	}
	return &corev1.Secret{
		TypeMeta: secretTypeMeta,
		ObjectMeta: metav1.ObjectMeta{
			Namespace: monitoringNamespace,
			Name:      grafanaAdminSecret,
			Labels:    map[string]string{commonv1.LabelKind: "Addon", commonv1.LabelName: "grafana"},
		},
		Data: map[string][]byte{"admin-user": []byte("admin"), "admin-password": []byte(password)},
	}, nil
}

func randomPassword(random io.Reader) (string, error) {
	limit := byte(256 - 256%len(passwordAlphabet))
	password := make([]byte, 0, passwordLength)
	buffer := make([]byte, passwordLength)
	for len(password) < passwordLength {
		if _, err := io.ReadFull(random, buffer); err != nil {
			return "", fmt.Errorf("read random bytes: %w", err)
		}
		for _, b := range buffer {
			if b < limit && len(password) < passwordLength {
				password = append(password, passwordAlphabet[int(b)%len(passwordAlphabet)])
			}
		}
	}
	return string(password), nil
}

type ObservabilityReconciler struct {
	Client client.Client
	Reader client.Reader
	Random io.Reader
	// Image is the Bedrock image, which the audit export runs.
	Image string
}

type routingSettingRevision struct {
	UID        types.UID
	Generation int64
}

func routingSettingsRevisions(items []platformv1.Setting) map[string]routingSettingRevision {
	revisions := map[string]routingSettingRevision{}
	for _, setting := range items {
		switch setting.Name {
		case routingProfileSetting, webhookSetting, criticalSetting, warningSetting, infoSetting, heartbeatSetting, heartbeatProxySetting,
			settings.AlertEmailTo, settings.AlertSMTPSmarthost, settings.AlertSMTPFrom, settings.AlertSMTPCredentials, settings.AlertSMTPRequireTLS:
			revisions[setting.Name] = routingSettingRevision{UID: setting.UID, Generation: setting.Generation}
		}
	}
	return revisions
}

func routingInputsDigest(revisions map[string]routingSettingRevision) string {
	digest := sha256.New()
	for _, name := range slices.Sorted(maps.Keys(revisions)) {
		revision := revisions[name]
		fmt.Fprintf(digest, "%s\t%s\t%d\n", name, revision.UID, revision.Generation)
	}
	return fmt.Sprintf("%x", digest.Sum(nil))
}

func (r *ObservabilityReconciler) settingReader() client.Reader {
	if r.Reader != nil {
		return r.Reader
	}
	return r.Client
}

func (r *ObservabilityReconciler) Reconcile(ctx context.Context, _ ctrl.Request) (ctrl.Result, error) {
	if err := EnsureMonitoringNamespace(ctx, r.Client); err != nil {
		return ctrl.Result{}, err
	}
	var list platformv1.SettingList
	if err := r.settingReader().List(ctx, &list); err != nil {
		return ctrl.Result{}, err
	}
	values := listedSettingValues(list.Items)
	revisions := routingSettingsRevisions(list.Items)
	targets := alertmanagerTargets(values)
	err := errors.Join(
		r.applyAudit(ctx, values["audit.level"]),
		r.applyAuditExport(ctx, values),
		r.applyEmail(ctx, &targets, values, revisions),
		r.applyAlertmanager(ctx, targets, revisions),
		r.ensureGrafanaAdmin(ctx),
		applyHostReaders(ctx, r.Client),
	)
	return ctrl.Result{RequeueAfter: DefaultReadyInterval}, err
}

func (r *ObservabilityReconciler) applyAudit(ctx context.Context, level string) error {
	config, err := AuditConfigMap(level)
	if err != nil {
		return fmt.Errorf("audit policy: %w", err)
	}
	return ssa.Apply(ctx, r.Client, config, platformv1.AddonsFieldManager)
}

func validOrEmpty(key, value string) string {
	def, _ := settings.Lookup(key)
	if def.Validate(value) != nil {
		return ""
	}
	return value
}

func alertmanagerTargets(values map[string]string) AlertmanagerTargets {
	targets := AlertmanagerTargets{
		Default:        values[webhookSetting],
		Critical:       values[criticalSetting],
		Warning:        values[warningSetting],
		Heartbeat:      values[heartbeatSetting],
		Info:           values[infoSetting],
		HeartbeatProxy: values[heartbeatProxySetting],
		RoutingProfile: values[routingProfileSetting],
	}
	if targets.RoutingProfile == "" || targets.RoutingProfile == "bedrock" {
		if settings.EmailConfigured(values) {
			targets.Email = &EmailTarget{To: values[settings.AlertEmailTo], Smarthost: values[settings.AlertSMTPSmarthost], From: values[settings.AlertSMTPFrom], RequireTLS: values[settings.AlertSMTPRequireTLS] != "false"}
		}
		targets.Critical = validOrEmpty(criticalSetting, targets.Critical)
		targets.Warning = validOrEmpty(warningSetting, targets.Warning)
		targets.Heartbeat = validOrEmpty(heartbeatSetting, targets.Heartbeat)
	}
	return targets
}

func (r *ObservabilityReconciler) applyAlertmanager(ctx context.Context, targets AlertmanagerTargets, revisions map[string]routingSettingRevision) error {
	digest := routingInputsDigest(revisions)
	if targets.RoutingProfile != "" && targets.RoutingProfile != "bedrock" {
		secret, err := AlertmanagerSecret(targets)
		if err == nil {
			secret.Annotations = map[string]string{alertmanagerInputsDigest: digest}
			if err := r.writeAlertmanagerConfig(ctx, secret); err != nil {
				return err
			}
			return r.reportWebhook(ctx, revisions, routingProfileSetting, metav1.ConditionTrue, "Applied", "the legacy routing profile is in the Alertmanager configuration for input digest "+digest)
		}
		closed, closeErr := AlertmanagerSecret(AlertmanagerTargets{})
		if closeErr != nil {
			return closeErr
		}
		if closeErr := r.writeAlertmanagerConfig(ctx, closed); closeErr != nil {
			return closeErr
		}
		return r.reportWebhook(ctx, revisions, routingProfileSetting, metav1.ConditionFalse, "InvalidRoutingProfile", err.Error())
	}
	if err := validWebhookURL(targets.Default); err != nil {
		return errors.Join(r.ensureAlertmanagerConfig(ctx), r.reportWebhook(ctx, revisions, webhookSetting, metav1.ConditionFalse, "InvalidURL", err.Error()))
	}
	secret, err := AlertmanagerSecret(targets)
	if err != nil {
		return fmt.Errorf("alertmanager config: %w", err)
	}
	secret.Annotations = map[string]string{alertmanagerInputsDigest: digest}
	if err := r.writeAlertmanagerConfig(ctx, secret); err != nil {
		return err
	}
	return r.reportWebhook(ctx, revisions, webhookSetting, metav1.ConditionTrue, "Applied", "the webhook is in the Alertmanager configuration for input digest "+digest)
}

// applyEmail reads the SMTP login into the mail target and reports the mail
// route on the Setting alertmanager.email-to.
func (r *ObservabilityReconciler) applyEmail(ctx context.Context, targets *AlertmanagerTargets, values map[string]string, revisions map[string]routingSettingRevision) error {
	if values[settings.AlertEmailTo] == "" {
		return nil
	}
	if targets.Email == nil {
		return r.reportSetting(ctx, revisions, settings.AlertEmailTo, conditionEmail, metav1.ConditionFalse, "Incomplete", "alertmanager.email-to, alertmanager.smtp-smarthost and alertmanager.smtp-from must all be set and valid; alerts are not mailed")
	}
	if name := values[settings.AlertSMTPCredentials]; name != "" {
		var secret corev1.Secret
		if err := r.settingReader().Get(ctx, types.NamespacedName{Namespace: release.SystemNamespace, Name: name}, &secret); err != nil {
			return errors.Join(fmt.Errorf("smtp credentials: %w", err), r.reportSetting(ctx, revisions, settings.AlertEmailTo, conditionEmail, metav1.ConditionFalse, "CredentialsUnreadable", fmt.Sprintf("Secret %s/%s: %v; mails are sent without a login", release.SystemNamespace, name, err)))
		}
		targets.Email.Username = string(secret.Data["username"])
		targets.Email.Password = string(secret.Data["password"])
	}
	return r.reportSetting(ctx, revisions, settings.AlertEmailTo, conditionEmail, metav1.ConditionTrue, "Applied", "critical and warning alerts are mailed to "+targets.Email.To)
}

func (r *ObservabilityReconciler) ensureAlertmanagerConfig(ctx context.Context) error {
	var existing corev1.Secret
	err := r.Client.Get(ctx, types.NamespacedName{Namespace: monitoringNamespace, Name: alertmanagerSecret}, &existing)
	if err == nil || !apierrors.IsNotFound(err) {
		return err
	}
	secret, err := AlertmanagerSecret(AlertmanagerTargets{})
	if err != nil {
		return fmt.Errorf("alertmanager config: %w", err)
	}
	return r.writeAlertmanagerConfig(ctx, secret)
}

func (r *ObservabilityReconciler) writeAlertmanagerConfig(ctx context.Context, secret *corev1.Secret) error {
	if err := ssa.Apply(ctx, r.Client, secret, platformv1.AddonsFieldManager); err != nil {
		return fmt.Errorf("alertmanager config in namespace %s: %w", monitoringNamespace, err)
	}
	return nil
}

func validWebhookURL(webhookURL string) error {
	def, _ := settings.Lookup(webhookSetting)
	return def.Validate(webhookURL)
}

func (r *ObservabilityReconciler) reportWebhook(ctx context.Context, revisions map[string]routingSettingRevision, settingName string, status metav1.ConditionStatus, reason, message string) error {
	return r.reportSetting(ctx, revisions, settingName, conditionWebhook, status, reason, message)
}

func (r *ObservabilityReconciler) reportSetting(ctx context.Context, revisions map[string]routingSettingRevision, settingName, conditionType string, status metav1.ConditionStatus, reason, message string) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		reader := r.settingReader()
		var list platformv1.SettingList
		if err := reader.List(ctx, &list); err != nil {
			return err
		}
		if !maps.Equal(routingSettingsRevisions(list.Items), revisions) {
			return errors.New("Alertmanager routing settings changed during reconciliation")
		}
		expected, ok := revisions[settingName]
		if !ok {
			return nil
		}
		var setting platformv1.Setting
		if err := reader.Get(ctx, client.ObjectKey{Name: settingName}, &setting); err != nil {
			return err
		}
		if setting.UID != expected.UID || setting.Generation != expected.Generation {
			return errors.New("the Alertmanager routing status owner changed during reconciliation")
		}
		commonv1.SetCondition(&setting.Status.Conditions, metav1.Condition{Type: conditionType, Status: status, Reason: reason, Message: message, ObservedGeneration: expected.Generation})
		return r.Client.Status().Update(ctx, &setting, client.FieldOwner(platformv1.AddonsFieldManager))
	})
}

func (r *ObservabilityReconciler) ensureGrafanaAdmin(ctx context.Context) error {
	return EnsureGrafanaAdmin(ctx, r.Client, r.Random)
}

func EnsureMonitoringNamespace(ctx context.Context, c client.Client) error {
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: monitoringNamespace}}
	return client.IgnoreAlreadyExists(c.Create(ctx, namespace, client.FieldOwner(platformv1.AddonsFieldManager)))
}

func EnsureGrafanaAdmin(ctx context.Context, c client.Client, random io.Reader) error {
	var existing corev1.Secret
	err := c.Get(ctx, types.NamespacedName{Namespace: monitoringNamespace, Name: grafanaAdminSecret}, &existing)
	if err == nil {
		return nil
	}
	if !apierrors.IsNotFound(err) {
		return err
	}
	secret, err := GrafanaAdminSecret(random)
	if err != nil {
		return err
	}
	if err := c.Create(ctx, secret, client.FieldOwner(platformv1.AddonsFieldManager)); client.IgnoreAlreadyExists(err) != nil {
		return fmt.Errorf("grafana admin secret in namespace %s: %w", monitoringNamespace, err)
	}
	return nil
}

func (r *ObservabilityReconciler) SetupWithManager(mgr ctrl.Manager) error {
	oneRequest := handler.EnqueueRequestsFromMapFunc(func(context.Context, client.Object) []reconcile.Request {
		return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: "observability"}}}
	})
	return ctrl.NewControllerManagedBy(mgr).
		Named("addon-observability").
		Watches(&platformv1.Setting{}, oneRequest).
		Watches(&corev1.Node{}, oneRequest, builder.WithPredicates(release.NodeAddressesChanged())).
		Complete(r)
}
