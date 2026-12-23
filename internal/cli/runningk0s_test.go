package cli

import (
	"bytes"
	"context"
	"crypto/rand"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cloudyfolks-io/bedrock/internal/authn/apiserver"
)

func TestRunInitRefusesARunningK0sItCannotKeep(t *testing.T) {
	certPEM, _, err := apiserver.NewCA(rand.Reader, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name    string
		record  *clusterIdentity
		role    string
		dataDir string
		want    string
	}{
		{"not of Bedrock", nil, k0sController, "", "Bedrock did not install it"},
		{"record of an older cluster", &clusterIdentity{K0sCA: "sha256:old"}, k0sController, "", "runs another cluster than /etc/bedrock/cluster-identity.json names"},
		{"worker", &clusterIdentity{K0sCA: "sha256:x"}, k0sWorker, "", "runs as a worker, this command needs a controller"},
		{"other data directory", &clusterIdentity{}, k0sController, "/data/k0s", "run this command with --data-dir /data/k0s"},
	}
	for _, tc := range cases {
		root, e := fakeHost(t)
		configPath := filepath.Join(root, "cluster.yaml")
		if err := os.WriteFile(configPath, []byte(initConfig), 0o644); err != nil {
			t.Fatal(err)
		}
		if tc.record != nil {
			if err := writeClusterIdentity(root, *tc.record); err != nil {
				t.Fatal(err)
			}
		}
		dataDir := filepath.Join(root, "var", "lib", "k0s")
		running := dataDir
		if tc.dataDir != "" {
			running = tc.dataDir
		}
		answerStatus(e, tc.role, running)
		writePKIFile(t, root, "var/lib/k0s/pki/ca.crt", string(certPEM))
		deps := InitDeps{Exec: e, Uid: 0, FreeBytes: func(string) (uint64, error) { return 100 << 30, nil }, Stat: func(string) (fs.FileInfo, error) { return devInfo{fs.ModeDevice}, nil }, Root: root, Executable: fakeExecutable(t)}
		var out, errOut bytes.Buffer
		code := RunInit(context.Background(), []string{"-f", configPath, "--release-dir", filepath.Join("..", "release", "testdata", "good"), "--k0s-bin", "/usr/local/bin/k0s", "--data-dir", dataDir, "--timeout", "30s"}, deps, &out, &errOut)
		if code != 1 || !strings.Contains(errOut.String(), tc.want) {
			t.Fatalf("%s: exit %d\nstdout %s\nstderr %s", tc.name, code, out.String(), errOut.String())
		}
		assertNoHostChange(t, root, e)
	}
}

func TestRunJoinRefusesARunningK0sItCannotKeep(t *testing.T) {
	token, identity := tokenForCA(t)
	_, otherIdentity := tokenForCA(t)
	cases := []struct {
		name   string
		record *clusterIdentity
		role   string
		want   string
	}{
		{"not of Bedrock", nil, k0sWorker, "Bedrock did not install it"},
		{"other cluster", &clusterIdentity{K0sCA: otherIdentity}, k0sWorker, "another cluster than the one of the join token"},
		{"controller", &clusterIdentity{K0sCA: identity}, k0sController, "runs as a controller, this command needs a worker"},
	}
	for _, tc := range cases {
		root, e := fakeHost(t)
		if tc.record != nil {
			if err := writeClusterIdentity(root, *tc.record); err != nil {
				t.Fatal(err)
			}
		}
		dataDir := filepath.Join(root, "var", "lib", "k0s")
		answerStatus(e, tc.role, dataDir)
		code, stdout, stderr := runJoinWithToken(t, root, dataDir, e, encryptionJoinToken(t, []string{"workload"}, token, nil), nil)
		if code != 1 || !strings.Contains(stderr, tc.want) {
			t.Fatalf("%s: exit %d\nstdout %s\nstderr %s", tc.name, code, stdout, stderr)
		}
		assertNoHostChange(t, root, e)
		record, err := readClusterIdentity(root)
		if err != nil || (record == nil) != (tc.record == nil) || (record != nil && *record != *tc.record) {
			t.Fatalf("%s: a refused join must keep the record: %+v %v", tc.name, record, err)
		}
	}
}
