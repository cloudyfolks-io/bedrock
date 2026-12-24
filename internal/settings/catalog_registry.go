package settings

import (
	"fmt"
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
		{"registry.replicas", "2", "Replicas of the registry and the token service, from 1 to 5.", intBetween(minRegistryReplicas, maxRegistryReplicas)},
		{"registry.bucket", "bedrock-registry", "Name of the bucket that holds the image blobs.", bucketNameValue},
		{"registry.max-size", "", "Most that the bucket of the registry may hold, as a quantity such as 500Gi. A push over it fails. Empty means no cap.", positiveQuantity},
		{"registry.mirror-bucket", "bedrock-registry-mirrors", "Name of the bucket that holds the images that the registry mirrors cache. Not the bucket of registry.bucket.", bucketNameValue},
		{"registry.mirror-max-size", "100Gi", "Most that the bucket of the registry mirrors may hold, as a quantity such as 500Gi. A mirror caches nothing more then. Empty means no cap.", positiveQuantity},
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
