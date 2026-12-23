package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/cloudyfolks-io/bedrock/internal/hostpaths"
	"github.com/cloudyfolks-io/bedrock/internal/k0s"
)

var ovnBackupStateFile = hostpaths.Rel(hostpaths.OVNBackupState)

const (
	ovnBackupTextfile  = "bedrock_ovn_backup.prom"
	ovnBackupErrorFile = "ovn-backup-error.txt"
	ovnBackupHeader    = "OVSDB JSON "
	ovnCentralLabel    = "app=ovn-central"
	ovnCentralNS       = "kube-system"
)

// ovnBackups are the consistent copies that `ovsdb-client backup` writes in
// the standalone format. The raw raft files next to them are kept as they
// were, but only these restore with `ovsdb-tool create-cluster`.
var ovnBackups = []struct{ file, socket, database string }{
	{"ovnnb_db.backup", "unix:/var/run/ovn/ovnnb_db.sock", "OVN_Northbound"},
	{"ovnsb_db.backup", "unix:/var/run/ovn/ovnsb_db.sock", "OVN_Southbound"},
}

func hasOVNDatabases(root string) bool {
	for _, name := range ovnDatabases {
		if _, err := os.Stat(filepath.Join(root, ovnDir, name)); err == nil {
			return true
		}
	}
	return false
}

func kubectl(ctx context.Context, deps Deps, args ...string) (string, error) {
	return deps.Exec.Run(ctx, k0s.DefaultBinary, append([]string{"kubectl", "--kubeconfig", filepath.Join(deps.Root, adminKubeconfig), "--request-timeout=60s"}, args...)...)
}

func localOVNCentral(ctx context.Context, deps Deps) (string, error) {
	out, err := kubectl(ctx, deps, "-n", ovnCentralNS, "get", "pods", "-l", ovnCentralLabel, "--field-selector", "spec.nodeName="+deps.Node+",status.phase=Running", "-o", "jsonpath={.items[*].metadata.name}")
	if err != nil {
		return "", err
	}
	names := strings.Fields(out)
	if len(names) == 0 {
		return "", fmt.Errorf("no running ovn-central pod on %s", deps.Node)
	}
	return names[0], nil
}

// backupOVN writes an `ovsdb-client backup` of the NB and SB databases of
// this Fabric master into dest. A host without OVN databases has nothing to
// back up.
func backupOVN(ctx context.Context, deps Deps, dest string) (bool, error) {
	if !hasOVNDatabases(deps.Root) {
		return false, nil
	}
	pod, err := localOVNCentral(ctx, deps)
	if err != nil {
		return true, err
	}
	if err := os.MkdirAll(dest, 0o700); err != nil {
		return true, err
	}
	for _, db := range ovnBackups {
		out, err := kubectl(ctx, deps, "-n", ovnCentralNS, "exec", pod, "-c", "ovn-central", "--", "ovsdb-client", "backup", db.socket, db.database)
		if err != nil {
			return true, fmt.Errorf("backup %s: %w", db.database, err)
		}
		if !strings.HasPrefix(out, ovnBackupHeader) {
			return true, fmt.Errorf("backup %s: the output is not an OVSDB file", db.database)
		}
		if err := os.WriteFile(filepath.Join(dest, db.file), []byte(out), 0o600); err != nil {
			return true, err
		}
	}
	return true, nil
}

// archiveOVN adds the OVN backup to an archive work directory. A failure does
// not fail the etcd snapshot: it is written into the archive, logged, and
// reported to the node exporter.
func archiveOVN(ctx context.Context, deps Deps, dest string) error {
	master, err := backupOVN(ctx, deps, dest)
	if !master {
		return nil
	}
	if err != nil {
		logLine("ovn backup: " + err.Error())
		if mkErr := os.MkdirAll(dest, 0o700); mkErr != nil {
			return mkErr
		}
		return errors.Join(os.WriteFile(filepath.Join(dest, ovnBackupErrorFile), []byte(err.Error()+"\n"), 0o600), writeOVNBackupMetrics(deps.Root, false, deps.Now()))
	}
	return writeOVNBackupMetrics(deps.Root, true, deps.Now())
}

func writeOVNBackupMetrics(root string, ok bool, now time.Time) error {
	state := filepath.Join(root, ovnBackupStateFile)
	if ok {
		if err := os.MkdirAll(filepath.Dir(state), 0o700); err != nil {
			return err
		}
		if err := os.WriteFile(state, []byte(strconv.FormatInt(now.Unix(), 10)), 0o600); err != nil {
			return err
		}
	}
	var last int64
	if raw, err := os.ReadFile(state); err == nil {
		last, _ = strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
	}
	failing := 1
	if ok {
		failing = 0
	}
	return writeTextfile(root, ovnBackupTextfile, fmt.Sprintf("# HELP bedrock_ovn_backup_failing 1 when the last OVN database backup of this master failed.\n# TYPE bedrock_ovn_backup_failing gauge\nbedrock_ovn_backup_failing %d\n# HELP bedrock_ovn_backup_last_success_timestamp_seconds Time of the last OVN database backup of this master.\n# TYPE bedrock_ovn_backup_last_success_timestamp_seconds gauge\nbedrock_ovn_backup_last_success_timestamp_seconds %d\n", failing, last))
}
