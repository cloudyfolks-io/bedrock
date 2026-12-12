package cli

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/cloudyfolks-io/bedrock/api/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/operator"
)

// gateReader serves the Host with the gate statuses one read after the
// other, and repeats the last one.
type gateReader struct {
	client.Reader
	mu    sync.Mutex
	gates []*v1alpha1.RebootGateStatus
	reads int
}

func (g *gateReader) Get(_ context.Context, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	host := obj.(*v1alpha1.Host)
	host.Name = key.Name
	host.Status.RebootGate = g.gates[min(g.reads, len(g.gates)-1)]
	g.reads++
	return nil
}

func gateAt(allowed bool, at time.Time, message string) *v1alpha1.RebootGateStatus {
	return &v1alpha1.RebootGateStatus{Allowed: allowed, CheckedAt: metav1.NewTime(at), Message: message}
}

var gateOptions = rebootGateOptions{node: "n2", wait: 2 * time.Second, interval: time.Millisecond}

// The gate at the start is old: it allowed the reboot before the drain.
// Only a check made after the start counts, whatever the clocks say.
func TestRebootGateWaitsForACheckAfterItsStart(t *testing.T) {
	start := time.Date(2026, 12, 11, 7, 20, 0, 0, time.UTC)
	reader := &gateReader{gates: []*v1alpha1.RebootGateStatus{
		gateAt(true, start, ""),
		gateAt(true, start, ""),
		gateAt(false, start.Add(-time.Hour), "ceph: health is HEALTH_WARN"),
		gateAt(true, start.Add(-30*time.Minute), ""),
	}}
	var stdout, stderr bytes.Buffer
	if code := RunRebootGate(context.Background(), reader, gateOptions, &stdout, &stderr); code != 0 {
		t.Fatalf("code %d stderr %q", code, stderr.String())
	}
	if reader.reads != 4 || !strings.Contains(stderr.String(), "waits: ceph: health is HEALTH_WARN") || !strings.Contains(stdout.String(), "n2 may reboot") {
		t.Fatalf("reads %d stdout %q stderr %q", reader.reads, stdout.String(), stderr.String())
	}
}

func TestRebootGateRefusesWhenTheGateStaysClosed(t *testing.T) {
	start := time.Date(2026, 12, 11, 7, 20, 0, 0, time.UTC)
	reader := &gateReader{gates: []*v1alpha1.RebootGateStatus{nil, gateAt(false, start, "the Node n1 is cordoned")}}
	options := gateOptions
	options.wait = 50 * time.Millisecond
	var stderr bytes.Buffer
	if code := RunRebootGate(context.Background(), reader, options, io.Discard, &stderr); code != 1 || !strings.Contains(stderr.String(), "no reboot of n2 within 50ms: the Node n1 is cordoned") {
		t.Fatalf("code %d stderr %q", code, stderr.String())
	}
	stale := &gateReader{gates: []*v1alpha1.RebootGateStatus{gateAt(true, start, "")}}
	stderr.Reset()
	if code := RunRebootGate(context.Background(), stale, options, io.Discard, &stderr); code != 1 || !strings.Contains(stderr.String(), "the operator made no check") {
		t.Fatalf("an allowed gate from before the start must not count: code %d stderr %q", code, stderr.String())
	}
}

func TestRebootGateReadsTheHostWithTheNodeIdentity(t *testing.T) {
	scheme, err := operator.Scheme()
	if err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(&v1alpha1.Host{ObjectMeta: metav1.ObjectMeta{Name: "n2"}}).Build()
	options := gateOptions
	options.wait = 20 * time.Millisecond
	if code := RunRebootGate(context.Background(), c, options, io.Discard, io.Discard); code != 1 {
		t.Fatalf("code %d", code)
	}
	if code := RunRebootGate(context.Background(), c, rebootGateOptions{node: "missing", wait: time.Millisecond, interval: time.Millisecond}, io.Discard, io.Discard); code != 1 {
		t.Fatalf("a missing Host must fail: code %d", code)
	}
}

func TestRebootGateCommandIsRegistered(t *testing.T) {
	if _, ok := Commands()["reboot-gate"]; !ok {
		t.Fatal("Commands() must hold reboot-gate")
	}
}

// precheckReader serves the Host with the pre-lock checks one read after
// the other, and repeats the last one.
type precheckReader struct {
	client.Reader
	mu       sync.Mutex
	checks   []*v1alpha1.RebootGateStatus
	required bool
	reads    int
}

func (p *precheckReader) Get(_ context.Context, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	host := obj.(*v1alpha1.Host)
	host.Name = key.Name
	host.Status.RebootRequired = p.required
	host.Status.RebootPrecheck = p.checks[min(p.reads, len(p.checks)-1)]
	p.reads++
	return nil
}

// kured 1.23 runs its sentinel command before it takes the lock and drains
// the host. --check reports the reboot only for a pre-lock check made after
// it started: an old allowed check (the operator stopped, or Ceph went bad
// since) must not let kured drain the host.
func TestRebootCheckWantsAPrecheckAfterItsStart(t *testing.T) {
	start := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	reader := &precheckReader{required: true, checks: []*v1alpha1.RebootGateStatus{gateAt(true, start, ""), gateAt(true, start, ""), gateAt(true, start.Add(-time.Hour), "")}}
	var stdout, stderr bytes.Buffer
	if code := RunRebootCheck(context.Background(), reader, gateOptions, &stdout, &stderr); code != 0 || !strings.Contains(stdout.String(), "n2 needs a reboot and may take the lock") {
		t.Fatalf("code %d stdout %q stderr %q", code, stdout.String(), stderr.String())
	}
	options := gateOptions
	options.wait = 30 * time.Millisecond
	stale := &precheckReader{required: true, checks: []*v1alpha1.RebootGateStatus{gateAt(true, start, "")}}
	stderr.Reset()
	if code := RunRebootCheck(context.Background(), stale, options, io.Discard, &stderr); code != 2 || !strings.Contains(stderr.String(), "held before the lock: no check within 30ms: the operator made no check") {
		t.Fatalf("an allowed check from before the start must not count: code %d stderr %q", code, stderr.String())
	}
}

func TestRebootCheckHoldsWhenThePrecheckRefuses(t *testing.T) {
	start := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	reader := &precheckReader{required: true, checks: []*v1alpha1.RebootGateStatus{nil, gateAt(false, start, "the Node e2e-1 is cordoned")}}
	var stdout, stderr bytes.Buffer
	if code := RunRebootCheck(context.Background(), reader, gateOptions, &stdout, &stderr); code != 2 || stdout.Len() != 0 || !strings.Contains(stderr.String(), "n2 needs a reboot, held before the lock: the Node e2e-1 is cordoned") {
		t.Fatalf("code %d stdout %q stderr %q", code, stdout.String(), stderr.String())
	}
}

// During an upgrade the agent may be older than the operator and kured:
// it does not report the sentinel, so the operator makes no check, and no
// host reboots until the agents are new.
func TestRebootCheckHoldsUntilTheAgentReportsTheSentinel(t *testing.T) {
	start := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	reader := &precheckReader{checks: []*v1alpha1.RebootGateStatus{nil, gateAt(true, start, "")}}
	options := gateOptions
	options.wait = 30 * time.Millisecond
	var stderr bytes.Buffer
	if code := RunRebootCheck(context.Background(), reader, options, io.Discard, &stderr); code != 2 || !strings.Contains(stderr.String(), "the agent does not report the sentinel") {
		t.Fatalf("code %d stderr %q", code, stderr.String())
	}
	scheme, err := operator.Scheme()
	if err != nil {
		t.Fatal(err)
	}
	missing := fake.NewClientBuilder().WithScheme(scheme).Build()
	stderr.Reset()
	if code := RunRebootCheck(context.Background(), missing, options, io.Discard, &stderr); code != 2 {
		t.Fatalf("a Host that cannot be read must hold the reboot: code %d stderr %q", code, stderr.String())
	}
}

func TestRebootCheckCommandReadsTheSentinelFirst(t *testing.T) {
	dir := t.TempDir()
	sentinel := filepath.Join(dir, "reboot-required")
	kubeconfig := filepath.Join(dir, "missing-kubelet.conf")
	var stderr bytes.Buffer
	if code := rebootGateCommand([]string{"--check", "--sentinel", sentinel, "--kubeconfig", kubeconfig, "--node", "n2"}, io.Discard, &stderr); code != 1 || stderr.Len() != 0 {
		t.Fatalf("no sentinel: code %d stderr %q (exit 1 is a quiet 'no reboot' for kured)", code, stderr.String())
	}
	if err := os.WriteFile(sentinel, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if code := rebootGateCommand([]string{"--check", "--sentinel", sentinel, "--kubeconfig", kubeconfig, "--node", "n2"}, io.Discard, &stderr); code != 2 || stderr.Len() == 0 {
		t.Fatalf("no API server: code %d stderr %q", code, stderr.String())
	}
	if code := rebootGateCommand([]string{"--check", "--sentinel", sentinel, "--", "/bin/systemctl", "reboot"}, io.Discard, io.Discard); code != 2 {
		t.Fatalf("--check must never run a reboot command: code %d", code)
	}
}
