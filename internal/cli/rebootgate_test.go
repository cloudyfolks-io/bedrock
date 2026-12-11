package cli

import (
	"bytes"
	"context"
	"io"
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
