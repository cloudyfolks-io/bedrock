package clusters

import (
	"maps"
	"slices"

	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/intstr"

	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
	networkv1 "github.com/cloudyfolks-io/bedrock/api/network/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/network"
	"github.com/cloudyfolks-io/bedrock/internal/network/fabric"
)

const (
	ControlPlaneCPURequest    = "500m"
	ControlPlaneMemoryRequest = "1Gi"
	EtcdCPURequest            = "250m"
	EtcdMemoryRequest         = "512Mi"

	// ReplicasSetting gives the replicas of a cluster that does not set
	// spec.controlPlane.replicas.
	ReplicasSetting = "clusters.default-control-plane-replicas"
)

// APIPorts are the ports of the API address: the API server, Konnectivity
// and the controller join API.
var APIPorts = []int32{APIPort, KonnectivityPort, JoinAPIPort}

// Requests sums what the pods of a control plane request: the quota of the
// project counts it. Three replicas also run three etcd pods with a volume
// each; one replica has one volume of its own.
func Requests(replicas int32) corev1.ResourceList {
	cpu := resource.MustParse(ControlPlaneCPURequest)
	memory := resource.MustParse(ControlPlaneMemoryRequest)
	storage := resource.MustParse(DataSize)
	if replicas == computev1.ControlPlaneReplicasHighlyAvailable {
		cpu.Add(resource.MustParse(EtcdCPURequest))
		memory.Add(resource.MustParse(EtcdMemoryRequest))
		storage = resource.MustParse(EtcdDataSize)
	}
	total := corev1.ResourceList{}
	for name, each := range map[corev1.ResourceName]resource.Quantity{corev1.ResourceRequestsCPU: cpu, corev1.ResourceRequestsMemory: memory, corev1.ResourceRequestsStorage: storage} {
		sum := resource.Quantity{Format: each.Format}
		for range replicas {
			sum.Add(each)
		}
		total[name] = sum
	}
	return total
}

// RenderBudgets keeps two of the three control plane pods and two of the
// three etcd members up during a drain.
func RenderBudgets(cluster computev1.KubernetesCluster, labels map[string]string) []*policyv1.PodDisruptionBudget {
	if !HighlyAvailable(cluster.Spec) {
		return nil
	}
	minimum := intstr.FromInt32(Quorum(computev1.ControlPlaneReplicasHighlyAvailable))
	budget := func(name, component string) *policyv1.PodDisruptionBudget {
		return &policyv1.PodDisruptionBudget{
			TypeMeta: metav1.TypeMeta{APIVersion: policyv1.SchemeGroupVersion.String(), Kind: "PodDisruptionBudget"},
			ObjectMeta: metav1.ObjectMeta{
				Name: name, Namespace: cluster.Namespace, Labels: maps.Clone(labels),
				OwnerReferences: []metav1.OwnerReference{OwnerRef(cluster)},
			},
			Spec: policyv1.PodDisruptionBudgetSpec{
				MinAvailable: &minimum,
				Selector:     &metav1.LabelSelector{MatchLabels: PodLabels(cluster.Name, component)},
			},
		}
	}
	return []*policyv1.PodDisruptionBudget{budget(APIName(cluster.Name), k0smotronControlPlane), budget(EtcdBudgetName(cluster.Name), EtcdComponent)}
}

// APIAddressInput describes the virtual API address of a highly available
// control plane: a Fabric Vip in the load balancer plane of the Network and
// one SwitchLBRule for each port, with the pod addresses as endpoints.
type APIAddressInput struct {
	Cluster      computev1.KubernetesCluster
	Labels       map[string]string
	VPC          string
	Address      string
	PodAddresses []string
}

func apiInternal(in APIAddressInput) network.InternalInput {
	listeners := make([]network.Listener, 0, len(APIPorts))
	for _, port := range APIPorts {
		listeners = append(listeners, network.Listener{
			Port: port, Protocol: networkv1.LoadBalancerProtocolTCP, TargetPort: port,
			Endpoints: slices.Clone(in.PodAddresses), HealthCheck: true,
		})
	}
	labels := mergeLabels(in.Labels, map[string]string{network.LabelManaged: "true"})
	return network.InternalInput{
		Namespace: in.Cluster.Namespace, Name: APIName(in.Cluster.Name), Vip: in.Address,
		Labels: labels, Annotations: network.OwnerAnnotations(&in.Cluster), Listeners: listeners,
	}
}

// RenderAPIVip is the Fabric Vip of the API address. Fabric picks the
// address; a recorded address asks Fabric for the same address again when the
// Vip has to be made anew.
func RenderAPIVip(in APIAddressInput) *unstructured.Unstructured {
	vip := network.InternalVip(apiInternal(in), network.LBSubnetName(in.VPC))
	if in.Address != "" {
		_ = unstructured.SetNestedField(vip.Object, in.Address, "spec", "v4ip")
	}
	return vip
}

// RenderAPIRules are the SwitchLBRules of the API address. Fabric checks
// each endpoint, so a lost pod leaves the rotation.
func RenderAPIRules(in APIAddressInput) []*unstructured.Unstructured {
	return network.InternalRules(apiInternal(in))
}

// APIObjectNames are the names of the Fabric objects of the API address,
// with their kinds.
func APIObjectNames(cluster computev1.KubernetesCluster) map[string]string {
	names := map[string]string{network.InternalVipName(cluster.Namespace, APIName(cluster.Name)): fabric.VipGVK.Kind}
	for _, port := range APIPorts {
		names[network.ListenerRuleName(cluster.Namespace, APIName(cluster.Name), port, networkv1.LoadBalancerProtocolTCP)] = fabric.SwitchLBRuleGVK.Kind
	}
	return names
}
