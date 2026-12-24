package settings

import (
	"fmt"
	"net/url"
	"time"

	"github.com/cloudyfolks-io/bedrock/internal/backup/schedule"
)

const (
	minRegistryReplicas = 1
	maxRegistryReplicas = 5
)

func registryDefinitions() []Definition {
	return []Definition{
		{"registry.enabled", "false", "Initial state of the registry addon. Change the Addon object after install.", boolean},
		{"registry.host", "", "DNS name of the registry. The addon waits until it is set.", domainName},
		{"registry.replicas", "2", "Replicas of the registry, the token service and the pull-through cache, from 1 to 5.", intBetween(minRegistryReplicas, maxRegistryReplicas)},
		{"registry.bucket", "bedrock-registry", "Name of the bucket that holds the image blobs.", bucketNameValue},
		{"registry.max-size", "", "Most that the bucket of the registry may hold, hosted and cached images together, as a quantity such as 500Gi. A push over it fails. Empty means no cap.", positiveQuantity},
		{"registry.cache-upstream", "", "https URL of the one upstream registry that the pull-through cache mirrors, for example https://registry-1.docker.io. Empty means no cache: use it for a cluster without upstream access.", upstreamURL},
		{"registry.cache-host", "", "DNS name of the pull-through cache. Empty keeps the cache inside the cluster.", domainName},
		{"registry.cache-ttl", "168h", "Time after which the cache drops a cached image, at least 1h. Images in the registry itself are never dropped.", duration(time.Hour)},
		{"registry.gc-schedule", "0 3 * * *", "Cron schedule, five fields, UTC, of the garbage collection of the registry. A push is refused while it runs. never turns the schedule off.", collectionSchedule},
		{"registry.webhook-blocked-cidrs", "", "Comma list of IPv4 networks that the webhook of a Registry does not reach, besides the addresses that are not public and those of the platform.", cidrListValue},
	}
}

func collectionSchedule(v string) error {
	if v == "never" {
		return nil
	}
	if err := cronSchedule(v); err != nil || v == "" {
		return err
	}
	// The next time after any date is zero for a day that no month has.
	if next, err := schedule.Next(v, time.Time{}); err != nil || next.IsZero() {
		return fmt.Errorf("value %q is a schedule that never fires", v)
	}
	return nil
}

func upstreamURL(v string) error {
	if v == "" {
		return nil
	}
	parsed, err := url.Parse(v)
	if err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" || parsed.User != nil ||
		parsed.RawQuery != "" || parsed.Fragment != "" || (parsed.Path != "" && parsed.Path != "/") {
		return fmt.Errorf("value %q is not an https URL of a registry without a path, a query or credentials", v)
	}
	return nil
}
