package registry

import (
	"fmt"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	registryv1 "github.com/cloudyfolks-io/bedrock/api/registry/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/registry/harbor"
)

const (
	reasonNameInvalid  = "NameInvalid"
	reasonNameReserved = "NameReserved"
	reasonQuotaInvalid = "QuotaInvalid"
	reasonWebhookURL   = "WebhookURLInvalid"
	claimSlack         = 5 * time.Second
)

var projectNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,28}[a-z0-9]$`)

func ProjectName(reg *registryv1.Registry) string {
	if reg.Spec.Name != "" {
		return reg.Spec.Name
	}
	return reg.Name
}

func nameProblem(name string, rules Rules, approved bool) (string, string) {
	if !projectNamePattern.MatchString(name) {
		return reasonNameInvalid, "the registry name " + name + " must have 3 to 30 lowercase letters, digits or dashes and start and end with a letter or digit"
	}
	if !approved && reservedName(name, rules) {
		return reasonNameReserved, "the registry name " + name + " is reserved for administrators"
	}
	return "", ""
}

func reservedName(name string, rules Rules) bool {
	if slices.Contains(rules.ReservedNames, name) {
		return true
	}
	return slices.ContainsFunc(rules.ReservedPrefixes, func(prefix string) bool { return strings.HasPrefix(name, prefix) })
}

func claimed(recordedID, foundID int64, marked *metav1.Time, created time.Time) bool {
	if recordedID != 0 {
		return recordedID == foundID
	}
	return marked != nil && !created.Before(marked.Add(-claimSlack))
}

func approved(obj metav1.Object) bool {
	return obj.GetAnnotations()[AnnotationReservedNameApproved] == "true"
}

func adopting(obj metav1.Object) bool {
	return obj.GetAnnotations()[AnnotationAdopt] == "true"
}

func specProblem(reg *registryv1.Registry, rules Rules) (string, string) {
	if reg.Spec.Webhook != nil {
		if problem := webhookURLProblem(reg.Spec.Webhook.URL); problem != "" {
			return reasonWebhookURL, "the webhook URL " + problem
		}
	}
	if q := reg.Spec.QuotaGB; q != nil && (*q < 1 || *q > rules.MaxQuotaGB) {
		return reasonQuotaInvalid, fmt.Sprintf("quotaGB must be from 1 to %d, the Setting registry.max-quota-gb", rules.MaxQuotaGB)
	}
	return "", ""
}

var (
	sharedRange = netip.MustParsePrefix("100.64.0.0/10")
	// IPv4-compatible and NAT64 addresses carry an IPv4 address in the last 4 bytes.
	embeddedIPv4 = []netip.Prefix{netip.MustParsePrefix("::/96"), netip.MustParsePrefix("64:ff9b::/96")}
)

// webhookURLProblem keeps Harbor from calling into the cluster; the jobservice egress policy is the second layer.
// The reconciler also refuses names the cluster search domains complete; see webhookNamespaceProblem.
func webhookURLProblem(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" {
		return "must be https with a host"
	}
	host := strings.TrimSuffix(strings.ToLower(parsed.Hostname()), ".")
	if addr, err := netip.ParseAddr(host); err == nil {
		addrs := []netip.Addr{addr.Unmap()}
		if slices.ContainsFunc(embeddedIPv4, func(p netip.Prefix) bool { return p.Contains(addr) }) {
			bytes := addr.As16()
			addrs = append(addrs, netip.AddrFrom4([4]byte(bytes[12:])))
		}
		if slices.ContainsFunc(addrs, internalAddr) {
			return "must not be a private, shared, loopback, link-local or unspecified address"
		}
		return ""
	}
	labels := strings.Split(host, ".")
	last := labels[len(labels)-1]
	// The cluster DNS search domains complete a short name, and resolvers read a numeric last label as an IPv4 address.
	if len(labels) < 2 || slices.Contains(labels, "") || last[0] < 'a' || last[0] > 'z' || slices.Contains([]string{"localhost", "local", "internal", "svc", "pod"}, last) {
		return "must not name a cluster or local host"
	}
	return ""
}

func internalAddr(addr netip.Addr) bool {
	return addr.IsPrivate() || addr.IsLoopback() || addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() || addr.IsUnspecified() || sharedRange.Contains(addr)
}

func quotaGB(reg *registryv1.Registry, rules Rules) int64 {
	if reg.Spec.QuotaGB != nil {
		return *reg.Spec.QuotaGB
	}
	return rules.DefaultQuotaGB
}

func hasRetention(spec *registryv1.RegistryRetention) bool {
	return spec != nil && (spec.KeepLastN != nil || spec.RetainDays != nil)
}

func retentionInput(spec *registryv1.RegistryRetention) harbor.RetentionInput {
	if spec == nil {
		return harbor.RetentionInput{}
	}
	input := harbor.RetentionInput{TagPattern: spec.TagPattern, RetainUntagged: spec.RetainUntagged, Schedule: spec.Schedule}
	if spec.KeepLastN != nil {
		value := int(*spec.KeepLastN)
		input.KeepLastN = &value
	}
	if spec.RetainDays != nil {
		value := int(*spec.RetainDays)
		input.RetainDays = &value
	}
	return input
}
