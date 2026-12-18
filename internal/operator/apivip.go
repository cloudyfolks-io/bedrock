package operator

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/cloudyfolks-io/bedrock/api/v1alpha1"
)

// kube-vip announces the API VIP from the controller that holds this Lease,
// and renews it through the API server of its own node. When an upgrade step
// restarts k0s on the holder, that kube-vip misses its renew deadline and
// drops the VIP, and the other controllers take it only once the lease has
// expired: the API VIP was away 8.4 s in an upgrade on the simulated fabric.
//
// So before such a step the upgrade names another controller with a ready
// kube-vip as the holder of the lease. client-go leader election lets the
// named candidate renew a lease that names it, so that kube-vip takes the VIP
// at its next retry (1 s) and sends gratuitous ARP. The old holder sees that
// it lost the lease and drops the VIP at its renew deadline. In between both
// announce the VIP and both API servers answer, so nothing is lost. The step
// waits one lease duration after the move, until the old holder has let go.
const (
	apiVIPLeaseNamespace = "kube-system"
	apiVIPLeaseName      = "plndr-cp-lock"
	kubeVIPAppLabel      = "kube-vip"
	defaultAPIVIPLease   = 10 * time.Second
)

func apiVIPMovedAnnotation(flow nodeFlow) string {
	return flow.Annotation + "-api-vip-moved"
}

// handOffAPIVIP moves the API VIP off name before a step that restarts k0s
// there. It returns what the upgrade waits for, or "" when the step can go:
// the node does not hold the lease (any more, for one lease duration), or no
// other controller can take it.
func handOffAPIVIP(ctx context.Context, c client.Client, in flowInput, name string, now time.Time) (string, error) {
	var lease coordinationv1.Lease
	err := c.Get(ctx, client.ObjectKey{Namespace: apiVIPLeaseNamespace, Name: apiVIPLeaseName}, &lease)
	if apierrors.IsNotFound(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	duration := defaultAPIVIPLease
	if lease.Spec.LeaseDurationSeconds != nil && *lease.Spec.LeaseDurationSeconds > 0 {
		duration = time.Duration(*lease.Spec.LeaseDurationSeconds) * time.Second
	}
	holder := ""
	if lease.Spec.HolderIdentity != nil {
		holder = *lease.Spec.HolderIdentity
	}
	if holder != name {
		moved := apiVIPMovedAt(in, name)
		if !moved.IsZero() && now.Before(moved.Add(duration)) {
			return fmt.Sprintf("waiting for %s to release the API VIP to %s", name, holder), nil
		}
		return "", nil
	}
	target, err := apiVIPTarget(ctx, c, in, name)
	if err != nil || target == "" {
		return "", err
	}
	patched := lease.DeepCopy()
	acquired := metav1.NewMicroTime(now)
	transitions := int32(1)
	if lease.Spec.LeaseTransitions != nil {
		transitions = *lease.Spec.LeaseTransitions + 1
	}
	patched.Spec.HolderIdentity = &target
	patched.Spec.AcquireTime = &acquired
	patched.Spec.RenewTime = &acquired
	patched.Spec.LeaseTransitions = &transitions
	if err := c.Patch(ctx, patched, client.MergeFrom(&lease)); err != nil {
		if apierrors.IsForbidden(err) {
			// An operator without the right to move the lease leaves the VIP
			// where it is: the restart then costs the short blip again.
			ctrl.Log.WithName("upgrade").Info("cannot move the API VIP before the k0s restart", "node", name, "error", err.Error())
			return "", nil
		}
		return "", err
	}
	if err := setNodeUpgradeAnnotation(ctx, c, v1alpha1.NodeUpgradeName(in.Upgrade.To, name), apiVIPMovedAnnotation(in.Flow), now.UTC().Format(time.RFC3339Nano)); err != nil {
		return "", err
	}
	return fmt.Sprintf("moving the API VIP from %s to %s", name, target), nil
}

func apiVIPMovedAt(in flowInput, name string) time.Time {
	index := slices.IndexFunc(in.Upgrades, func(upgrade v1alpha1.NodeUpgrade) bool { return upgrade.Spec.Node == name })
	if index < 0 {
		return time.Time{}
	}
	moved, err := time.Parse(time.RFC3339Nano, in.Upgrades[index].Annotations[apiVIPMovedAnnotation(in.Flow)])
	if err != nil {
		return time.Time{}
	}
	return moved
}

// apiVIPTarget picks the controller that takes the API VIP: one whose Node
// is Ready and whose kube-vip pod is Ready, first one that this flow has
// already updated (so the VIP does not move again for it), then by name.
func apiVIPTarget(ctx context.Context, c client.Client, in flowInput, name string) (string, error) {
	var pods corev1.PodList
	if err := c.List(ctx, &pods, client.InNamespace(apiVIPLeaseNamespace), client.MatchingLabels{"app": kubeVIPAppLabel}); err != nil {
		return "", err
	}
	controllers := hostNames(hostsWithRole(in.Hosts, v1alpha1.RoleControlPlane))
	var candidates []string
	for _, pod := range pods.Items {
		node := pod.Spec.NodeName
		if node == name || !slices.Contains(controllers, node) || pod.DeletionTimestamp != nil || pod.Status.Phase != corev1.PodRunning || !podReady(pod) {
			continue
		}
		if found, ok := findNode(in.Nodes, node); !ok || !nodeReady(found) {
			continue
		}
		candidates = append(candidates, node)
	}
	if len(candidates) == 0 {
		return "", nil
	}
	slices.SortFunc(candidates, func(a, b string) int {
		aDone, bDone := in.Progress[a] == nodeDone, in.Progress[b] == nodeDone
		switch {
		case aDone && !bDone:
			return -1
		case bDone && !aDone:
			return 1
		}
		return cmpString(a, b)
	})
	return candidates[0], nil
}

func setNodeUpgradeAnnotation(ctx context.Context, c client.Client, name, key, value string) error {
	var upgrade v1alpha1.NodeUpgrade
	if err := c.Get(ctx, client.ObjectKey{Name: name}, &upgrade); err != nil {
		return err
	}
	annotations := map[string]string{}
	maps.Copy(annotations, upgrade.Annotations)
	annotations[key] = value
	patched := upgrade.DeepCopy()
	patched.Annotations = annotations
	return c.Patch(ctx, patched, client.MergeFrom(&upgrade))
}
