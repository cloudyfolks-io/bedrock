package release

import (
	"net/netip"
	"slices"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
)

// HostSources returns the sources that host-originated traffic to a pod has
// on Fabric, one CIDR per node InternalIP (/32, or /128 for IPv6), sorted.
//
// The Fabric daemon routes the pod network over ovn0 with the InternalIP of
// the node as the source (routeDiff in pkg/daemon/controller_linux.go), and
// the ovn-cluster router neither SNATs it nor changes it: a pod on another
// node sees the InternalIP of the calling node. Only the pods on the calling
// node admit it without a policy, through the port group ACL of the node
// (CreateNodeACL in pkg/ovs/ovn-nb-acl.go). Traffic from a host to a Service
// address is masqueraded on its way out of ovn0 and has the join address of
// the node instead, so a policy that admits the hosts needs both the join
// network and these addresses. A node without an InternalIP uses its join address, which the
// join network covers.
func HostSources(nodes []corev1.Node) []string {
	var cidrs []string
	for _, node := range nodes {
		for _, address := range node.Status.Addresses {
			if address.Type != corev1.NodeInternalIP {
				continue
			}
			addr, err := netip.ParseAddr(address.Address)
			if err != nil {
				continue
			}
			addr = addr.Unmap()
			cidrs = append(cidrs, netip.PrefixFrom(addr, addr.BitLen()).String())
		}
	}
	slices.Sort(cidrs)
	return slices.Compact(cidrs)
}

// NodeAddressesChanged passes the creation and deletion of a Node and an
// update that changes its host sources, and drops the status updates of the
// kubelet that keep them.
func NodeAddressesChanged() predicate.Funcs {
	return predicate.Funcs{
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldNode, okOld := e.ObjectOld.(*corev1.Node)
			newNode, okNew := e.ObjectNew.(*corev1.Node)
			if !okOld || !okNew {
				return false
			}
			return !slices.Equal(HostSources([]corev1.Node{*oldNode}), HostSources([]corev1.Node{*newNode}))
		},
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
}
