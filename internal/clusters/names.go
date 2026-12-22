package clusters

import (
	"strconv"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
)

const (
	Kind             = "KubernetesCluster"
	LabelCluster     = computev1.LabelKubernetesCluster
	LabelWorker      = "bedrock.cloudyfolks.io/cluster-worker"
	DefaultSubnet    = "default"
	k0smotronGroup   = "k0smotron.io"
	k0smotronVersion = "v1beta2"
	vmUserDataKey    = "userdata"
	joinSecretSuffix = "-join"
)

func SubnetName(spec computev1.KubernetesClusterSpec) string {
	if spec.Network.SubnetRef == "" {
		return DefaultSubnet
	}
	return spec.Network.SubnetRef
}

// Replicas is the count of control plane pods of the spec. An empty field
// counts as one replica: Bedrock writes the field before it makes anything.
func Replicas(spec computev1.KubernetesClusterSpec) int32 {
	if spec.ControlPlane.Replicas == nil {
		return computev1.ControlPlaneReplicasSingle
	}
	return *spec.ControlPlane.Replicas
}

func HighlyAvailable(spec computev1.KubernetesClusterSpec) bool {
	return Replicas(spec) == computev1.ControlPlaneReplicasHighlyAvailable
}

// Quorum is the count of ready members that a control plane of the given
// size needs: 1 of 1, 2 of 3.
func Quorum(replicas int32) int32 {
	return replicas/2 + 1
}

func StatefulSetName(cluster string) string {
	return "kmc-" + cluster
}

func ControlPlanePodName(cluster string) string {
	return ControlPlanePodNameAt(cluster, 0)
}

func ControlPlanePodNameAt(cluster string, ordinal int32) string {
	return StatefulSetName(cluster) + "-" + strconv.Itoa(int(ordinal))
}

func ControlPlanePodNames(cluster string, replicas int32) []string {
	names := make([]string, 0, replicas)
	for ordinal := range replicas {
		names = append(names, ControlPlanePodNameAt(cluster, ordinal))
	}
	return names
}

// ControlPlaneClaimName is the volume claim of the single control plane pod.
// A highly available control plane keeps its state in etcd and has no
// claim of its own.
func ControlPlaneClaimName(cluster string) string {
	return StatefulSetName(cluster) + "-" + ControlPlanePodName(cluster)
}

func EtcdStatefulSetName(cluster string) string {
	return StatefulSetName(cluster) + "-etcd"
}

func EtcdPodNames(cluster string, replicas int32) []string {
	names := make([]string, 0, replicas)
	for ordinal := range replicas {
		names = append(names, EtcdStatefulSetName(cluster)+"-"+strconv.Itoa(int(ordinal)))
	}
	return names
}

func EtcdClaimNames(cluster string, replicas int32) []string {
	names := EtcdPodNames(cluster, replicas)
	for index, pod := range names {
		names[index] = "etcd-data-" + pod
	}
	return names
}

// APIName names the Fabric Vip and SwitchLBRules of the API address and the
// disruption budget of the control plane pods.
func APIName(cluster string) string {
	return StatefulSetName(cluster)
}

func EtcdBudgetName(cluster string) string {
	return EtcdStatefulSetName(cluster)
}

func KubeconfigSecretName(cluster string) string {
	return cluster + "-kubeconfig"
}

func WorkerName(cluster, worker string) string {
	return cluster + "-" + worker
}

// JoinSecretName is the Secret with the cloud-init data that joins a worker
// to the cluster. The worker VM is named WorkerName, and the VirtualMachine
// controller owns a Secret compute.CloudInitSecretName(vm) of its own, so the
// suffix must never be the VM suffix "-cloudinit".
func JoinSecretName(cluster, worker string) string {
	return WorkerName(cluster, worker) + joinSecretSuffix
}

// LegacyJoinSecretName is the name of the join Secret before it got its own
// suffix. It is the name of the Secret of the worker VM, so Bedrock deletes a
// Secret with this name when the cluster, not the VM, controls it.
func LegacyJoinSecretName(cluster, worker string) string {
	return WorkerName(cluster, worker) + "-cloudinit"
}

func SelectorLabels(cluster string) map[string]string {
	return map[string]string{commonv1.LabelKind: Kind, commonv1.LabelName: cluster}
}

func WorkerLabels(cluster, worker string) map[string]string {
	return map[string]string{LabelCluster: cluster, LabelWorker: worker}
}

func OwnerRef(cluster computev1.KubernetesCluster) metav1.OwnerReference {
	controller, block := true, true
	return metav1.OwnerReference{
		APIVersion:         computev1.GroupVersion.String(),
		Kind:               Kind,
		Name:               cluster.Name,
		UID:                cluster.UID,
		Controller:         &controller,
		BlockOwnerDeletion: &block,
	}
}
