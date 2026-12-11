package cli

import (
	"fmt"
	"io"
	"path/filepath"
	"time"

	"github.com/cloudyfolks-io/bedrock/internal/host"
)

// resetBedrockState copies the Bedrock PKI and configuration of the host to
// host.ResetBackupDir and removes them, and removes the records of the agent
// of the old cluster, so that a new cluster on the host starts with its own
// authn CA, Secrets key and backup key. The etcd snapshots, the bundle depot
// and the tenant leg firewall stay; docs/storage.md lists each item.
func resetBedrockState(root string, now time.Time, stdout io.Writer) error {
	backup, moved, err := host.BackUpBedrockPKI(root, now)
	if backup != "" {
		rel, relErr := filepath.Rel(root, backup)
		if relErr != nil {
			rel = backup
		}
		fmt.Fprintf(stdout, "    copy in %s\n", filepath.Join("/", rel))
	}
	for _, rel := range moved {
		fmt.Fprintf(stdout, "    %s\n", filepath.Join("/", rel))
	}
	if err != nil {
		return fmt.Errorf("back up the Bedrock PKI: %w", err)
	}
	removed, err := host.RemoveBedrockClusterState(root)
	for _, rel := range removed {
		fmt.Fprintf(stdout, "    %s\n", filepath.Join("/", rel))
	}
	return err
}
