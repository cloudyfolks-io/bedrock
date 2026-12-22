package operator

import (
	"context"
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
)

const (
	reasonLegsGuarded  = "Guarded"
	reasonHostsOpen    = "HostsNotGuarded"
	reasonNoTenantLegs = "NoTenantLegs"
	reasonLegMissing   = "LegInterfaceMissing"
)

func hostGuardGaps(host platformv1.Host) (string, bool) {
	legs := meta.FindStatusCondition(host.Status.Conditions, platformv1.ConditionTenantLegsPresent)
	switch {
	case !host.Spec.Management.Enabled:
		return "management disabled", true
	case legs != nil && legs.Status == metav1.ConditionFalse && legs.Reason == reasonLegMissing:
		return "interface " + legs.Message, true
	case !meta.IsStatusConditionTrue(host.Status.Conditions, platformv1.ConditionManagementApplied):
		return "guard not applied", true
	case legs == nil:
		return "tenant legs not reported", true
	case legs.Status != metav1.ConditionTrue:
		return "tenant legs " + legs.Reason, true
	}
	return "", false
}

func (r *ClusterReconciler) hostsWithoutGuard(ctx context.Context) (string, []string, error) {
	var hosts platformv1.HostList
	if err := r.APIReader.List(ctx, &hosts); err != nil {
		return "", nil, err
	}
	reason := reasonHostsOpen
	var open []string
	for _, host := range hosts.Items {
		if gap, found := hostGuardGaps(host); found {
			if strings.HasPrefix(gap, "interface ") {
				reason = reasonLegMissing
			}
			open = append(open, fmt.Sprintf("host %s: %s", host.Name, gap))
		}
	}
	slices.Sort(open)
	return reason, open, nil
}

func (r *ClusterReconciler) reconcileTenantLegs(ctx context.Context) error {
	var cluster platformv1.Cluster
	if err := r.APIReader.Get(ctx, client.ObjectKey{Name: platformv1.ClusterName}, &cluster); err != nil {
		return client.IgnoreNotFound(err)
	}
	previous := meta.FindStatusCondition(cluster.Status.Conditions, platformv1.ConditionTenantLegsGuarded)
	switch {
	case len(cluster.Spec.TenantLegs) > 0:
		reason, open, err := r.hostsWithoutGuard(ctx)
		if err != nil {
			return err
		}
		return r.writeStatus(ctx, func(s *platformv1.ClusterStatus) {
			if len(open) > 0 {
				setCondition(s, platformv1.ConditionTenantLegsGuarded, metav1.ConditionFalse, reason, "hosts without the guard: "+strings.Join(open, "; "), cluster.Generation)
				return
			}
			setCondition(s, platformv1.ConditionTenantLegsGuarded, metav1.ConditionTrue, reasonLegsGuarded, "", cluster.Generation)
		})
	// Without legs the condition says so, whatever it was: a False of
	// HostsNotGuarded or LegInterfaceMissing names hosts and interfaces of
	// a list that is gone (round 3, T12). A cluster that never had legs has
	// no condition.
	case previous != nil && previous.Reason != reasonNoTenantLegs:
		message := "spec.tenantLegs is empty: the hosts no longer guard the tenant-facing legs"
		if err := r.writeStatus(ctx, func(s *platformv1.ClusterStatus) {
			setCondition(s, platformv1.ConditionTenantLegsGuarded, metav1.ConditionFalse, reasonNoTenantLegs, message, cluster.Generation)
		}); err != nil {
			return err
		}
		if r.Recorder != nil {
			r.Recorder.Event(&cluster, corev1.EventTypeWarning, reasonNoTenantLegs, message)
		}
	}
	return nil
}
