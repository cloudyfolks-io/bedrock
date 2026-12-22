package cli

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	coordinationv1 "k8s.io/api/coordination/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/cloudyfolks-io/bedrock/internal/operator"
)

func TestRestartK0sIsACommand(t *testing.T) {
	if _, ok := Commands()["restart-k0s"]; !ok {
		t.Fatal("Commands() must hold restart-k0s")
	}
}

func TestSchemeKnowsTheLeasesThatRestartK0sReads(t *testing.T) {
	scheme, err := operator.Scheme()
	if err != nil {
		t.Fatal(err)
	}
	if !scheme.Recognizes(coordinationv1.SchemeGroupVersion.WithKind("Lease")) {
		t.Fatal("no Lease in the client scheme")
	}
}

func TestRestartK0sUsesTheCredentialsOfTheRole(t *testing.T) {
	for controller, want := range map[bool]string{true: "var/lib/k0s/pki/admin.conf", false: "var/lib/k0s/kubelet.conf"} {
		h := newInstallHost(t, controller)
		var used string
		deps := restartK0sDeps{Client: func(path string) (client.Client, error) {
			used = path
			return nil, errors.New("stop here")
		}}
		var stdout, stderr bytes.Buffer
		if code := runRestartK0s(context.Background(), restartK0sOptions{root: h.root, node: "node-a"}, deps, &stdout, &stderr); code == 0 {
			t.Fatal("exit 0")
		}
		if used != filepath.Join(h.root, want) {
			t.Fatalf("controller %v used %s", controller, used)
		}
	}
}

func TestRestartK0sNeedsRootAndAnInstalledHost(t *testing.T) {
	for message, c := range map[string]struct {
		uid  int
		root string
	}{
		"as root":                           {uid: 1000, root: newInstallHost(t, true).root},
		"Bedrock did not install this host": {root: t.TempDir()},
	} {
		var stdout, stderr bytes.Buffer
		code := runRestartK0s(context.Background(), restartK0sOptions{root: c.root, node: "node-a"}, restartK0sDeps{Uid: c.uid}, &stdout, &stderr)
		if code != 1 || !strings.Contains(stderr.String(), message) {
			t.Fatalf("exit %d stderr %q, want %q", code, stderr.String(), message)
		}
	}
}
