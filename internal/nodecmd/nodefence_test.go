package nodecmd

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/operator"
)

var fenceNow = time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

func fenceClient(t *testing.T, ready bool, bmc bool, fencing *platformv1.HostFencingStatus) client.Client {
	t.Helper()
	scheme, err := operator.Scheme()
	if err != nil {
		t.Fatal(err)
	}
	status := corev1.ConditionFalse
	if ready {
		status = corev1.ConditionTrue
	}
	host := &platformv1.Host{ObjectMeta: metav1.ObjectMeta{Name: "n3"}, Spec: platformv1.HostSpec{Roles: []string{platformv1.RoleWorkload}}, Status: platformv1.HostStatus{Fencing: fencing}}
	if bmc {
		host.Spec.BMC = &platformv1.BMCSpec{Address: "https://10.1.0.13", SecretRef: "bmc-n3"}
	}
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n3"}, Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: status}}}}
	renewed := metav1.NewMicroTime(fenceNow.Add(-time.Hour))
	if ready {
		renewed = metav1.NewMicroTime(fenceNow.Add(-5 * time.Second))
	}
	lease := &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Namespace: "kube-node-lease", Name: "n3"}, Spec: coordinationv1.LeaseSpec{RenewTime: &renewed}}
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(host, node, lease).WithStatusSubresource(&platformv1.Host{}).Build()
}

func fenceDeps(c client.Client, stdin string) NodeFenceDeps {
	return NodeFenceDeps{
		Client:   func(string) (client.Client, error) { return c, nil },
		Now:      func() time.Time { return fenceNow },
		Who:      func() string { return "admin@n1" },
		Stdin:    strings.NewReader(stdin),
		Interval: time.Millisecond,
	}
}

func annotationsOf(t *testing.T, c client.Client) map[string]string {
	t.Helper()
	var host platformv1.Host
	if err := c.Get(context.Background(), client.ObjectKey{Name: "n3"}, &host); err != nil {
		t.Fatal(err)
	}
	return host.Annotations
}

func TestParseNodeFenceFlags(t *testing.T) {
	o, err := parseNodeFenceFlags("", "fence", []string{"N3", "--confirm-powered-off", "--wait", "0"}, io.Discard)
	if err != nil || o.name != "n3" || !o.confirmOff || o.wait != 0 || o.unfence {
		t.Fatalf("options %+v err %v", o, err)
	}
	if _, err := parseNodeFenceFlags("", "unfence", []string{"n3", "--confirm-powered-off"}, io.Discard); err == nil {
		t.Fatal("unfence has no --confirm-powered-off")
	}
	if _, err := parseNodeFenceFlags("", "fence", nil, io.Discard); err == nil {
		t.Fatal("a missing name must fail")
	}
}

func TestNodeFenceRefusesAReadyNode(t *testing.T) {
	c := fenceClient(t, true, true, nil)
	var stderr bytes.Buffer
	code := RunNodeFence(context.Background(), nodeFenceOptions{name: "n3", confirmOff: true, yes: true}, fenceDeps(c, ""), io.Discard, &stderr)
	if code != 1 || !strings.Contains(stderr.String(), "is Ready") || len(annotationsOf(t, c)) != 0 {
		t.Fatalf("code %d stderr %q", code, stderr.String())
	}
}

func TestNodeFenceConfirmedOffAsksForTheNameAndWritesTheAnnotations(t *testing.T) {
	c := fenceClient(t, false, false, nil)
	var stdout bytes.Buffer
	if code := RunNodeFence(context.Background(), nodeFenceOptions{name: "n3", confirmOff: true}, fenceDeps(c, "yes\n"), &stdout, io.Discard); code != 1 || len(annotationsOf(t, c)) != 0 {
		t.Fatalf("a wrong answer must abort: code %d", code)
	}
	if !strings.Contains(stdout.String(), "POWERED OFF") {
		t.Fatalf("prompt %q", stdout.String())
	}
	if code := RunNodeFence(context.Background(), nodeFenceOptions{name: "n3", confirmOff: true}, fenceDeps(c, "n3\n"), io.Discard, io.Discard); code != 0 {
		t.Fatalf("code %d", code)
	}
	got := annotationsOf(t, c)
	if got[platformv1.AnnotationFenceConfirmedOff] != "2026-12-10T12:00:00Z" || got[platformv1.AnnotationFenceConfirmedBy] != "admin@n1" {
		t.Fatalf("annotations %v", got)
	}
}

func TestNodeFenceWithoutFlagNeedsABMC(t *testing.T) {
	c := fenceClient(t, false, false, nil)
	var stderr bytes.Buffer
	if code := RunNodeFence(context.Background(), nodeFenceOptions{name: "n3", yes: true}, fenceDeps(c, ""), io.Discard, &stderr); code != 1 || !strings.Contains(stderr.String(), "--confirm-powered-off") {
		t.Fatalf("code %d stderr %q", code, stderr.String())
	}
	c = fenceClient(t, false, true, nil)
	if code := RunNodeFence(context.Background(), nodeFenceOptions{name: "n3", yes: true}, fenceDeps(c, ""), io.Discard, io.Discard); code != 0 {
		t.Fatalf("code %d", code)
	}
	if got := annotationsOf(t, c)[platformv1.AnnotationFenceRequested]; got != "2026-12-10T12:00:00Z" {
		t.Fatalf("annotation %q", got)
	}
}

func TestNodeFenceFollowsTheStatus(t *testing.T) {
	c := fenceClient(t, false, false, &platformv1.HostFencingStatus{Phase: platformv1.FencePhaseFenced, Message: "fenced: done"})
	var stdout bytes.Buffer
	if code := RunNodeFence(context.Background(), nodeFenceOptions{name: "n3", confirmOff: true, yes: true, wait: time.Second}, fenceDeps(c, ""), &stdout, io.Discard); code != 0 || !strings.Contains(stdout.String(), "n3 is fenced") {
		t.Fatalf("code %d stdout %q", code, stdout.String())
	}
	c = fenceClient(t, false, false, &platformv1.HostFencingStatus{Phase: platformv1.FencePhaseAwaitingConfirmation, Message: "waiting"})
	var stderr bytes.Buffer
	if code := RunNodeFence(context.Background(), nodeFenceOptions{name: "n3", confirmOff: true, yes: true, wait: 20 * time.Millisecond}, fenceDeps(c, ""), io.Discard, &stderr); code != 1 || !strings.Contains(stderr.String(), "the operator goes on") {
		t.Fatalf("code %d stderr %q", code, stderr.String())
	}
}

func TestNodeUnfence(t *testing.T) {
	var stderr bytes.Buffer
	c := fenceClient(t, true, false, nil)
	if code := RunNodeFence(context.Background(), nodeFenceOptions{name: "n3", unfence: true, yes: true}, fenceDeps(c, ""), io.Discard, &stderr); code != 1 || !strings.Contains(stderr.String(), "is not fenced") {
		t.Fatalf("code %d stderr %q", code, stderr.String())
	}
	stderr.Reset()
	c = fenceClient(t, false, false, &platformv1.HostFencingStatus{Phase: platformv1.FencePhaseFenced})
	if code := RunNodeFence(context.Background(), nodeFenceOptions{name: "n3", unfence: true, yes: true}, fenceDeps(c, ""), io.Discard, &stderr); code != 1 || !strings.Contains(stderr.String(), "does not run") {
		t.Fatalf("code %d stderr %q", code, stderr.String())
	}
	c = fenceClient(t, true, false, &platformv1.HostFencingStatus{Phase: platformv1.FencePhaseFenced})
	if code := RunNodeFence(context.Background(), nodeFenceOptions{name: "n3", unfence: true}, fenceDeps(c, "n3\n"), io.Discard, io.Discard); code != 0 {
		t.Fatalf("code %d", code)
	}
	if got := annotationsOf(t, c)[platformv1.AnnotationUnfence]; got != "2026-12-10T12:00:00Z" {
		t.Fatalf("annotation %q", got)
	}
}

func TestNodeCommandUsageListsFence(t *testing.T) {
	var stderr bytes.Buffer
	if code := (Command{}).Run(context.Background(), []string{"bogus"}, io.Discard, &stderr); code != 2 || !strings.Contains(stderr.String(), "bedrock node fence NAME") {
		t.Fatalf("code %d stderr %q", code, stderr.String())
	}
}
