package operator

import (
	"context"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
)

func legsGuardReconciler(t *testing.T) (*ClusterReconciler, client.Client, *record.FakeRecorder) {
	t.Helper()
	r, c := nodePortReconciler(t, "")
	recorder := record.NewFakeRecorder(4)
	r.Recorder = recorder
	return r, c, recorder
}

func setTenantLegs(t *testing.T, c client.Client, legs []platformv1.TenantLegSpec) {
	t.Helper()
	var cluster platformv1.Cluster
	if err := c.Get(context.Background(), client.ObjectKey{Name: platformv1.ClusterName}, &cluster); err != nil {
		t.Fatal(err)
	}
	cluster.Spec.TenantLegs = legs
	if err := c.Update(context.Background(), &cluster); err != nil {
		t.Fatal(err)
	}
}

func legsGuardedCondition(t *testing.T, c client.Client) *metav1.Condition {
	t.Helper()
	return clusterConditionOf(t, c, platformv1.ConditionTenantLegsGuarded)
}

func TestTenantLegsGuardedFollowsTheList(t *testing.T) {
	r, c, recorder := legsGuardReconciler(t)
	ctx := context.Background()
	if err := r.reconcileTenantLegs(ctx); err != nil {
		t.Fatal(err)
	}
	if got := legsGuardedCondition(t, c); got != nil {
		t.Fatalf("a cluster that never had legs has no condition: %+v", got)
	}
	setTenantLegs(t, c, []platformv1.TenantLegSpec{{Interface: "br-public.30"}})
	if err := r.reconcileTenantLegs(ctx); err != nil {
		t.Fatal(err)
	}
	if got := legsGuardedCondition(t, c); got == nil || got.Status != metav1.ConditionTrue || got.Reason != "Guarded" {
		t.Fatalf("condition %+v", got)
	}
	setTenantLegs(t, c, nil)
	if err := r.reconcileTenantLegs(ctx); err != nil {
		t.Fatal(err)
	}
	if got := legsGuardedCondition(t, c); got == nil || got.Status != metav1.ConditionFalse || got.Reason != "NoTenantLegs" {
		t.Fatalf("condition %+v", got)
	}
	select {
	case event := <-recorder.Events:
		if !strings.HasPrefix(event, "Warning NoTenantLegs ") {
			t.Fatalf("event %q", event)
		}
	default:
		t.Fatal("removing the legs must raise a Warning event")
	}
}

func TestTenantLegsRemovalWarnsOnce(t *testing.T) {
	r, c, recorder := legsGuardReconciler(t)
	ctx := context.Background()
	setTenantLegs(t, c, []platformv1.TenantLegSpec{{Interface: "br-public.30"}})
	if err := r.reconcileTenantLegs(ctx); err != nil {
		t.Fatal(err)
	}
	setTenantLegs(t, c, nil)
	for range 3 {
		if err := r.reconcileTenantLegs(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if len(recorder.Events) != 1 {
		t.Fatalf("want one event, got %d", len(recorder.Events))
	}
}

func TestTenantLegsReturnGuardsAgain(t *testing.T) {
	r, c, _ := legsGuardReconciler(t)
	ctx := context.Background()
	setTenantLegs(t, c, []platformv1.TenantLegSpec{{Interface: "br-public.30"}})
	if err := r.reconcileTenantLegs(ctx); err != nil {
		t.Fatal(err)
	}
	setTenantLegs(t, c, nil)
	if err := r.reconcileTenantLegs(ctx); err != nil {
		t.Fatal(err)
	}
	setTenantLegs(t, c, []platformv1.TenantLegSpec{{Interface: "br-public.30"}})
	if err := r.reconcileTenantLegs(ctx); err != nil {
		t.Fatal(err)
	}
	if got := legsGuardedCondition(t, c); got == nil || got.Status != metav1.ConditionTrue {
		t.Fatalf("condition %+v", got)
	}
}

func managedHost(name string, applied metav1.ConditionStatus) *platformv1.Host {
	return &platformv1.Host{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       platformv1.HostSpec{Management: platformv1.ManagementSpec{Enabled: true}},
		Status: platformv1.HostStatus{Conditions: []metav1.Condition{
			{Type: platformv1.ConditionManagementApplied, Status: applied, Reason: "r"},
			{Type: platformv1.ConditionTenantLegsPresent, Status: metav1.ConditionTrue, Reason: "Present"},
		}},
	}
}

func TestTenantLegsGuardedNeedsEveryHostToApplyTheGuard(t *testing.T) {
	r, c, _ := legsGuardReconciler(t)
	ctx := context.Background()
	for _, host := range []*platformv1.Host{managedHost("node-a", metav1.ConditionTrue), managedHost("node-b", metav1.ConditionFalse)} {
		if err := c.Create(ctx, host); err != nil {
			t.Fatal(err)
		}
	}
	setTenantLegs(t, c, []platformv1.TenantLegSpec{{Interface: "br-public.30"}})
	if err := r.reconcileTenantLegs(ctx); err != nil {
		t.Fatal(err)
	}
	got := legsGuardedCondition(t, c)
	if got == nil || got.Status != metav1.ConditionFalse || got.Reason != "HostsNotGuarded" || !strings.Contains(got.Message, "node-b") || strings.Contains(got.Message, "node-a") {
		t.Fatalf("condition %+v", got)
	}
	var node platformv1.Host
	if err := c.Get(ctx, client.ObjectKey{Name: "node-b"}, &node); err != nil {
		t.Fatal(err)
	}
	node.Status.Conditions[0].Status = metav1.ConditionTrue
	if err := c.Update(ctx, &node); err != nil {
		t.Fatal(err)
	}
	if err := r.reconcileTenantLegs(ctx); err != nil {
		t.Fatal(err)
	}
	if got := legsGuardedCondition(t, c); got == nil || got.Status != metav1.ConditionTrue || got.Reason != "Guarded" {
		t.Fatalf("condition %+v", got)
	}
}

func TestTenantLegsGuardedNeedsPresentLegsOnManagedHosts(t *testing.T) {
	cases := []struct {
		name       string
		conditions []metav1.Condition
		wantStatus metav1.ConditionStatus
		wantReason string
	}{
		{"not reported yet", []metav1.Condition{{Type: platformv1.ConditionManagementApplied, Status: metav1.ConditionTrue, Reason: "r"}}, metav1.ConditionFalse, "HostsNotGuarded"},
		{"guard failed", []metav1.Condition{
			{Type: platformv1.ConditionManagementApplied, Status: metav1.ConditionTrue, Reason: "r"},
			{Type: platformv1.ConditionTenantLegsPresent, Status: metav1.ConditionFalse, Reason: "GuardFailed"},
		}, metav1.ConditionFalse, "HostsNotGuarded"},
		{"missing interface", []metav1.Condition{
			{Type: platformv1.ConditionManagementApplied, Status: metav1.ConditionTrue, Reason: "r"},
			{Type: platformv1.ConditionTenantLegsPresent, Status: metav1.ConditionFalse, Reason: "LegInterfaceMissing", Message: "br-public.30"},
		}, metav1.ConditionFalse, "LegInterfaceMissing"},
		{"all present", []metav1.Condition{
			{Type: platformv1.ConditionManagementApplied, Status: metav1.ConditionTrue, Reason: "r"},
			{Type: platformv1.ConditionTenantLegsPresent, Status: metav1.ConditionTrue, Reason: "Present"},
		}, metav1.ConditionTrue, "Guarded"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r, c, _ := legsGuardReconciler(t)
			host := managedHost("node-a", metav1.ConditionTrue)
			host.Status.Conditions = tc.conditions
			if err := c.Create(context.Background(), host); err != nil {
				t.Fatal(err)
			}
			setTenantLegs(t, c, []platformv1.TenantLegSpec{{Interface: "br-public.30"}})
			if err := r.reconcileTenantLegs(context.Background()); err != nil {
				t.Fatal(err)
			}
			got := legsGuardedCondition(t, c)
			if got == nil || got.Status != tc.wantStatus || got.Reason != tc.wantReason {
				t.Fatalf("condition %+v", got)
			}
			if tc.wantStatus == metav1.ConditionFalse && !strings.Contains(got.Message, "node-a") {
				t.Fatalf("message %q", got.Message)
			}
		})
	}
}

func unmanagedHost(name string) *platformv1.Host {
	return &platformv1.Host{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Status: platformv1.HostStatus{Conditions: []metav1.Condition{
			{Type: platformv1.ConditionManagementApplied, Status: metav1.ConditionFalse, Reason: "ManagementDisabled"},
		}},
	}
}

func TestTenantLegsGuardedNeedsManagementOnEveryHost(t *testing.T) {
	cases := []struct {
		name       string
		hosts      []*platformv1.Host
		wantStatus metav1.ConditionStatus
		wantNamed  []string
		wantAbsent []string
	}{
		{"unmanaged host", []*platformv1.Host{unmanagedHost("node-a")}, metav1.ConditionFalse, []string{"host node-a: management disabled"}, nil},
		{"managed guarded and unmanaged", []*platformv1.Host{managedHost("node-a", metav1.ConditionTrue), unmanagedHost("node-b")}, metav1.ConditionFalse, []string{"host node-b: management disabled"}, []string{"node-a"}},
		{"all managed and guarded", []*platformv1.Host{managedHost("node-a", metav1.ConditionTrue), managedHost("node-b", metav1.ConditionTrue)}, metav1.ConditionTrue, nil, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r, c, _ := legsGuardReconciler(t)
			for _, host := range tc.hosts {
				if err := c.Create(context.Background(), host); err != nil {
					t.Fatal(err)
				}
			}
			setTenantLegs(t, c, []platformv1.TenantLegSpec{{Interface: "br-public.30"}})
			if err := r.reconcileTenantLegs(context.Background()); err != nil {
				t.Fatal(err)
			}
			got := legsGuardedCondition(t, c)
			if got == nil || got.Status != tc.wantStatus {
				t.Fatalf("condition %+v", got)
			}
			if tc.wantStatus == metav1.ConditionFalse && got.Reason != "HostsNotGuarded" {
				t.Fatalf("reason %q", got.Reason)
			}
			for _, want := range tc.wantNamed {
				if !strings.Contains(got.Message, want) {
					t.Fatalf("message %q lacks %q", got.Message, want)
				}
			}
			for _, absent := range tc.wantAbsent {
				if strings.Contains(got.Message, absent) {
					t.Fatalf("message %q names %q", got.Message, absent)
				}
			}
		})
	}
}

func TestTenantLegsRemovalReplacesAFalseConditionOfTheOldList(t *testing.T) {
	for _, tc := range []struct {
		name   string
		hosts  []*platformv1.Host
		reason string
	}{
		{"host not guarded", []*platformv1.Host{managedHost("node-a", metav1.ConditionFalse)}, "HostsNotGuarded"},
		{"interface missing", []*platformv1.Host{{
			ObjectMeta: metav1.ObjectMeta{Name: "node-a"},
			Spec:       platformv1.HostSpec{Management: platformv1.ManagementSpec{Enabled: true}},
			Status: platformv1.HostStatus{Conditions: []metav1.Condition{
				{Type: platformv1.ConditionManagementApplied, Status: metav1.ConditionTrue, Reason: "r"},
				{Type: platformv1.ConditionTenantLegsPresent, Status: metav1.ConditionFalse, Reason: "LegInterfaceMissing", Message: "br-public.30"},
			}},
		}}, "LegInterfaceMissing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, c, recorder := legsGuardReconciler(t)
			ctx := context.Background()
			for _, host := range tc.hosts {
				if err := c.Create(ctx, host); err != nil {
					t.Fatal(err)
				}
			}
			setTenantLegs(t, c, []platformv1.TenantLegSpec{{Interface: "br-public.30"}})
			if err := r.reconcileTenantLegs(ctx); err != nil {
				t.Fatal(err)
			}
			if got := legsGuardedCondition(t, c); got == nil || got.Reason != tc.reason {
				t.Fatalf("condition %+v", got)
			}
			setTenantLegs(t, c, nil)
			for range 2 {
				if err := r.reconcileTenantLegs(ctx); err != nil {
					t.Fatal(err)
				}
			}
			got := legsGuardedCondition(t, c)
			if got == nil || got.Status != metav1.ConditionFalse || got.Reason != "NoTenantLegs" || strings.Contains(got.Message, "node-a") {
				t.Fatalf("the condition still describes the removed list: %+v", got)
			}
			if len(recorder.Events) != 1 {
				t.Fatalf("want one event, got %d", len(recorder.Events))
			}
		})
	}
}
