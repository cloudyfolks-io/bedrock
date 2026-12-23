package agent

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/hostpaths"
	"github.com/cloudyfolks-io/bedrock/internal/k0s"
)

const (
	agentUnit          = hostpaths.AgentUnit
	nodeLeaseNamespace = "kube-node-lease"
	// kube-vip announces the API VIP, and the Services on it, from the
	// controller that holds this Lease.
	apiVIPLease        = "plndr-cp-lock"
	defaultAPIVIPLease = 15 * time.Second
)

// RestartK0s restarts k0s on this host, waits until it is back, and only
// then restarts the agent: Host.status.agentVersion changes after k0s runs.
func RestartK0s(ctx context.Context, c client.Client, deps Deps, controller, withoutMaintenance bool, out io.Writer) error {
	installed, err := deps.Exec.Run(ctx, k0s.DefaultBinary, "version")
	if err != nil {
		return fmt.Errorf("installed k0s version: %w", err)
	}
	installed = strings.TrimSpace(installed)
	if withoutMaintenance {
		fmt.Fprintf(out, "restarting without maintenance: VMs on %s can stop\n", deps.Node)
	} else if err := requireDrained(ctx, c, deps.Node); err != nil {
		return err
	}
	unit := k0sWorkerUnit
	if controller {
		unit = k0sControllerUnit
	}
	if err := requireImported(ctx, deps, unit, out); err != nil {
		return err
	}
	if controller {
		if err := handOffController(ctx, c, deps, out); err != nil {
			return err
		}
	}
	fmt.Fprintf(out, "restarting %s with k0s %s\n", unit, installed)
	restartCtx, cancel := context.WithTimeout(ctx, deps.K0sTimeout)
	defer cancel()
	if _, err := deps.Exec.Run(restartCtx, "systemctl", "restart", unit); err != nil {
		return fmt.Errorf("restart %s, %s was not restarted: %w", unit, agentUnit, err)
	}
	restarted := deps.Now()
	observed, err := waitClear(ctx, deps.K0sTimeout, deps.K0sPoll, func(waitCtx context.Context) string {
		return restartProblem(waitCtx, c, deps, installed, controller, restarted)
	})
	if err != nil {
		return fmt.Errorf("k0s is not ready after %s, "+hostpaths.AgentUnitName+" was not restarted: %s; when k0s is ready, run systemctl restart %s", deps.K0sTimeout, observed, agentUnit)
	}
	if _, err := deps.Exec.Run(ctx, "systemctl", "restart", agentUnit); err != nil {
		return fmt.Errorf("restart %s: %w", agentUnit, err)
	}
	fmt.Fprintf(out, "k0s %s runs and %s is restarted\n", installed, agentUnit)
	if !withoutMaintenance {
		fmt.Fprintf(out, "next, on a controller: bedrock node maintenance off %s --wait\n", deps.Node)
	}
	return nil
}

// requireDrained also looks for VM pods: the status of the Host is only as
// fresh as the operator that wrote it.
func requireDrained(ctx context.Context, c client.Client, node string) error {
	const override = "; --without-maintenance restarts anyway, and VMs on this host can stop"
	var own platformv1.Host
	if err := c.Get(ctx, client.ObjectKey{Name: node}, &own); err != nil {
		return fmt.Errorf("cannot read the Host %s: %w"+override, node, err)
	}
	if !platformv1.InMaintenance(own) {
		return fmt.Errorf("the host %s is not in maintenance and drained; run bedrock node maintenance on %s --wait on a controller"+override, node, node)
	}
	var pods corev1.PodList
	if err := c.List(ctx, &pods, client.MatchingFields{"spec.nodeName": node}, client.MatchingLabels{"kubevirt.io": "virt-launcher"}); err != nil {
		return fmt.Errorf("cannot list the VM pods of %s: %w"+override, node, err)
	}
	var running []string
	for _, pod := range pods.Items {
		if pod.Status.Phase != corev1.PodSucceeded && pod.Status.Phase != corev1.PodFailed {
			running = append(running, pod.Namespace+"/"+pod.Name)
		}
	}
	if len(running) > 0 {
		return fmt.Errorf("VMs still run on %s: %s"+override, node, strings.Join(running, ", "))
	}
	return nil
}

// requireImported wants every archived image in containerd, and no link left:
// k0s imports each linked tarball before it starts the kubelet, and without
// the images of its release an offline host cannot start pods. When k0s is
// down nothing can be read, and a restart may be the repair.
func requireImported(ctx context.Context, deps Deps, unit string, out io.Writer) error {
	tarballs, err := archivedTarballs(deps.Root)
	if err != nil || len(tarballs) == 0 {
		return err
	}
	images, err := ctrStore{exec: deps.Exec, timeout: ctrCallTimeout}.List(ctx)
	if err != nil {
		fmt.Fprintf(out, "cannot check the images of this host: %v\n", err)
		return nil
	}
	pending := readLinkRecord(deps.Root)
	for _, tarball := range notImported(tarballs, images) {
		pending = appendMissing(pending, tarball.linkName())
	}
	if len(pending) > 0 {
		return fmt.Errorf("bedrock-agent still imports %d image files, such as %s; try again when it is done. If it does not end, see the condition %s of the Host; systemctl restart %s restarts without this check", len(pending), pending[0], platformv1.ConditionImagesImported, unit)
	}
	return nil
}

// handOffController refuses a restart that the other controllers cannot
// cover, and then moves the API VIP and the etcd leadership to them.
func handOffController(ctx context.Context, c client.Client, deps Deps, out io.Writer) error {
	var hosts platformv1.HostList
	if err := c.List(ctx, &hosts); err != nil {
		return fmt.Errorf("cannot list the hosts: %w", err)
	}
	var others []string
	for _, h := range hosts.Items {
		if h.Name != deps.Node && platformv1.HostHasRole(h, platformv1.RoleControlPlane) {
			others = append(others, h.Name)
		}
	}
	slices.Sort(others)
	httpClient, err := etcdHTTPClient(deps.Root)
	if err != nil {
		return fmt.Errorf("etcd: %w", err)
	}
	endpoint := cmp.Or(deps.EtcdEndpoint, etcdDefaultEndpoint)
	members, self, err := otherEtcdMembers(ctx, httpClient, endpoint)
	if err != nil {
		return fmt.Errorf("cannot read the etcd members: %w", err)
	}
	if len(others) == 0 && len(members) == 0 {
		return nil
	}
	for _, name := range others {
		var node corev1.Node
		if err := c.Get(ctx, client.ObjectKey{Name: name}, &node); err != nil || !nodeIsReady(node) {
			return fmt.Errorf("the controller %s is not Ready", name)
		}
	}
	for _, member := range members {
		if len(member.ClientURLs) == 0 {
			return fmt.Errorf("the etcd member %s is not healthy: it has no client URL", member.name(self))
		}
		if err := etcdMemberHealth(ctx, httpClient, member.ClientURLs[0]); err != nil {
			return fmt.Errorf("the etcd member %s is not healthy: %w", member.name(self), err)
		}
	}
	if err := moveAPIVIP(ctx, c, deps, others, out); err != nil {
		return err
	}
	handOffEtcdLeader(ctx, deps)
	return nil
}

type etcdPeer struct {
	ID         string   `json:"ID"`
	Name       string   `json:"name"`
	ClientURLs []string `json:"clientURLs"`
}

func (p etcdPeer) name(fallback string) string {
	return cmp.Or(p.Name, p.ID, fallback)
}

// otherEtcdMembers returns the members besides the local one, and the ID of
// the local one.
func otherEtcdMembers(ctx context.Context, c *http.Client, endpoint string) ([]etcdPeer, string, error) {
	raw, err := etcdCall(ctx, c, http.MethodPost, endpoint+etcdStatusPath)
	if err != nil {
		return nil, "", err
	}
	var status struct {
		Header struct {
			MemberID string `json:"member_id"`
		} `json:"header"`
	}
	if err := json.Unmarshal(raw, &status); err != nil {
		return nil, "", err
	}
	if status.Header.MemberID == "" {
		return nil, "", errors.New("the local member reports no ID")
	}
	raw, err = etcdCall(ctx, c, http.MethodPost, endpoint+etcdMemberListPath)
	if err != nil {
		return nil, "", err
	}
	var list struct {
		Members []etcdPeer `json:"members"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, "", err
	}
	others := slices.DeleteFunc(list.Members, func(p etcdPeer) bool { return p.ID == status.Header.MemberID })
	return others, status.Header.MemberID, nil
}

// moveAPIVIP names another controller as the holder of the kube-vip Lease.
// client-go leader election lets the named kube-vip renew it, so it takes the
// VIP at its next retry; the old holder drops it within one lease duration.
// A restart without the move takes the VIP away until the lease expires.
func moveAPIVIP(ctx context.Context, c client.Client, deps Deps, others []string, out io.Writer) error {
	key := client.ObjectKey{Namespace: systemNamespace, Name: apiVIPLease}
	var lease coordinationv1.Lease
	if err := c.Get(ctx, key, &lease); err != nil {
		return client.IgnoreNotFound(err)
	}
	if holds(lease, deps.Node) {
		target, err := apiVIPTarget(ctx, c, others)
		if err != nil {
			return err
		}
		if target == "" {
			return fmt.Errorf("%s holds the API VIP and no other controller has a Ready kube-vip", deps.Node)
		}
		fmt.Fprintf(out, "moving the API VIP to %s\n", target)
		moved := lease.DeepCopy()
		now := metav1.NewMicroTime(deps.Now())
		var transitions int32
		if lease.Spec.LeaseTransitions != nil {
			transitions = *lease.Spec.LeaseTransitions
		}
		transitions++
		moved.Spec.HolderIdentity, moved.Spec.AcquireTime, moved.Spec.RenewTime, moved.Spec.LeaseTransitions = &target, &now, &now, &transitions
		if err := c.Patch(ctx, moved, client.MergeFrom(&lease)); err != nil {
			return fmt.Errorf("move the API VIP: %w", err)
		}
		lease = *moved
	}
	duration := defaultAPIVIPLease
	if seconds := lease.Spec.LeaseDurationSeconds; seconds != nil && *seconds > 0 {
		duration = time.Duration(*seconds) * time.Second
	}
	if acquired := lease.Spec.AcquireTime; acquired != nil {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(min(acquired.Add(duration).Sub(deps.Now()), duration)):
		}
	}
	if err := c.Get(ctx, key, &lease); err != nil {
		return client.IgnoreNotFound(err)
	}
	if holds(lease, deps.Node) {
		return fmt.Errorf("the API VIP came back to %s, check kube-vip on the other controllers", deps.Node)
	}
	// A holder that renews keeps the time at which it got the Lease.
	if holder, acquired := lease.Spec.HolderIdentity, lease.Spec.AcquireTime; holder != nil && acquired != nil && acquired.Equal(lease.Spec.RenewTime) {
		return fmt.Errorf("%s has not taken the API VIP, check kube-vip there", *holder)
	}
	return nil
}

func holds(lease coordinationv1.Lease, node string) bool {
	return lease.Spec.HolderIdentity != nil && strings.EqualFold(*lease.Spec.HolderIdentity, node)
}

func apiVIPTarget(ctx context.Context, c client.Client, others []string) (string, error) {
	var pods corev1.PodList
	if err := c.List(ctx, &pods, client.InNamespace(systemNamespace), client.MatchingLabels{"app": "kube-vip"}); err != nil {
		return "", err
	}
	for _, name := range others {
		if slices.ContainsFunc(pods.Items, func(pod corev1.Pod) bool {
			return pod.Spec.NodeName == name && pod.DeletionTimestamp == nil && pod.Status.Phase == corev1.PodRunning && podIsReady(pod)
		}) {
			return name, nil
		}
	}
	return "", nil
}

func podIsReady(pod corev1.Pod) bool {
	return slices.ContainsFunc(pod.Status.Conditions, func(c corev1.PodCondition) bool {
		return c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue
	})
}

func nodeIsReady(node corev1.Node) bool {
	return slices.ContainsFunc(node.Status.Conditions, func(c corev1.NodeCondition) bool {
		return c.Type == corev1.NodeReady && c.Status == corev1.ConditionTrue
	})
}

func restartProblem(ctx context.Context, c client.Client, deps Deps, installed string, controller bool, restarted time.Time) string {
	var missing []string
	switch running := probedK0sVersion(ctx, deps); running {
	case installed:
	case "":
		missing = append(missing, "k0s does not run")
	default:
		missing = append(missing, fmt.Sprintf("k0s runs %s, not %s", running, installed))
	}
	if controller {
		for _, path := range []string{"/readyz", "/readyz/etcd"} {
			if problem := bounded(ctx, deps.ProbeTimeout, func(probeCtx context.Context) string {
				return apiProblem(probeCtx, deps.Exec, deps.Root, path)
			}); problem != "" {
				missing = append(missing, problem)
			}
		}
	}
	if problem := bounded(ctx, deps.ProbeTimeout, func(probeCtx context.Context) string {
		return nodeProblem(probeCtx, c, deps.Node, restarted)
	}); problem != "" {
		missing = append(missing, problem)
	}
	return strings.Join(missing, "; ")
}

// nodeProblem also wants a heartbeat of the new kubelet: the Node stays
// Ready for a while after the old one stopped.
func nodeProblem(ctx context.Context, c client.Client, name string, restarted time.Time) string {
	var lease coordinationv1.Lease
	if err := c.Get(ctx, client.ObjectKey{Namespace: nodeLeaseNamespace, Name: name}, &lease); err != nil {
		return fmt.Sprintf("heartbeat of %s: %v", name, err)
	}
	if renewed := lease.Spec.RenewTime; renewed == nil || !renewed.After(restarted) {
		return fmt.Sprintf("the kubelet of %s has not reported since the restart", name)
	}
	var node corev1.Node
	if err := c.Get(ctx, client.ObjectKey{Name: name}, &node); err != nil {
		return fmt.Sprintf("node %s: %v", name, err)
	}
	if !nodeIsReady(node) {
		return fmt.Sprintf("the Node %s is not Ready", name)
	}
	return ""
}
