package cli

import (
	"fmt"
	"io"

	"github.com/cloudyfolks-io/bedrock/internal/settings"
)

// operationalWarnings lists what a production cluster still needs after
// init. They do not fail the install.
func operationalWarnings(values map[string]string) []string {
	var warnings []string
	if !settings.AlertReceiverConfigured(values) {
		warnings = append(warnings, "no alert receiver is set: every alert goes to the Alertmanager receiver null. Set alertmanager.webhook-url or alertmanager.email-to (docs/alerts.md#alert-receivers)")
	}
	if values[settings.BackupTarget] == "" {
		warnings = append(warnings, "backup.target is not set: etcd and OVN snapshots stay on the controllers and are lost with them. Set backup.target and backup.archive-recipients (docs/backup.md)")
	}
	return warnings
}

func printOperationalWarnings(w io.Writer, values map[string]string) {
	for _, warning := range operationalWarnings(values) {
		fmt.Fprintf(w, "WARNING: %s\n", warning)
	}
}
