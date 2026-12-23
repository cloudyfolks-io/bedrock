package cli

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/cloudyfolks-io/bedrock/internal/host"
	"github.com/cloudyfolks-io/bedrock/internal/hostpaths"
	"github.com/cloudyfolks-io/bedrock/internal/k0s"
)

const (
	k0sController = "controller"
	k0sWorker     = "worker"
)

// checkRunningK0s guards a command that finds k0s running and keeps it: it
// goes on only with the k0s that an earlier bedrock init or join of this kind
// started. k0sCA is the cluster that a join token names, empty for init.
func checkRunningK0s(ctx context.Context, c k0s.Client, root, role, k0sCA string) error {
	record, err := readClusterIdentity(root)
	if err != nil {
		return err
	}
	if record == nil {
		return fmt.Errorf("k0s already runs on this host and Bedrock did not install it (%s is missing): stop and remove it with `sudo k0s stop` and `sudo k0s reset`, then run this command again", filepath.Join("/", host.ClusterIdentityFile))
	}
	if k0sCA != "" && record.K0sCA != k0sCA {
		return fmt.Errorf("k0s on this host runs for another cluster than the one of the join token, or its bedrock init did not finish (%s): to move the host, run `sudo bedrock reset --yes`, then run this command again", filepath.Join("/", host.ClusterIdentityFile))
	}
	status, err := c.Status(ctx)
	if err != nil {
		return err
	}
	if status.Role != role {
		return fmt.Errorf("k0s on this host runs as a %s, this command needs a %s: run `sudo bedrock reset --yes`, then run this command again", status.Role, role)
	}
	dataDir, err := filepath.Abs(c.DataDir)
	if err != nil {
		return err
	}
	if filepath.Clean(status.K0sVars.DataDir) != dataDir {
		return fmt.Errorf("k0s on this host runs with the data directory %s, not %s: run this command with --data-dir %[1]s", status.K0sVars.DataDir, dataDir)
	}
	// A record survives a k0s reset without a bedrock reset, so it may name
	// an older cluster than the one that runs.
	ca, err := os.ReadFile(hostpaths.CACertFile(dataDir))
	if errors.Is(err, fs.ErrNotExist) || record.K0sCA == "" {
		return nil
	}
	if err != nil {
		return err
	}
	identity, err := k0s.CAIdentity(ca)
	if err != nil {
		return err
	}
	if identity != record.K0sCA {
		return fmt.Errorf("k0s on this host runs another cluster than %s names: run `sudo bedrock reset --yes`, which removes this k0s cluster, then run this command again", filepath.Join("/", host.ClusterIdentityFile))
	}
	return nil
}
