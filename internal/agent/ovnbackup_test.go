package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestBackupOVNWritesBothDatabasesFromTheLocalCentralPod(t *testing.T) {
	exec := &fakeK0sBackup{}
	env := backupEnv(t, exec)
	writeFixtureFile(t, filepath.Join(env.Deps.Root, ovnDir, "ovnnb_db.db"), "raft")
	dest := filepath.Join(t.TempDir(), "ovn")
	if err := archiveOVN(context.Background(), env.Deps, dest); err != nil {
		t.Fatal(err)
	}
	nb, err := os.ReadFile(filepath.Join(dest, "ovnnb_db.backup"))
	if err != nil || !strings.HasPrefix(string(nb), "OVSDB JSON ") || !strings.Contains(string(nb), `"nb"`) {
		t.Fatalf("nb backup %q %v", nb, err)
	}
	if _, err := os.Stat(filepath.Join(dest, "ovnsb_db.backup")); err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(exec.calls, func(call string) bool {
		return strings.Contains(call, "--kubeconfig "+filepath.Join(env.Deps.Root, adminKubeconfig))
	}) {
		t.Fatalf("calls %v must use the admin kubeconfig of the host", exec.calls)
	}
	metrics, _ := os.ReadFile(filepath.Join(env.Deps.Root, textfileDir, ovnBackupTextfile))
	if !strings.Contains(string(metrics), "bedrock_ovn_backup_failing 0\n") || !strings.Contains(string(metrics), "bedrock_ovn_backup_last_success_timestamp_seconds 1790848800\n") {
		t.Fatalf("metrics %s", metrics)
	}
}

func TestBackupOVNFailureKeepsTheSnapshotAndReportsIt(t *testing.T) {
	exec := &fakeK0sBackup{ovnErr: errors.New("pods is forbidden")}
	env := backupEnv(t, exec)
	writeFixtureFile(t, filepath.Join(env.Deps.Root, ovnDir, "ovnsb_db.db"), "raft")
	if _, err := backup(context.Background(), env); err != nil {
		t.Fatalf("an OVN backup failure must not fail the archive: %v", err)
	}
	archive := filepath.Join(env.Deps.Root, "/var/lib/bedrock/backups/bedrock-v0.2.0-20261001T100000Z.tar.gz.age")
	entries := archiveEntries(t, archive, hostIdentity(t, env.Deps.Root))
	if !slices.Contains(entries, "ovn/"+ovnBackupErrorFile) || !slices.Contains(entries, "ovn/ovnsb_db.db") {
		t.Fatalf("entries %v", entries)
	}
	metrics, _ := os.ReadFile(filepath.Join(env.Deps.Root, textfileDir, ovnBackupTextfile))
	if !strings.Contains(string(metrics), "bedrock_ovn_backup_failing 1\n") {
		t.Fatalf("metrics %s", metrics)
	}
}

func TestBackupOVNSkipsAHostWithoutOVNDatabases(t *testing.T) {
	exec := &fakeK0sBackup{}
	env := backupEnv(t, exec)
	dest := filepath.Join(t.TempDir(), "ovn")
	if err := archiveOVN(context.Background(), env.Deps, dest); err != nil {
		t.Fatal(err)
	}
	if len(exec.calls) != 0 {
		t.Fatalf("calls %v", exec.calls)
	}
	if _, err := os.Stat(filepath.Join(env.Deps.Root, textfileDir, ovnBackupTextfile)); !os.IsNotExist(err) {
		t.Fatalf("a host without OVN must write no OVN metrics: %v", err)
	}
}

func TestBackupOVNRejectsOutputThatIsNotAnOVSDBFile(t *testing.T) {
	deps := newDeps(nil, backupEnv(t, &fakeK0sBackup{}).Deps.Now())
	deps.Root = t.TempDir()
	writeFixtureFile(t, filepath.Join(deps.Root, ovnDir, "ovnnb_db.db"), "raft")
	deps.Exec = &fakeK0sBackupText{}
	if _, err := backupOVN(context.Background(), deps, t.TempDir()); err == nil || !strings.Contains(err.Error(), "not an OVSDB file") {
		t.Fatalf("err %v", err)
	}
}

type fakeK0sBackupText struct{}

func (fakeK0sBackupText) Run(_ context.Context, _ string, args ...string) (string, error) {
	if slices.Contains(args, "get") {
		return "ovn-central-1", nil
	}
	return "error: unable to upgrade connection", nil
}
