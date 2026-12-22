package operator

import (
	"context"
	"strings"
	"testing"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/settings"
)

var renewNow = time.Date(2027, 3, 1, 3, 0, 0, 0, time.UTC)

func renewHost(name string, expiresIn time.Duration) platformv1.Host {
	notAfter := metav1.NewTime(renewNow.Add(expiresIn))
	reported := metav1.NewTime(renewNow.Add(-30 * time.Second))
	return platformv1.Host{
		ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: map[string]string{}},
		Spec:       platformv1.HostSpec{Roles: []string{platformv1.RoleControlPlane}},
		Status: platformv1.HostStatus{
			ReportedAt: &reported,
			Checks:     &platformv1.HostChecks{RenewableCertificatesNotAfter: &notAfter, EtcdMembers: 3, EtcdHealthy: true},
		},
	}
}

func renewInput(hosts ...platformv1.Host) certRenewalInput {
	in := certRenewalInput{Hosts: hosts, Enabled: true, Now: renewNow}
	for _, host := range hosts {
		renewed := metav1.NewMicroTime(renewNow.Add(-5 * time.Second))
		in.Leases = append(in.Leases, coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Name: host.Name}, Spec: coordinationv1.LeaseSpec{RenewTime: &renewed}})
		in.Nodes = append(in.Nodes, readyNode(host.Name, "amd64"))
	}
	return in
}

const year = 365 * 24 * time.Hour

func TestCertRenewalGrantsTheEarliestDueController(t *testing.T) {
	in := renewInput(renewHost("a", year), renewHost("b", 40*24*time.Hour), renewHost("c", 20*24*time.Hour))
	got := nextCertRenewal(in)
	if got.Grant != "c" || len(got.Revoke) != 0 {
		t.Fatalf("decision %+v: c expires first", got)
	}
}

func TestCertRenewalDoesNothingWhileNoCertificateIsDue(t *testing.T) {
	in := renewInput(renewHost("a", year), renewHost("b", 61*24*time.Hour))
	if got := nextCertRenewal(in); got.Grant != "" || got.Waiting != "" || len(got.Revoke) != 0 {
		t.Fatalf("decision %+v", got)
	}
	if certRenewalWanted(in.Hosts, renewNow) {
		t.Fatal("the cheap check must skip the lists")
	}
}

func TestCertRenewalGrantsOneControllerAtATime(t *testing.T) {
	a := renewHost("a", 10*24*time.Hour)
	a.Annotations[platformv1.AnnotationCertificateRenew] = renewNow.Add(-time.Minute).Format(time.RFC3339)
	got := nextCertRenewal(renewInput(a, renewHost("b", 10*24*time.Hour), renewHost("c", year)))
	if got.Grant != "" || len(got.Revoke) != 0 || !strings.Contains(got.Waiting, "host a renews") {
		t.Fatalf("decision %+v: b waits for a", got)
	}
}

func TestCertRenewalEndsTheGrantWhenTheHostReportsNewCertificates(t *testing.T) {
	a := renewHost("a", year)
	a.Annotations[platformv1.AnnotationCertificateRenew] = renewNow.Add(-3 * time.Minute).Format(time.RFC3339)
	got := nextCertRenewal(renewInput(a, renewHost("b", 10*24*time.Hour), renewHost("c", year)))
	if len(got.Revoke) != 1 || got.Revoke[0] != "a" || got.Grant != "b" {
		t.Fatalf("decision %+v: a is done, b is next", got)
	}
}

func TestCertRenewalKeepsTheGrantUntilAReportAfterIt(t *testing.T) {
	a := renewHost("a", year)
	a.Annotations[platformv1.AnnotationCertificateRenew] = renewNow.Format(time.RFC3339)
	got := nextCertRenewal(renewInput(a, renewHost("b", 10*24*time.Hour)))
	if len(got.Revoke) != 0 || got.Grant != "" {
		t.Fatalf("decision %+v: the report is older than the grant", got)
	}
}

func TestCertRenewalRevokesAnExpiredGrantAndWaitsADay(t *testing.T) {
	a := renewHost("a", 10*24*time.Hour)
	granted := renewNow.Add(-platformv1.CertificateRenewGrantLifetime - time.Minute)
	a.Annotations[platformv1.AnnotationCertificateRenew] = granted.Format(time.RFC3339)
	got := nextCertRenewal(renewInput(a, renewHost("b", year), renewHost("c", year)))
	if len(got.Revoke) != 1 || got.Revoke[0] != "a" {
		t.Fatalf("decision %+v: the expired grant must go", got)
	}
	// The revoke writes the last try only after the decision; on the lab
	// the same pass granted a again, and k0s restarted every 20 minutes.
	if got.Grant != "" || !strings.Contains(got.Waiting, "last renewal") {
		t.Fatalf("decision %+v: the revoked grant counts as the last try", got)
	}
	a.Annotations = map[string]string{platformv1.AnnotationCertificateRenewLast: granted.Format(time.RFC3339)}
	got = nextCertRenewal(renewInput(a, renewHost("b", year), renewHost("c", year)))
	if got.Grant != "" || !strings.Contains(got.Waiting, "last renewal") {
		t.Fatalf("decision %+v: a failed renewal waits a day", got)
	}
	in := renewInput(a, renewHost("b", year), renewHost("c", year))
	in.Now = granted.Add(platformv1.CertificateRenewRetry + time.Minute)
	for i := range in.Leases {
		renewed := metav1.NewMicroTime(in.Now.Add(-5 * time.Second))
		in.Leases[i].Spec.RenewTime = &renewed
	}
	for i := range in.Hosts {
		reported := metav1.NewTime(in.Now.Add(-30 * time.Second))
		in.Hosts[i].Status.ReportedAt = &reported
	}
	if got := nextCertRenewal(in); got.Grant != "a" {
		t.Fatalf("decision %+v: after a day it tries again", got)
	}
}

func TestCertRenewalWaitsForAHealthyEtcd(t *testing.T) {
	b := renewHost("b", year)
	b.Status.Checks.EtcdHealthy = false
	got := nextCertRenewal(renewInput(renewHost("a", 10*24*time.Hour), b, renewHost("c", year)))
	if got.Grant != "" || !strings.Contains(got.Waiting, "etcd") {
		t.Fatalf("decision %+v", got)
	}
	c := renewHost("c", year)
	c.Status.Checks.EtcdMembers = 2
	got = nextCertRenewal(renewInput(renewHost("a", 10*24*time.Hour), renewHost("b", year), c))
	if got.Grant != "" || !strings.Contains(got.Waiting, "members") {
		t.Fatalf("decision %+v: a missing member must hold the restart", got)
	}
}

func TestCertRenewalWaitsForAControllerNodeThatIsNotReady(t *testing.T) {
	in := renewInput(renewHost("a", 10*24*time.Hour), renewHost("b", year), renewHost("c", year))
	in.Nodes[1].Status.Conditions[0].Status = corev1.ConditionFalse
	if got := nextCertRenewal(in); got.Grant != "" || got.Waiting == "" {
		t.Fatalf("decision %+v", got)
	}
}

func TestCertRenewalWaitsForOtherGrants(t *testing.T) {
	for _, annotation := range []string{platformv1.AnnotationAuthnRestart, platformv1.AnnotationEncryptionApply} {
		b := renewHost("b", year)
		b.Annotations[annotation] = "x"
		if got := nextCertRenewal(renewInput(renewHost("a", 10*24*time.Hour), b, renewHost("c", year))); got.Grant != "" || !strings.Contains(got.Waiting, "host b holds") {
			t.Fatalf("%s: decision %+v", annotation, got)
		}
	}
}

func TestCertRenewalWaitsWhileAReleaseIsApplied(t *testing.T) {
	in := renewInput(renewHost("a", 10*24*time.Hour), renewHost("b", year), renewHost("c", year))
	in.Applying = true
	if got := nextCertRenewal(in); got.Grant != "" || !strings.Contains(got.Waiting, "release is being applied") {
		t.Fatalf("decision %+v", got)
	}
	in.Applying = false
	if got := nextCertRenewal(in); got.Grant != "a" {
		t.Fatalf("decision %+v", got)
	}
}

func TestCertRenewalFollowsTheMaintenanceWindow(t *testing.T) {
	a := renewHost("a", 10*24*time.Hour)
	a.Spec.MaintenanceWindow = "Sun 02:00-04:00"
	in := renewInput(a, renewHost("b", year), renewHost("c", year))
	if got := nextCertRenewal(in); got.Grant != "" || !strings.Contains(got.Waiting, "maintenance window") {
		t.Fatalf("decision %+v: %s is a Monday", got, renewNow.Weekday())
	}
	a.Spec.MaintenanceWindow = "Mon 02:00-04:00"
	if got := nextCertRenewal(renewInput(a, renewHost("b", year), renewHost("c", year))); got.Grant != "a" {
		t.Fatalf("decision %+v: inside the window", got)
	}
}

func TestCertRenewalSkipsAFencedHostAndWorkers(t *testing.T) {
	a := renewHost("a", 10*24*time.Hour)
	a.Status.Fencing = &platformv1.HostFencingStatus{Phase: "Fenced"}
	worker := renewHost("w", 10*24*time.Hour)
	worker.Spec.Roles = []string{platformv1.RoleWorkload}
	got := nextCertRenewal(renewInput(a, renewHost("b", 20*24*time.Hour), renewHost("c", year), worker))
	if got.Grant != "b" {
		t.Fatalf("decision %+v: the fenced a and the worker are skipped", got)
	}
}

func TestCertRenewalOffRevokesAndGrantsNothing(t *testing.T) {
	a := renewHost("a", 10*24*time.Hour)
	a.Annotations[platformv1.AnnotationCertificateRenew] = renewNow.Format(time.RFC3339)
	in := renewInput(a, renewHost("b", 10*24*time.Hour))
	in.Enabled = false
	got := nextCertRenewal(in)
	if got.Grant != "" || len(got.Revoke) != 1 || !strings.Contains(got.Waiting, settings.CertificatesAutoRenew) {
		t.Fatalf("decision %+v", got)
	}
}

func TestReconcileCertRenewalPatchesTheGrantAndTheLastTry(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	hosts := []platformv1.Host{renewHost("a", 10*24*time.Hour), renewHost("b", year), renewHost("c", year)}
	objects := []client.Object{}
	for i := range hosts {
		host := hosts[i]
		notAfter := metav1.NewTime(now.Add(host.Status.Checks.RenewableCertificatesNotAfter.Sub(renewNow)))
		reported := metav1.NewTime(now.Add(-30 * time.Second))
		host.Status.Checks.RenewableCertificatesNotAfter = &notAfter
		host.Status.ReportedAt = &reported
		node := readyNode(host.Name, "amd64")
		renewed := metav1.NewMicroTime(now.Add(-5 * time.Second))
		lease := &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Name: host.Name, Namespace: nodeLeaseNamespace}, Spec: coordinationv1.LeaseSpec{RenewTime: &renewed}}
		objects = append(objects, &host, &node, lease)
	}
	c := fake.NewClientBuilder().WithScheme(newTestScheme(t)).WithObjects(objects...).WithStatusSubresource(&platformv1.Host{}).Build()
	r := &HostReconciler{Client: c, APIReader: c}
	requeue, err := r.reconcileCertRenewal(ctx, now)
	if err != nil {
		t.Fatal(err)
	}
	var a platformv1.Host
	if err := c.Get(ctx, client.ObjectKey{Name: "a"}, &a); err != nil {
		t.Fatal(err)
	}
	if a.Annotations[platformv1.AnnotationCertificateRenew] != now.Format(time.RFC3339) || requeue != platformv1.CertificateRenewGrantLifetime {
		t.Fatalf("annotations %v requeue %s", a.Annotations, requeue)
	}
	later := now.Add(platformv1.CertificateRenewGrantLifetime + time.Minute)
	if _, err := r.reconcileCertRenewal(ctx, later); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(ctx, client.ObjectKey{Name: "a"}, &a); err != nil {
		t.Fatal(err)
	}
	if _, held := a.Annotations[platformv1.AnnotationCertificateRenew]; held || a.Annotations[platformv1.AnnotationCertificateRenewLast] != now.Format(time.RFC3339) {
		t.Fatalf("an expired grant must go and leave its time: %v", a.Annotations)
	}
}
