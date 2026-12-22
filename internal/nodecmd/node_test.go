package nodecmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/operator"
)

func nodeDeps(removed *[]string, removeErr error) NodeRemoveDeps {
	return NodeRemoveDeps{
		Env: func(string, time.Duration, func(string)) (operator.RemoveEnv, error) {
			return operator.RemoveEnv{}, nil
		},
		Remove: func(_ context.Context, _ operator.RemoveEnv, name string) error {
			*removed = append(*removed, name)
			return removeErr
		},
		Hostname: func() (string, error) { return "n1", nil },
		Stat:     func(string) (os.FileInfo, error) { return nil, nil },
		Stdin:    strings.NewReader(""),
	}
}

func TestParseNodeRemoveFlagsTakesTheNameAnywhere(t *testing.T) {
	o, err := parseNodeRemoveFlags("", []string{"N3", "--yes", "--timeout", "1h"}, io.Discard)
	if err != nil || o.name != "n3" || !o.yes || o.timeout != time.Hour {
		t.Fatalf("options %+v err %v", o, err)
	}
	if _, err := parseNodeRemoveFlags("", []string{"--yes"}, io.Discard); err == nil {
		t.Fatal("a missing name must fail")
	}
	if _, err := parseNodeRemoveFlags("", []string{"a", "b"}, io.Discard); err == nil {
		t.Fatal("two names must fail")
	}
}

func TestNodeRemoveRefusesToRemoveItsOwnHost(t *testing.T) {
	var removed []string
	var stderr bytes.Buffer
	code := RunNodeRemove(context.Background(), nodeRemoveOptions{name: "n1", yes: true, timeout: time.Minute}, nodeDeps(&removed, nil), io.Discard, &stderr)
	if code != 1 || len(removed) != 0 || !strings.Contains(stderr.String(), "n1 is this host") {
		t.Fatalf("code %d removed %v stderr %q", code, removed, stderr.String())
	}
}

func TestNodeRemoveNeedsTheAdminKubeconfig(t *testing.T) {
	var removed []string
	deps := nodeDeps(&removed, nil)
	deps.Stat = func(string) (os.FileInfo, error) { return nil, os.ErrNotExist }
	var stderr bytes.Buffer
	if code := RunNodeRemove(context.Background(), nodeRemoveOptions{name: "n3", yes: true, timeout: time.Minute}, deps, io.Discard, &stderr); code != 1 || len(removed) != 0 || !strings.Contains(stderr.String(), "run this on a controller") {
		t.Fatalf("code %d removed %v stderr %q", code, removed, stderr.String())
	}
}

func TestNodeRemoveAsksForTheHostName(t *testing.T) {
	var removed []string
	deps := nodeDeps(&removed, nil)
	deps.Stdin = strings.NewReader("yes\n")
	if code := RunNodeRemove(context.Background(), nodeRemoveOptions{name: "n3", timeout: time.Minute}, deps, io.Discard, io.Discard); code != 1 || len(removed) != 0 {
		t.Fatalf("a wrong answer must abort: code %d removed %v", code, removed)
	}
	deps.Stdin = strings.NewReader("n3\n")
	if code := RunNodeRemove(context.Background(), nodeRemoveOptions{name: "n3", timeout: time.Minute}, deps, io.Discard, io.Discard); code != 0 || len(removed) != 1 || removed[0] != "n3" {
		t.Fatalf("code %d removed %v", code, removed)
	}
}

func TestNodeRemoveTellsHowToResume(t *testing.T) {
	var removed []string
	var stderr bytes.Buffer
	err := &operator.RemovalIncompleteError{Host: "n3", Step: "drain", Err: errors.New("boom")}
	code := RunNodeRemove(context.Background(), nodeRemoveOptions{name: "n3", yes: true, timeout: time.Minute}, nodeDeps(&removed, err), io.Discard, &stderr)
	if code != 1 || !strings.Contains(stderr.String(), "n3: drain: boom") || !strings.Contains(stderr.String(), "Run `bedrock node remove n3` again to continue") {
		t.Fatalf("code %d stderr %q", code, stderr.String())
	}
}

// A refusal changed nothing: it must say why and never suggest a second run.
func TestNodeRemoveRefusalDoesNotSuggestRunningAgain(t *testing.T) {
	var removed []string
	var stderr bytes.Buffer
	refused := &operator.RemovalRefusedError{Host: "n3", Problems: []string{"etcd: removing n3 leaves 2 controllers; a highly available control plane needs 3. Join a replacement controller first"}}
	code := RunNodeRemove(context.Background(), nodeRemoveOptions{name: "n3", yes: true, timeout: time.Minute}, nodeDeps(&removed, fmt.Errorf("wrapped: %w", refused)), io.Discard, &stderr)
	out := stderr.String()
	if code != 1 || !strings.Contains(out, "refusing to remove n3") || !strings.Contains(out, "Join a replacement controller first") || !strings.Contains(out, "Nothing was changed") {
		t.Fatalf("code %d stderr %q", code, out)
	}
	if strings.Contains(out, "again") {
		t.Fatalf("a refusal must not suggest running again: %q", out)
	}
}

func TestNodeRemoveErrorBeforeTheStartDoesNotSuggestContinuing(t *testing.T) {
	var removed []string
	var stderr bytes.Buffer
	code := RunNodeRemove(context.Background(), nodeRemoveOptions{name: "n3", yes: true, timeout: time.Minute}, nodeDeps(&removed, errors.New("ceph status: no mon")), io.Discard, &stderr)
	if code != 1 || !strings.Contains(stderr.String(), "ceph status: no mon") || strings.Contains(stderr.String(), "again to continue") {
		t.Fatalf("code %d stderr %q", code, stderr.String())
	}
}

func TestPluginNodeCommandNamesItselfAndNeedsNoController(t *testing.T) {
	var removed []string
	deps := nodeDeps(&removed, errors.New("boom"))
	deps.Stat, deps.Hostname = nil, nil
	var program string
	remove := deps.Remove
	deps.Remove = func(ctx context.Context, env operator.RemoveEnv, name string) error {
		program = env.Program
		return remove(ctx, env, name)
	}
	var stderr bytes.Buffer
	command := Command{Program: "kubectl bedrock", Remove: deps}
	if code := command.Run(context.Background(), []string{"remove", "n1", "--yes"}, io.Discard, &stderr); code != 1 || len(removed) != 1 || program != "kubectl bedrock" {
		t.Fatalf("code %d removed %v program %q stderr %q", code, removed, program, stderr.String())
	}
	stderr.Reset()
	command.Run(context.Background(), []string{"remove", "n1", "--dead", "--yes"}, io.Discard, &stderr)
	if !strings.Contains(stderr.String(), "run kubectl bedrock node remove n1 --dead --confirm-powered-off") {
		t.Fatalf("stderr %q", stderr.String())
	}
	stderr.Reset()
	command.Run(context.Background(), []string{"bogus"}, io.Discard, &stderr)
	if !strings.Contains(stderr.String(), "kubectl bedrock node remove NAME") || !strings.Contains(stderr.String(), "kubectl bedrock node fence NAME") {
		t.Fatalf("usage %q", stderr.String())
	}
}

func TestSuggestedCommandsKeepTheCluster(t *testing.T) {
	var removed []string
	var program string
	deps := nodeDeps(&removed, &operator.RemovalIncompleteError{Host: "n1", Step: "drain", Err: errors.New("timeout")})
	deps.Stat, deps.Hostname = nil, nil
	remove := deps.Remove
	deps.Remove = func(ctx context.Context, env operator.RemoveEnv, name string) error {
		program = env.Program
		return remove(ctx, env, name)
	}
	const flags = " --context other"
	run := func(command Command, args ...string) string {
		var output bytes.Buffer
		command.Program, command.Flags = "kubectl bedrock", flags
		command.Run(context.Background(), args, &output, &output)
		return output.String()
	}
	for _, c := range []struct{ output, want string }{
		{run(Command{Remove: deps}, "remove", "n1", "--yes"), "kubectl bedrock node remove n1 --context other` again"},
		{run(Command{Remove: deps}, "remove", "n1", "--dead"), "node remove n1 --dead --confirm-powered-off --context other"},
		{run(Command{Maintenance: maintenanceDeps(maintenanceClient(t, &platformv1.Host{ObjectMeta: metav1.ObjectMeta{Name: "n3"}}))}, "maintenance", "on", "n3"), "node maintenance status n3 --context other"},
		{run(Command{Maintenance: maintenanceDeps(maintenanceClient(t, &platformv1.Host{ObjectMeta: metav1.ObjectMeta{Name: "n3"}}))}, "maintenance", "on", "n3", "--wait", "--timeout", "20ms"), "node maintenance status n3 --context other"},
		{run(Command{Fence: fenceDeps(fenceClient(t, true, true, nil), "")}, "fence", "n3"), "node remove n3 --context other"},
		{run(Command{Fence: fenceDeps(fenceClient(t, false, false, nil), "")}, "fence", "n3"), "node fence n3 --confirm-powered-off --context other"},
		{run(Command{Fence: fenceDeps(fenceClient(t, false, true, nil), "")}, "fence", "n3", "--yes", "--wait", "20ms"), "(kubectl get host n3 -o yaml --context other)"},
		{run(Command{Fence: fenceDeps(fenceClient(t, false, true, nil), "")}, "fence", "n3", "--yes", "--wait", "20ms"), "Follow it with kubectl get host n3 -o yaml --context other"},
	} {
		if !strings.Contains(c.output, c.want) {
			t.Errorf("output %q must say %q", c.output, c.want)
		}
	}
	if program != "kubectl bedrock"+flags {
		t.Errorf("the hints of the operator get %q", program)
	}
}

func TestConfirmationEndsOnAnInterrupt(t *testing.T) {
	stdin, writer := io.Pipe()
	defer writer.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if confirmName(ctx, stdin, io.Discard, "? ", "n1") {
		t.Fatal("an interrupted question must not confirm")
	}
}
