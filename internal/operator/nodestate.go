package operator

import (
	"context"
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
)

func hostsAndNodes(ctx context.Context, c client.Client) ([]platformv1.Host, []corev1.Node, error) {
	var hosts platformv1.HostList
	if err := c.List(ctx, &hosts); err != nil {
		return nil, nil, err
	}
	var nodes corev1.NodeList
	if err := c.List(ctx, &nodes); err != nil {
		return nil, nil, err
	}
	byName := func(a, b platformv1.Host) int { return strings.Compare(a.Name, b.Name) }
	return slices.SortedFunc(slices.Values(hosts.Items), byName), nodes.Items, nil
}

func hostsWithRole(hosts []platformv1.Host, role string) []platformv1.Host {
	var matching []platformv1.Host
	for _, host := range hosts {
		if slices.Contains(host.Spec.Roles, role) {
			matching = append(matching, host)
		}
	}
	return matching
}

func hostChecks(host platformv1.Host) platformv1.HostChecks {
	if host.Status.Checks == nil {
		return platformv1.HostChecks{}
	}
	return *host.Status.Checks
}

func findNode(nodes []corev1.Node, name string) (corev1.Node, bool) {
	for _, node := range nodes {
		if node.Name == name {
			return node, true
		}
	}
	return corev1.Node{}, false
}

func nodeReady(node corev1.Node) bool {
	for _, condition := range node.Status.Conditions {
		if condition.Type == corev1.NodeReady {
			return condition.Status == corev1.ConditionTrue
		}
	}
	return false
}

func schedulable(node corev1.Node) bool {
	return !node.Spec.Unschedulable && !slices.ContainsFunc(node.Spec.Taints, blocksScheduling)
}

func blocksScheduling(taint corev1.Taint) bool {
	return taint.Effect == corev1.TaintEffectNoSchedule || taint.Effect == corev1.TaintEffectNoExecute
}

func etcdProblem(hosts []platformv1.Host) string {
	controllers := hostsWithRole(hosts, platformv1.RoleControlPlane)
	for _, host := range controllers {
		checks := hostChecks(host)
		switch {
		case checks.EtcdMembers != int32(len(controllers)):
			return fmt.Sprintf("etcd: %s reports %d of %d members", host.Name, checks.EtcdMembers, len(controllers))
		case !checks.EtcdHealthy:
			return fmt.Sprintf("etcd: %s is not healthy", host.Name)
		}
	}
	return ""
}

func etcdGate(hosts []platformv1.Host, nodes []corev1.Node) string {
	for _, host := range hostsWithRole(hosts, platformv1.RoleControlPlane) {
		if node, ok := findNode(nodes, host.Name); ok && !nodeReady(node) {
			return fmt.Sprintf("etcd: the Node of controller %s is not Ready", host.Name)
		}
	}
	return etcdProblem(hosts)
}
