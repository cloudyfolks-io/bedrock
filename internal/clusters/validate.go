package clusters

import (
	"fmt"
	"net/netip"
	"slices"
	"strings"

	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/k0sversion"
)

type Issue struct{ Field, Message string }

func ValidateCluster(cluster computev1.KubernetesCluster) []Issue {
	var issues []Issue
	if !k0sversion.Valid(cluster.Spec.Version) {
		issues = append(issues, Issue{Field: "spec.version", Message: "the version must look like v1.36.3+k0s.1"})
	}
	issues = append(issues, cidrIssue("spec.network.podCIDR", cluster.Spec.Network.PodCIDR)...)
	issues = append(issues, cidrIssue("spec.network.serviceCIDR", cluster.Spec.Network.ServiceCIDR)...)
	if spread := cluster.Spec.WorkerSpread; spread != "" && spread != computev1.WorkerSpreadPreferred && spread != computev1.WorkerSpreadRequired {
		issues = append(issues, Issue{Field: "spec.workerSpread", Message: "the value must be Preferred or Required"})
	}
	if replicas := cluster.Spec.ControlPlane.Replicas; replicas != nil && *replicas != computev1.ControlPlaneReplicasSingle && *replicas != computev1.ControlPlaneReplicasHighlyAvailable {
		issues = append(issues, Issue{Field: "spec.controlPlane.replicas", Message: "the value must be 1 or 3"})
	}
	if HighlyAvailable(cluster.Spec) && cluster.Spec.ControlPlane.Address != "" {
		issues = append(issues, Issue{Field: "spec.controlPlane.address", Message: "a control plane with 3 replicas gets its address from the load balancer plane: leave address empty"})
	}
	issues = append(issues, workerNameIssues(cluster.Spec.Workers)...)
	slices.SortFunc(issues, func(a, b Issue) int { return strings.Compare(a.Field, b.Field) })
	return issues
}

// reservedWorkerNames are the worker names whose token Secret, named
// <cluster>-<worker> by k0smotron after the JoinTokenRequest, would be a
// Secret of the k0smotron control plane (cluster API names, the etcd
// certificates and the kubeconfig).
var reservedWorkerNames = []string{"ca", "sa", "proxy", "etcd", "kubeconfig", "apiserver-etcd-client", "etcd-peer", "etcd-server"}

// workerNameIssues refuses the worker names whose Secrets would share a
// name with another Secret of the cluster: the token Secret of a worker
// <name>-join is the join Secret of the worker <name>.
func workerNameIssues(workers []computev1.KubernetesWorker) []Issue {
	names := make(map[string]bool, len(workers))
	for _, worker := range workers {
		names[worker.Name] = true
	}
	var issues []Issue
	for index, worker := range workers {
		field := fmt.Sprintf("spec.workers[%d].name", index)
		if slices.Contains(reservedWorkerNames, worker.Name) {
			issues = append(issues, Issue{Field: field, Message: fmt.Sprintf("the name %q is reserved: the token Secret of the worker would be a Secret of the control plane", worker.Name)})
		}
		if base, found := strings.CutSuffix(worker.Name, joinSecretSuffix); found && names[base] {
			issues = append(issues, Issue{Field: field, Message: fmt.Sprintf("the token Secret of the worker %q would be the join Secret of the worker %q: rename one of them", worker.Name, base)})
		}
	}
	return issues
}

func cidrIssue(field, value string) []Issue {
	prefix, err := netip.ParsePrefix(value)
	if err != nil || !prefix.Addr().Is4() {
		return []Issue{{Field: field, Message: "the value must be an IPv4 CIDR"}}
	}
	return nil
}

func IssueMessage(issues []Issue) string {
	parts := make([]string, 0, len(issues))
	for _, issue := range issues {
		parts = append(parts, issue.Field+": "+issue.Message)
	}
	return strings.Join(parts, "; ")
}

func overlapMessage(name string, first, second netip.Prefix) string {
	return fmt.Sprintf("the %s %s overlaps %s", name, first, second)
}
