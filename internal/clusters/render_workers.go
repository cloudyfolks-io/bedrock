package clusters

import (
	"fmt"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
)

type WorkerInput struct {
	Cluster computev1.KubernetesCluster
	Worker  computev1.KubernetesWorker
	Labels  map[string]string
}

func RenderWorker(in WorkerInput) (*unstructured.Unstructured, error) {
	owner, err := runtime.DefaultUnstructuredConverter.ToUnstructured(ptr.To(OwnerRef(in.Cluster)))
	if err != nil {
		return nil, fmt.Errorf("convert the owner reference: %w", err)
	}
	worker := in.Worker
	network := map[string]any{
		"subnetRef":      SubnetName(in.Cluster.Spec),
		"securityGroups": stringList(worker.SecurityGroups),
	}
	if worker.Address != "" {
		network["address"] = worker.Address
	}
	spec := map[string]any{
		"compute":   map[string]any{"cores": int64(worker.Compute.Cores), "memoryMiB": int64(worker.Compute.MemoryMiB)},
		"rootDisk":  map[string]any{"sizeGi": int64(worker.RootDisk.SizeGi)},
		"image":     map[string]any{"name": worker.Image.Name, "scope": imageScope(worker.Image)},
		"networks":  []any{network},
		"cloudInit": map[string]any{"secretRef": JoinSecretName(in.Cluster.Name, worker.Name)},
		"running":   !in.Cluster.Spec.Suspended,
	}
	if len(worker.SSHKeys) > 0 {
		spec["sshKeys"] = stringList(worker.SSHKeys)
	}
	spec["scheduling"] = map[string]any{"affinity": workerAffinity(in.Cluster)}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": computev1.GroupVersion.String(),
		"kind":       "VirtualMachine",
		"metadata": map[string]any{
			"name":            WorkerName(in.Cluster.Name, worker.Name),
			"namespace":       in.Cluster.Namespace,
			"labels":          toAny(mergeLabels(in.Labels, WorkerLabels(in.Cluster.Name, worker.Name))),
			"ownerReferences": []any{owner},
		},
		"spec": spec,
	}}, nil
}

// HostTopologyKey spreads the workers over hosts.
const HostTopologyKey = "kubernetes.io/hostname"

// workerAffinity keeps the worker VMs of one cluster on different hosts:
// as a preference by default, as a rule with workerSpread Required. The
// selector is the cluster label of the VM pods, so adding or removing a
// worker does not change the other workers.
func workerAffinity(cluster computev1.KubernetesCluster) map[string]any {
	term := map[string]any{
		"labelSelector": map[string]any{"matchLabels": map[string]any{
			commonv1.LabelKind:               "VirtualMachine",
			computev1.LabelKubernetesCluster: cluster.Name,
		}},
		"topologyKey": HostTopologyKey,
	}
	if cluster.Spec.WorkerSpread == computev1.WorkerSpreadRequired {
		return map[string]any{"podAntiAffinity": map[string]any{"requiredDuringSchedulingIgnoredDuringExecution": []any{term}}}
	}
	return map[string]any{"podAntiAffinity": map[string]any{"preferredDuringSchedulingIgnoredDuringExecution": []any{
		map[string]any{"weight": int64(100), "podAffinityTerm": term},
	}}}
}

func imageScope(image commonv1.ImageRef) string {
	if image.Scope == "" {
		return "cluster"
	}
	return image.Scope
}

func stringList(in []string) []any {
	out := make([]any, len(in))
	for i, value := range in {
		out[i] = value
	}
	return out
}
