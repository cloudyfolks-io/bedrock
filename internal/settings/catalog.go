package settings

import (
	"context"
	"fmt"
	"math"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/backup/schedule"
	"github.com/cloudyfolks-io/bedrock/internal/backup/seal"
	"github.com/cloudyfolks-io/bedrock/internal/backup/target"
	"github.com/cloudyfolks-io/bedrock/internal/dnsname"
	"github.com/cloudyfolks-io/bedrock/internal/k0sversion"
)

type Definition struct {
	Key         string
	Default     string
	Description string
	Validate    func(string) error
}

func free(string) error { return nil }

func oneOf(values ...string) func(string) error {
	return func(v string) error {
		if v == "" || slices.Contains(values, v) {
			return nil
		}
		return fmt.Errorf("value %q not in %v", v, values)
	}
}

func intMin(minimum int) func(string) error {
	return func(v string) error {
		if v == "" {
			return nil
		}
		n, err := strconv.Atoi(v)
		if err != nil {
			return err
		}
		if n < minimum {
			return fmt.Errorf("value %d below minimum %d", n, minimum)
		}
		return nil
	}
}

func k0sVersions(v string) error {
	_, err := k0sversion.ParseAllowed(v)
	return err
}

func ageRecipients(v string) error {
	_, err := seal.ParseRecipients(v)
	return err
}

func backupTarget(v string) error {
	if v == "" {
		return nil
	}
	_, err := target.Parse(v)
	return err
}

func cronSchedule(v string) error {
	if v == "" {
		return nil
	}
	// The next time after any date is zero for a day that no month has.
	next, err := schedule.Next(v, time.Time{})
	if err != nil {
		return err
	}
	if next.IsZero() {
		return fmt.Errorf("value %q is a schedule that never fires", v)
	}
	return nil
}

func domainName(v string) error {
	if v == "" || dnsname.Valid(v) {
		return nil
	}
	return fmt.Errorf("value %q is not a valid DNS name", v)
}

func httpURL(v string) error {
	if v == "" {
		return nil
	}
	invalid := fmt.Errorf("value is not an http or https URL with a host and without control characters")
	if strings.ContainsFunc(v, unicode.IsControl) {
		return invalid
	}
	parsed, err := url.Parse(v)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Hostname() == "" {
		return invalid
	}
	return nil
}

func boolean(v string) error {
	if v == "" {
		return nil
	}
	_, err := strconv.ParseBool(v)
	return err
}

func floatMin(minimum float64) func(string) error {
	return func(v string) error {
		if v == "" {
			return nil
		}
		parsed, err := strconv.ParseFloat(v, 64)
		if err != nil {
			return err
		}
		if math.IsInf(parsed, 0) || !(parsed >= minimum) {
			return fmt.Errorf("must be a number of at least %v", minimum)
		}
		return nil
	}
}

var deviceClassPattern = regexp.MustCompile(`^[a-z]([a-z0-9-]{0,14}[a-z0-9])?$`)

func deviceClassValue(v string) error {
	if v == "" || deviceClassPattern.MatchString(v) {
		return nil
	}
	return fmt.Errorf("value %q is not a device class", v)
}

func duration(min time.Duration) func(string) error {
	return func(v string) error {
		if v == "" {
			return nil
		}
		d, err := time.ParseDuration(v)
		if err != nil {
			return err
		}
		if d < min {
			return fmt.Errorf("value %s below minimum %s", d, min)
		}
		return nil
	}
}

func Catalog() []Definition {
	return slices.Concat([]Definition{
		{"platform.host", "", "Public domain of the platform. Required.", domainName},
		{"platform.tls-mode", "SelfSigned", "Certificate source for the platform endpoints.", oneOf("SelfSigned", "LetsEncrypt", "Custom")},
		{"platform.additional-ca", "", "PEM bundle of extra CAs trusted for outbound connections.", free},
		{"platform.custom-tls", "", "Secret name in bedrock-system holding the custom certificate.", free},
		{"letsencrypt.email", "", "Account email for Let's Encrypt.", free},
		{"letsencrypt.solver", "http01", "ACME challenge solver.", oneOf("http01", "dns01")},
		{"storage.replicas", "1", "Ceph pool replica count.", intMin(1)},
		{"storage.device-class", "", "Device class of the OSDs that hold the pools of Bedrock. Setting it moves data. An empty value keeps the pools where they are.", deviceClassValue},
		{"storage.cephx-cipher", "aes", "Key type of the Ceph cephx keys. aes256k needs Linux kernel 7.0 or newer on every host, because the CSI drivers mount with the kernel clients.", oneOf("aes", "aes256k")},
		{StorageDefaultVolumeType, "block", "VolumeType of a Volume or a root disk that names none. A change moves no existing disk.", dnsLabelValue},
		{"storage.network", "", "Not supported in this release: Ceph uses the pod network on the management network. Only the empty value is accepted.", unsupported("storage.network", "Ceph runs on the pod network and a dedicated storage network needs host addresses on it, which a VLAN id does not give")},
		{"migration.parallel", "2", "Parallel live migrations per cluster.", intMin(1)},
		{"virt.emulation", "false", "Run virtual machines with software emulation on hosts without KVM.", boolean},
		{"overcommit.cpu", "4", "CPU overcommit ratio.", intMin(1)},
		{"overcommit.memory", "1.0", "Memory overcommit ratio of at least 0.1.", floatMin(0.1)},
		{"backup.target", "", "Backup target URL: s3://<endpoint>[:<port>]/<bucket>[/<prefix>][?region=<region>][&insecure=true]. nfs:// is not supported.", backupTarget},
		{"backup.credentials-secret", "", "Secret name in bedrock-system holding backup credentials.", free},
		{"backup.etcd-schedule", "0 2 * * *", "Cron schedule for etcd snapshots, five fields, UTC, at most once per slot.", cronSchedule},
		{"backup.archive-recipients", "", "age recipients (age1...) that can open every backup archive, separated by spaces or new lines. Keep their identities off the cluster.", ageRecipients},
		{"audit.level", "Metadata", "Audit level for read requests. Writes on Bedrock kinds always use RequestResponse.", oneOf("Metadata", "RequestResponse")},
		{"loki.retention-days", "14", "Log retention in days when Loki is enabled.", intMin(1)},
		{"descheduler.enabled", "false", "Initial state of the descheduler addon. Change the Addon object after install.", boolean},
		{"kata.enabled", "true", "Initial state of the kata addon. Change the Addon object after install.", boolean},
		{"container.runtime-class", "kata", "RuntimeClass of the pods of Container objects. An empty value keeps the default kata. The value none sets no RuntimeClass: use it only on a cluster with no KVM, because a customer pod then shares the node kernel.", dnsLabelValue},
		{"loki.enabled", "false", "Initial state of the loki addon. Change the Addon object after install.", boolean},
		{"clusters.enabled", "false", "Initial state of the clusters addon. Change the Addon object after install.", boolean},
		{"clusters.versions", "v1.36.8+k0s.0", "k0s versions that a KubernetesCluster may use, separated by spaces or new lines. The value any allows every version that matches v<major>.<minor>.<patch>+k0s.<n>. Only the default version has its k0s image in the offline bundle.", k0sVersions},
		{"clusters.default-control-plane-replicas", "1", "Control plane replicas of a new KubernetesCluster that does not set spec.controlPlane.replicas: 1, or 3 for a highly available control plane with etcd. Bedrock writes the value into the spec once, so a later change does not touch existing clusters.", oneOf("1", "3")},
		{"alertmanager.webhook-url", "", "Webhook that receives Alertmanager notifications.", httpURL},
		{"alertmanager.critical-webhook-url", "", "Webhook for critical alerts. Empty means the default webhook.", httpURL},
		{"alertmanager.warning-webhook-url", "", "Webhook for warning alerts. Empty means the default webhook.", httpURL},
		{"alertmanager.heartbeat-url", "", "URL that Alertmanager posts the always-firing Watchdog alert to every minute. Use it with a dead-man switch service. Empty means no heartbeat.", httpURL},
		{"alertmanager.routing-profile", "bedrock", "Alertmanager routing profile. Use legacy to preserve the legacy receiver and group keys during recovery.", oneOf("bedrock", "legacy")},
		{"alertmanager.info-webhook-url", "", "Webhook for info alerts in the legacy Alertmanager routing profile.", httpURL},
		{"alertmanager.heartbeat-proxy-url", "", "Optional HTTP or HTTPS proxy for the legacy Alertmanager heartbeat.", httpURL},
		{"authn.require-second-factor", "false", "Require a second factor for every login.", boolean},
		{"authn.session-ttl", "12h", "Login session cookie lifetime.", duration(5 * time.Minute)},
		{"authn.refresh-ttl", "720h", "Refresh token lifetime.", duration(time.Hour)},
		{"authn.lockout-threshold", "5", "Failed password attempts before lockout.", intMin(1)},
	}, virtualizationDefinitions(), networkDefinitions(), computeDefinitions(), objectStorageDefinitions(), buildDefinitions(), databaseDefinitions(), registryDefinitions(), egressDefinitions(), tenancyDefinitions(), auditExportDefinitions(), nodeDefinitions(), storageSizingDefinitions(), alertingDefinitions(), fencingDefinitions(), certificateDefinitions(), saxessDefinitions())
}

func Lookup(key string) (Definition, bool) {
	for _, def := range Catalog() {
		if def.Key == key {
			return def, true
		}
	}
	return Definition{}, false
}

func OrDefault(value, key string) string {
	if value != "" {
		return value
	}
	def, _ := Lookup(key)
	return def.Default
}

func Seed(ctx context.Context, c client.Client) error {
	for _, def := range Catalog() {
		setting := &platformv1.Setting{ObjectMeta: metav1.ObjectMeta{Name: def.Key, Labels: map[string]string{commonv1.LabelKind: "Setting", commonv1.LabelName: def.Key}}}
		err := c.Create(ctx, setting)
		if err != nil && !errors.IsAlreadyExists(err) {
			return err
		}
	}
	return nil
}

// unsupported accepts only the empty value of a Setting that the release
// does not implement, so a value never looks like it takes effect.
func unsupported(key, why string) func(string) error {
	return func(v string) error {
		if v == "" {
			return nil
		}
		return fmt.Errorf("%s is not supported in this release: %s; leave it empty", key, why)
	}
}
