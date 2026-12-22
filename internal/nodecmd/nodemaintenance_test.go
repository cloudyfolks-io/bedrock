package nodecmd

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/operator"
)

var maintNow = time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)

func maintenanceClient(t *testing.T, host *platformv1.Host) client.Client {
	t.Helper()
	scheme, err := operator.Scheme()
	if err != nil {
		t.Fatal(err)
	}
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(host).WithStatusSubresource(&platformv1.Host{}).Build()
}

func maintenanceDeps(c client.Client) NodeMaintenanceDeps {
	return NodeMaintenanceDeps{Client: func(string) (client.Client, error) { return c, nil }, Now: func() time.Time { return maintNow }, Interval: time.Millisecond}
}

func getHost(t *testing.T, c client.Client) platformv1.Host {
	t.Helper()
	var host platformv1.Host
	if err := c.Get(context.Background(), client.ObjectKey{Name: "n3"}, &host); err != nil {
		t.Fatal(err)
	}
	return host
}

func maintenanceCondition(status metav1.ConditionStatus, reason, message string, generation int64) metav1.Condition {
	return metav1.Condition{Type: platformv1.ConditionMaintenanceMode, Status: status, Reason: reason, Message: message, ObservedGeneration: generation, LastTransitionTime: metav1.NewTime(maintNow.Add(-2 * time.Minute))}
}

func TestParseNodeMaintenanceFlags(t *testing.T) {
	o, err := parseNodeMaintenanceFlags("", []string{"on", "N3", "--wait", "--timeout", "5m"}, io.Discard)
	if err != nil || o.action != "on" || o.name != "n3" || !o.wait || o.timeout != 5*time.Minute {
		t.Fatalf("options %+v err %v", o, err)
	}
	o, err = parseNodeMaintenanceFlags("", []string{"off", "n3"}, io.Discard)
	if err != nil || o.action != "off" || o.wait || o.timeout != 30*time.Minute {
		t.Fatalf("options %+v err %v", o, err)
	}
	for _, args := range [][]string{nil, {"enter", "n3"}, {"on"}, {"on", "n3", "n4"}, {"status", "n3", "--wait"}} {
		if _, err := parseNodeMaintenanceFlags("", args, io.Discard); err == nil {
			t.Errorf("%v must fail", args)
		}
	}
	var stderr bytes.Buffer
	if code := (Command{}).Run(context.Background(), []string{"maintenance"}, io.Discard, &stderr); code != 2 || !strings.Contains(stderr.String(), "bedrock node maintenance on NAME") {
		t.Fatalf("code %d, usage %q", code, stderr.String())
	}
}

func TestNodeMaintenanceOnAndOffSetTheSpec(t *testing.T) {
	c := maintenanceClient(t, &platformv1.Host{ObjectMeta: metav1.ObjectMeta{Name: "n3"}})
	var stdout, stderr bytes.Buffer
	if code := RunNodeMaintenance(context.Background(), nodeMaintenanceOptions{action: "on", name: "n3"}, maintenanceDeps(c), &stdout, &stderr); code != 0 {
		t.Fatalf("code %d: %s", code, stderr.String())
	}
	if !getHost(t, c).Spec.Maintenance || !strings.Contains(stdout.String(), "maintenance of n3 requested") || !strings.Contains(stdout.String(), "bedrock node maintenance status n3") {
		t.Fatalf("spec %v, output %q", getHost(t, c).Spec.Maintenance, stdout.String())
	}
	stdout.Reset()
	if code := RunNodeMaintenance(context.Background(), nodeMaintenanceOptions{action: "on", name: "n3"}, maintenanceDeps(c), &stdout, &stderr); code != 0 || !strings.Contains(stdout.String(), "already true") {
		t.Fatalf("again: code %d, output %q", code, stdout.String())
	}
	if code := RunNodeMaintenance(context.Background(), nodeMaintenanceOptions{action: "off", name: "n3"}, maintenanceDeps(c), &stdout, &stderr); code != 0 || getHost(t, c).Spec.Maintenance {
		t.Fatalf("off: code %d, spec %v", code, getHost(t, c).Spec.Maintenance)
	}
	if code := RunNodeMaintenance(context.Background(), nodeMaintenanceOptions{action: "on", name: "n9"}, maintenanceDeps(c), &stdout, &stderr); code != 1 || !strings.Contains(stderr.String(), "host n9") {
		t.Fatalf("unknown host: code %d, %q", code, stderr.String())
	}
}

func TestNodeMaintenanceRefusesAHostThatIsRemoved(t *testing.T) {
	c := maintenanceClient(t, &platformv1.Host{ObjectMeta: metav1.ObjectMeta{Name: "n3", Annotations: map[string]string{operator.HostRemovingAnnotation: "2026-12-13T11:00:00Z"}}})
	var stderr bytes.Buffer
	if code := RunNodeMaintenance(context.Background(), nodeMaintenanceOptions{action: "on", name: "n3"}, maintenanceDeps(c), io.Discard, &stderr); code != 1 || !strings.Contains(stderr.String(), "bedrock node remove") {
		t.Fatalf("code %d, %q", code, stderr.String())
	}
	if getHost(t, c).Spec.Maintenance {
		t.Fatal("spec changed")
	}
}

// fakeMaintenanceOperator walks the Host through the phases the way the
// operator reports them, once spec.maintenance is set.
func fakeMaintenanceOperator(t *testing.T, ctx context.Context, c client.Client) {
	t.Helper()
	steps := []func(*platformv1.Host){
		func(h *platformv1.Host) {
			h.Status.Conditions = []metav1.Condition{maintenanceCondition(metav1.ConditionFalse, platformv1.ReasonMaintenanceRefused, "refused, checked again every 30 s (set spec.maintenance to false to cancel): ceph: 3 of 64 PGs are not active+clean", h.Generation)}
		},
		func(h *platformv1.Host) {
			h.Status.Maintenance = &platformv1.HostMaintenanceStatus{Phase: platformv1.MaintenancePhaseEntering, StartedAt: metav1.NewTime(maintNow)}
			h.Status.Conditions = []metav1.Condition{maintenanceCondition(metav1.ConditionFalse, platformv1.ReasonEnteringMaintenance, "Node cordoned; noout on osd.2; VMs left 1: tenant-a/web migrating (attempt 1)", h.Generation)}
		},
		func(h *platformv1.Host) {
			entered := metav1.NewTime(maintNow.Add(53 * time.Second))
			h.Status.Maintenance = &platformv1.HostMaintenanceStatus{Phase: platformv1.MaintenancePhaseInMaintenance, StartedAt: metav1.NewTime(maintNow), EnteredAt: &entered, NoOutOSDs: []int32{2}, Migrated: 1}
			h.Status.Conditions = []metav1.Condition{maintenanceCondition(metav1.ConditionTrue, platformv1.ReasonInMaintenance, "Node cordoned and drained; noout on osd.2; 1 VM live-migrated; entered in 53s", h.Generation)}
		},
	}
	go func() {
		for _, step := range steps {
			for {
				if ctx.Err() != nil {
					return
				}
				var host platformv1.Host
				if err := c.Get(ctx, client.ObjectKey{Name: "n3"}, &host); err == nil && host.Spec.Maintenance {
					step(&host)
					if err := c.Status().Update(ctx, &host); err == nil {
						break
					}
				}
				time.Sleep(time.Millisecond)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}()
}

func TestNodeMaintenanceOnWaitFollowsTheProgress(t *testing.T) {
	c := maintenanceClient(t, &platformv1.Host{ObjectMeta: metav1.ObjectMeta{Name: "n3"}})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fakeMaintenanceOperator(t, ctx, c)
	var stdout, stderr bytes.Buffer
	if code := RunNodeMaintenance(ctx, nodeMaintenanceOptions{action: "on", name: "n3", wait: true, timeout: 10 * time.Second}, maintenanceDeps(c), &stdout, &stderr); code != 0 {
		t.Fatalf("code %d: %s\n%s", code, stderr.String(), stdout.String())
	}
	out := stdout.String()
	for _, want := range []string{
		"12:00:00 MaintenanceRefused: refused, checked again every 30 s",
		"12:00:00 EnteringMaintenance: Node cordoned; noout on osd.2; VMs left 1",
		"12:00:00 InMaintenance: Node cordoned and drained",
		"n3 is in maintenance; end it with bedrock node maintenance off n3",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in\n%s", want, out)
		}
	}
	if strings.Count(out, "EnteringMaintenance") != 1 {
		t.Errorf("a line is printed once:\n%s", out)
	}
}

func TestNodeMaintenanceOffWaitTimesOut(t *testing.T) {
	host := &platformv1.Host{ObjectMeta: metav1.ObjectMeta{Name: "n3"}, Spec: platformv1.HostSpec{Maintenance: true}}
	c := maintenanceClient(t, host)
	host = func() *platformv1.Host { h := getHost(t, c); return &h }()
	leaving := metav1.NewTime(maintNow)
	host.Status.Maintenance = &platformv1.HostMaintenanceStatus{Phase: platformv1.MaintenancePhaseLeaving, StartedAt: metav1.NewTime(maintNow.Add(-time.Hour)), LeavingAt: &leaving, NoOutOSDs: []int32{2}}
	host.Status.Conditions = []metav1.Condition{maintenanceCondition(metav1.ConditionTrue, platformv1.ReasonLeavingMaintenance, "Node uncordoned; waiting for osd.2 of the host to be up before noout is cleared", host.Generation+1)}
	if err := c.Status().Update(context.Background(), host); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if code := RunNodeMaintenance(context.Background(), nodeMaintenanceOptions{action: "off", name: "n3", wait: true, timeout: 50 * time.Millisecond}, maintenanceDeps(c), &stdout, &stderr); code != 1 {
		t.Fatalf("code %d", code)
	}
	if !strings.Contains(stderr.String(), "LeavingMaintenance after 50ms; the operator goes on") {
		t.Fatalf("stderr %q", stderr.String())
	}

	// The operator finishes.
	done := getHost(t, c)
	done.Status.Maintenance = nil
	done.Status.Conditions = []metav1.Condition{maintenanceCondition(metav1.ConditionFalse, platformv1.ReasonNotInMaintenance, "left maintenance in 47s", done.Generation)}
	if err := c.Status().Update(context.Background(), &done); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	if code := RunNodeMaintenance(context.Background(), nodeMaintenanceOptions{action: "off", name: "n3", wait: true, timeout: time.Second}, maintenanceDeps(c), &stdout, &stderr); code != 0 || !strings.Contains(stdout.String(), "n3 is out of maintenance") {
		t.Fatalf("code %d, %q", code, stdout.String())
	}
}

func TestNodeMaintenanceStatus(t *testing.T) {
	entered := metav1.NewTime(maintNow.Add(-10 * time.Minute))
	cases := map[string]struct {
		host platformv1.Host
		want []string
	}{
		"never": {
			platformv1.Host{ObjectMeta: metav1.ObjectMeta{Name: "n3"}},
			[]string{"host:      n3\n", "requested: off (spec.maintenance)\n", "phase:     NotInMaintenance\n"},
		},
		"refused": {
			platformv1.Host{ObjectMeta: metav1.ObjectMeta{Name: "n3"}, Spec: platformv1.HostSpec{Maintenance: true}, Status: platformv1.HostStatus{Conditions: []metav1.Condition{
				maintenanceCondition(metav1.ConditionFalse, platformv1.ReasonMaintenanceRefused, "refused, checked again every 30 s (set spec.maintenance to false to cancel): the host n1 is in maintenance (InMaintenance): one host at a time; ceph: health HEALTH_WARN (OSD_DOWN)", 99),
			}}},
			[]string{"requested: on (spec.maintenance)\n", "phase:     MaintenanceRefused\n", "condition: False since 2026-12-13T11:58:00Z (2m0s ago), reason MaintenanceRefused\n", "refused:\n  - the host n1 is in maintenance (InMaintenance): one host at a time\n  - ceph: health HEALTH_WARN (OSD_DOWN)\n"},
		},
		"in maintenance": {
			platformv1.Host{ObjectMeta: metav1.ObjectMeta{Name: "n3"}, Spec: platformv1.HostSpec{Maintenance: true}, Status: platformv1.HostStatus{
				Maintenance: &platformv1.HostMaintenanceStatus{Phase: platformv1.MaintenancePhaseInMaintenance, StartedAt: metav1.NewTime(entered.Add(-53 * time.Second)), EnteredAt: &entered, NoOutOSDs: []int32{1, 4}, Migrated: 2},
				Conditions:  []metav1.Condition{maintenanceCondition(metav1.ConditionTrue, platformv1.ReasonInMaintenance, "Node cordoned and drained; noout on osd.1, osd.4; 2 VMs live-migrated; entered in 53s", 99)},
			}},
			[]string{"phase:     InMaintenance\n", "progress:  Node cordoned and drained; noout on osd.1, osd.4; 2 VMs live-migrated; entered in 53s\n", "started:   2026-12-13T11:49:07Z (10m53s ago)\n", "entered:   2026-12-13T11:50:00Z (10m0s ago), took 53s\n", "noout:     osd.1, osd.4\n", "migrated:  2 VMs\n"},
		},
		"one VM": {
			platformv1.Host{ObjectMeta: metav1.ObjectMeta{Name: "n3"}, Spec: platformv1.HostSpec{Maintenance: true}, Status: platformv1.HostStatus{
				Maintenance: &platformv1.HostMaintenanceStatus{Phase: platformv1.MaintenancePhaseInMaintenance, StartedAt: metav1.NewTime(entered.Add(-53 * time.Second)), EnteredAt: &entered, Migrated: 1},
				Conditions:  []metav1.Condition{maintenanceCondition(metav1.ConditionTrue, platformv1.ReasonInMaintenance, "Node cordoned and drained; 1 VM live-migrated; entered in 53s", 99)},
			}},
			[]string{"migrated:  1 VM\n", "condition: True since 2026-12-13T11:58:00Z (2m0s ago), reason InMaintenance\n"},
		},
		// Round 6: after the cancel of a refusal the condition stays False
		// since the refusal; the line must not say NotInMaintenance since
		// then.
		"refusal cancelled": {
			platformv1.Host{ObjectMeta: metav1.ObjectMeta{Name: "n3"}, Status: platformv1.HostStatus{Conditions: []metav1.Condition{
				maintenanceCondition(metav1.ConditionFalse, platformv1.ReasonNotInMaintenance, "the maintenance was refused and is no longer asked for", 99),
			}}},
			[]string{"phase:     NotInMaintenance\n", "condition: False since 2026-12-13T11:58:00Z (2m0s ago), reason NotInMaintenance\n"},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			c := maintenanceClient(t, &tc.host)
			var stdout bytes.Buffer
			if code := RunNodeMaintenance(context.Background(), nodeMaintenanceOptions{action: "status", name: "n3"}, maintenanceDeps(c), &stdout, io.Discard); code != 0 {
				t.Fatalf("code %d", code)
			}
			for _, want := range tc.want {
				if !strings.Contains(stdout.String(), want) {
					t.Errorf("missing %q in\n%s", want, stdout.String())
				}
			}
		})
	}
}

// Round 6: off on a host whose maintenance was refused and never started
// said that the operator uncordons it and waits for Ceph; it only cancels.
func TestNodeMaintenanceOffOfARefusalSaysItOnlyCancels(t *testing.T) {
	host := &platformv1.Host{ObjectMeta: metav1.ObjectMeta{Name: "n3"}, Spec: platformv1.HostSpec{Maintenance: true}}
	c := maintenanceClient(t, host)
	refused := getHost(t, c)
	refused.Status.Conditions = []metav1.Condition{maintenanceCondition(metav1.ConditionFalse, platformv1.ReasonMaintenanceRefused, "refused, checked again every 30 s (set spec.maintenance to false to cancel): ceph: health is HEALTH_WARN (OSD_FLAGS)", refused.Generation)}
	if err := c.Status().Update(context.Background(), &refused); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if code := RunNodeMaintenance(context.Background(), nodeMaintenanceOptions{action: "off", name: "n3"}, maintenanceDeps(c), &stdout, &stderr); code != 0 {
		t.Fatalf("code %d: %s", code, stderr.String())
	}
	if out := stdout.String(); !strings.Contains(out, "maintenance of n3 cancelled; it had not started, so the host is unchanged") || strings.Contains(out, "uncordons") {
		t.Fatalf("output %q", out)
	}

	// A maintenance that started is left by the operator.
	host = &platformv1.Host{ObjectMeta: metav1.ObjectMeta{Name: "n3"}, Spec: platformv1.HostSpec{Maintenance: true}}
	c = maintenanceClient(t, host)
	entered := getHost(t, c)
	entered.Status.Maintenance = &platformv1.HostMaintenanceStatus{Phase: platformv1.MaintenancePhaseInMaintenance, StartedAt: metav1.NewTime(maintNow.Add(-time.Hour))}
	if err := c.Status().Update(context.Background(), &entered); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	if code := RunNodeMaintenance(context.Background(), nodeMaintenanceOptions{action: "off", name: "n3"}, maintenanceDeps(c), &stdout, &stderr); code != 0 || !strings.Contains(stdout.String(), "the operator uncordons it and waits for its OSDs, its monitor and Ceph") {
		t.Fatalf("code %d, output %q", code, stdout.String())
	}
}
