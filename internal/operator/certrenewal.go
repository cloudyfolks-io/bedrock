package operator

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/maintenance"
	"github.com/cloudyfolks-io/bedrock/internal/release"
	"github.com/cloudyfolks-io/bedrock/internal/settings"
)

// The operator grants a restart of k0s to one controller at a time when its
// k0s certificates expire within v1alpha1.CertificateRenewBefore (60 days).
// k0s signs them again from its CAs at every start. The grant waits for:
//
//   - the Setting certificates.auto-renew (default true),
//   - no release being applied and no other restart grant (authn restart,
//     encryption apply) on any Host,
//   - fresh reports and node leases of all controllers, every controller
//     Node Ready, and every controller reporting all etcd members healthy,
//     so the restart takes one member out of a full quorum,
//   - the maintenance window of the Host, when it has one,
//   - a Host that is not fenced and whose Node is Ready,
//   - one day since the last grant of the same Host.
//
// A grant ends when the Host reports certificates beyond the threshold after
// the grant, or after v1alpha1.CertificateRenewGrantLifetime.

type certRenewalInput struct {
	Hosts    []platformv1.Host
	Nodes    []corev1.Node
	Leases   []coordinationv1.Lease
	Applying bool
	Enabled  bool
	Now      time.Time
}

type certRenewalDecision struct {
	Grant  string
	Revoke []string
	// Waiting says why no Host got a grant while one is due.
	Waiting string
}

func certRenewed(host platformv1.Host, granted time.Time, now time.Time) bool {
	reported := host.Status.ReportedAt
	return reported != nil && reported.Time.After(granted) && !platformv1.CertificateRenewDue(host, now)
}

func certRenewalHolds(host platformv1.Host, now time.Time) bool {
	granted, ok := platformv1.CertificateRenewGrantTime(host)
	return ok && platformv1.CertificateRenewGrantFresh(host, now) && !certRenewed(host, granted, now)
}

func nextCertRenewal(in certRenewalInput) certRenewalDecision {
	var decision certRenewalDecision
	holding := ""
	for _, host := range in.Hosts {
		if _, annotated := host.Annotations[platformv1.AnnotationCertificateRenew]; !annotated {
			continue
		}
		if in.Enabled && certRenewalHolds(host, in.Now) {
			holding = host.Name
			continue
		}
		decision.Revoke = append(decision.Revoke, host.Name)
	}
	slices.Sort(decision.Revoke)
	due := dueForCertRenewal(in.Hosts, in.Now)
	if len(due) == 0 {
		return decision
	}
	if problem := certRenewalGate(in, holding); problem != "" {
		decision.Waiting = problem
		return decision
	}
	var skipped []string
	for _, host := range due {
		if problem := certRenewalHostProblem(host, in); problem != "" {
			skipped = append(skipped, host.Name+": "+problem)
			continue
		}
		decision.Grant = host.Name
		return decision
	}
	decision.Waiting = strings.Join(skipped, "; ")
	return decision
}

// dueForCertRenewal lists the controllers whose renewable certificates
// expire within the threshold, the earliest first.
func dueForCertRenewal(hosts []platformv1.Host, now time.Time) []platformv1.Host {
	var due []platformv1.Host
	for _, host := range hostsWithRole(hosts, platformv1.RoleControlPlane) {
		if platformv1.CertificateRenewDue(host, now) {
			due = append(due, host)
		}
	}
	slices.SortFunc(due, func(a, b platformv1.Host) int {
		if c := a.Status.Checks.RenewableCertificatesNotAfter.Compare(b.Status.Checks.RenewableCertificatesNotAfter.Time); c != 0 {
			return c
		}
		return strings.Compare(a.Name, b.Name)
	})
	return due
}

func certRenewalGate(in certRenewalInput, holding string) string {
	switch {
	case !in.Enabled:
		return "the Setting " + settings.CertificatesAutoRenew + " is false"
	case holding != "":
		return "host " + holding + " renews its certificates"
	case in.Applying:
		return "a release is being applied"
	}
	for _, host := range in.Hosts {
		if _, ok := host.Annotations[platformv1.AnnotationAuthnRestart]; ok {
			return "host " + host.Name + " holds an authn restart grant"
		}
		if _, ok := host.Annotations[platformv1.AnnotationEncryptionApply]; ok {
			return "host " + host.Name + " holds an encryption apply grant"
		}
	}
	return rotationGate(in.Hosts, in.Nodes, in.Leases, in.Now)
}

func certRenewalHostProblem(host platformv1.Host, in certRenewalInput) string {
	if phase := fencePhase(host); phase != "" {
		return "fencing phase " + phase
	}
	if node, ok := findNode(in.Nodes, host.Name); !ok || !nodeReady(node) {
		return "the Node is not Ready"
	}
	if last, ok := lastCertRenewal(host); ok && in.Now.Before(last.Add(platformv1.CertificateRenewRetry)) {
		return "the last renewal was at " + last.UTC().Format(time.RFC3339)
	}
	if host.Spec.MaintenanceWindow != "" {
		window, err := maintenance.Parse(host.Spec.MaintenanceWindow)
		if err != nil {
			return "invalid maintenance window: " + err.Error()
		}
		if !window.Open(in.Now) {
			return "outside the maintenance window " + host.Spec.MaintenanceWindow
		}
	}
	return ""
}

// lastCertRenewal is the time of the last grant of the Host. A grant that
// the same decision revokes counts: the revoke writes it to
// certificate-renew-last only after the decision.
func lastCertRenewal(host platformv1.Host) (time.Time, bool) {
	last, lastErr := time.Parse(time.RFC3339, host.Annotations[platformv1.AnnotationCertificateRenewLast])
	granted, hasGrant := platformv1.CertificateRenewGrantTime(host)
	switch {
	case hasGrant && (lastErr != nil || granted.After(last)):
		return granted, true
	case lastErr == nil:
		return last, true
	}
	return time.Time{}, false
}

// certRenewalWanted is the cheap check before the operator lists the Nodes
// and leases: a Host is due or holds a grant.
func certRenewalWanted(hosts []platformv1.Host, now time.Time) bool {
	return slices.ContainsFunc(hosts, func(host platformv1.Host) bool {
		_, annotated := host.Annotations[platformv1.AnnotationCertificateRenew]
		return annotated || (platformv1.HostHasRole(host, platformv1.RoleControlPlane) && platformv1.CertificateRenewDue(host, now))
	})
}

func (r *HostReconciler) reconcileCertRenewal(ctx context.Context, now time.Time) (time.Duration, error) {
	var hosts platformv1.HostList
	if err := r.APIReader.List(ctx, &hosts); err != nil {
		return 0, err
	}
	if !certRenewalWanted(hosts.Items, now) {
		return 0, nil
	}
	in, err := r.certRenewalInput(ctx, hosts.Items, now)
	if err != nil {
		return 0, err
	}
	decision := nextCertRenewal(in)
	for _, name := range decision.Revoke {
		host, _ := hostByName(hosts.Items, name)
		if err := r.patchHost(ctx, name, revokeCertRenewalPatch(host.Annotations[platformv1.AnnotationCertificateRenew])); err != nil {
			return 0, err
		}
	}
	if decision.Grant != "" {
		if err := r.patchHost(ctx, decision.Grant, grantCertRenewalPatch(now)); err != nil {
			return 0, err
		}
		return platformv1.CertificateRenewGrantLifetime, nil
	}
	if decision.Waiting != "" {
		ctrl.LoggerFrom(ctx).Info("certificate renewal waits", "reason", decision.Waiting)
		return 5 * time.Minute, nil
	}
	return 0, nil
}

func (r *HostReconciler) certRenewalInput(ctx context.Context, hosts []platformv1.Host, now time.Time) (certRenewalInput, error) {
	in := certRenewalInput{Hosts: hosts, Now: now}
	var nodes corev1.NodeList
	if err := r.APIReader.List(ctx, &nodes); err != nil {
		return in, err
	}
	var leases coordinationv1.LeaseList
	if err := r.APIReader.List(ctx, &leases, client.InNamespace(nodeLeaseNamespace)); err != nil {
		return in, err
	}
	var clusters platformv1.ClusterList
	if err := r.APIReader.List(ctx, &clusters); err != nil {
		return in, err
	}
	values, err := settingValues(ctx, r.Client)
	if err != nil {
		return in, err
	}
	in.Nodes, in.Leases = nodes.Items, leases.Items
	in.Applying = slices.ContainsFunc(clusters.Items, func(c platformv1.Cluster) bool { return release.Pending(c, r.Release) })
	in.Enabled = values[settings.CertificatesAutoRenew] != "false"
	return in, nil
}

func grantCertRenewalPatch(at time.Time) client.Patch {
	return client.RawPatch(types.MergePatchType, fmt.Appendf(nil, `{"metadata":{"annotations":{%q:%q}}}`, platformv1.AnnotationCertificateRenew, at.UTC().Format(time.RFC3339)))
}

// revokeCertRenewalPatch removes the grant and keeps its time, so the same
// Host waits a day before the next try.
func revokeCertRenewalPatch(granted string) client.Patch {
	return client.RawPatch(types.MergePatchType, fmt.Appendf(nil, `{"metadata":{"annotations":{%q:null,%q:%q}}}`, platformv1.AnnotationCertificateRenew, platformv1.AnnotationCertificateRenewLast, granted))
}
