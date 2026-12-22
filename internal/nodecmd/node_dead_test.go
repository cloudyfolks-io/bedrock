package nodecmd

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/cloudyfolks-io/bedrock/internal/operator"
)

func TestParseNodeRemoveFlagsTakesDead(t *testing.T) {
	o, err := parseNodeRemoveFlags("", []string{"n3", "--dead", "--confirm-powered-off", "--yes"}, io.Discard)
	if err != nil || o.name != "n3" || !o.dead || !o.confirmOff || !o.yes {
		t.Fatalf("options %+v err %v", o, err)
	}
	if o, err := parseNodeRemoveFlags("", []string{"n3"}, io.Discard); err != nil || o.dead || o.confirmOff {
		t.Fatalf("--dead must be off by default: %+v %v", o, err)
	}
	if !strings.Contains(nodeUsage, "bedrock node remove NAME [--dead --confirm-powered-off] [--yes]") {
		t.Fatalf("usage %q", nodeUsage)
	}
}

func deadDeps(got *[]bool) NodeRemoveDeps {
	var removed []string
	deps := nodeDeps(&removed, nil)
	deps.Remove = func(_ context.Context, env operator.RemoveEnv, _ string) error {
		*got = append(*got, env.Dead)
		return nil
	}
	return deps
}

func TestNodeRemoveDeadNeedsTheConfirmationOfThePowerOff(t *testing.T) {
	var got []bool
	var stderr bytes.Buffer
	code := RunNodeRemove(context.Background(), nodeRemoveOptions{name: "n3", yes: true, dead: true, timeout: time.Minute}, deadDeps(&got), io.Discard, &stderr)
	if code != 1 || len(got) != 0 || !strings.Contains(stderr.String(), "Make sure that n3 is powered off (or cut from every network), then run bedrock node remove n3 --dead --confirm-powered-off") {
		t.Fatalf("code %d removed %v stderr %q", code, got, stderr.String())
	}
	stderr.Reset()
	code = RunNodeRemove(context.Background(), nodeRemoveOptions{name: "n3", yes: true, confirmOff: true, timeout: time.Minute}, deadDeps(&got), io.Discard, &stderr)
	if code != 1 || len(got) != 0 || !strings.Contains(stderr.String(), "--confirm-powered-off goes with --dead") {
		t.Fatalf("code %d removed %v stderr %q", code, got, stderr.String())
	}
}

func TestNodeRemoveDeadAsksToConfirmThePowerOff(t *testing.T) {
	var got []bool
	deps := deadDeps(&got)
	var stdout bytes.Buffer
	o := nodeRemoveOptions{name: "n3", dead: true, confirmOff: true, timeout: time.Minute}
	deps.Stdin = strings.NewReader("yes\n")
	if code := RunNodeRemove(context.Background(), o, deps, &stdout, io.Discard); code != 1 || len(got) != 0 {
		t.Fatalf("a wrong answer must abort: code %d removed %v", code, got)
	}
	if !strings.Contains(stdout.String(), "Confirm that n3 is POWERED OFF (or cut from every network)") {
		t.Fatalf("prompt %q", stdout.String())
	}
	deps.Stdin = strings.NewReader("n3\n")
	if code := RunNodeRemove(context.Background(), o, deps, io.Discard, io.Discard); code != 0 {
		t.Fatalf("code %d", code)
	}
	o.yes = true
	if code := RunNodeRemove(context.Background(), o, deps, io.Discard, io.Discard); code != 0 {
		t.Fatalf("--yes must skip the prompt: code %d", code)
	}
	if code := RunNodeRemove(context.Background(), nodeRemoveOptions{name: "n3", yes: true, timeout: time.Minute}, deps, io.Discard, io.Discard); code != 0 {
		t.Fatalf("code %d", code)
	}
	if len(got) != 3 || !got[0] || !got[1] || got[2] {
		t.Fatalf("dead passed %v, want [true true false]", got)
	}
}

// The refusal of a dead host names --dead: the CLI must print the hints and
// not tell the operator to fix the problems first.
func TestNodeRemovePrintsTheHintsOfARefusal(t *testing.T) {
	var removed []string
	var stderr bytes.Buffer
	refused := &operator.RemovalRefusedError{Host: "n3", Problems: []string{"etcd: removing n3 leaves 2 controllers"},
		Hints: []string{"Then `bedrock node remove n3 --dead --confirm-powered-off` removes it"}}
	code := RunNodeRemove(context.Background(), nodeRemoveOptions{name: "n3", yes: true, timeout: time.Minute}, nodeDeps(&removed, refused), io.Discard, &stderr)
	out := stderr.String()
	if code != 1 || !strings.Contains(out, "\nThen `bedrock node remove n3 --dead --confirm-powered-off` removes it\nNothing was changed.\n") || strings.Contains(out, "Fix the problems above") {
		t.Fatalf("code %d stderr %q", code, out)
	}
}
