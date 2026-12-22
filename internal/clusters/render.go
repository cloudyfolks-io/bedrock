package clusters

import (
	"fmt"
	"slices"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	sigyaml "sigs.k8s.io/yaml"

	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/network"
)

const (
	APIPort          = 6443
	KonnectivityPort = 8132
	JoinAPIPort      = 9443
	TokenExpiry      = "24h"
	DataStorageClass = "block"
	DataSize         = "10Gi"
	EtcdDataSize     = "5Gi"
	StatefulSetKind  = "StatefulSet"
	ControlPlane     = "control-plane"
	EtcdComponent    = "etcd"
	sqliteDataSource = "sqlite:///var/lib/k0s/db/state.db"

	// EtcdImage is the etcd of a highly available control plane. The
	// component clusters of release/components.yaml lists it, so the
	// offline bundle holds it, pinned by digest.
	EtcdImage = "quay.io/k0sproject/etcd:v3.7.1"

	// The labels that k0smotron puts on the pods of a cluster. The label
	// component is cluster on the control plane pods and etcd on the etcd
	// pods.
	k0smotronAppLabel       = "app"
	k0smotronAppValue       = "k0smotron"
	k0smotronClusterLabel   = "cluster"
	k0smotronComponentLabel = "component"
	k0smotronControlPlane   = "cluster"
	hostnameTopologyKey     = "kubernetes.io/hostname"
)

type ControlPlaneInput struct {
	Cluster      computev1.KubernetesCluster
	Labels       map[string]string
	Address      string
	PodAddresses []string
	NIC          network.NIC
	RuntimeClass string
}

func controlPlaneNIC(in ControlPlaneInput) network.NIC {
	nic := in.NIC
	nic.Namespace = in.Cluster.Namespace
	nic.Subnet = SubnetName(in.Cluster.Spec)
	nic.Address = in.Address
	nic.Addresses = nil
	if HighlyAvailable(in.Cluster.Spec) {
		nic.Address, nic.Addresses = "", slices.Clone(in.PodAddresses)
	}
	nic.SecurityGroups = in.Cluster.Spec.ControlPlane.SecurityGroups
	return nic
}

// etcdNIC attaches the etcd pods like the control plane pods, but Fabric
// picks the address on the Subnet. The control plane pods reach etcd on eth0.
func etcdNIC(in ControlPlaneInput) network.NIC {
	nic := controlPlaneNIC(in)
	nic.Address, nic.Addresses = "", nil
	return nic
}

func podPatch(nic network.NIC, runtimeClass string) (string, error) {
	attachment := network.PodAttachment(nic)
	template := map[string]any{"annotations": toAny(attachment.Annotations)}
	if len(attachment.Labels) > 0 {
		template["labels"] = toAny(attachment.Labels)
	}
	patch := map[string]any{"spec": map[string]any{"template": map[string]any{"metadata": template}}}
	if runtimeClass != "" {
		patch["spec"].(map[string]any)["template"].(map[string]any)["spec"] = map[string]any{"runtimeClassName": runtimeClass}
	}
	body, err := sigyaml.Marshal(patch)
	if err != nil {
		return "", fmt.Errorf("marshal the pod patch: %w", err)
	}
	return string(body), nil
}

func controlPlanePatch(in ControlPlaneInput) (string, error) {
	return podPatch(controlPlaneNIC(in), in.RuntimeClass)
}

func etcdPatch(in ControlPlaneInput) (string, error) {
	return podPatch(etcdNIC(in), in.RuntimeClass)
}

func statefulSetPatch(component, content string) map[string]any {
	return map[string]any{
		"target": map[string]any{"kind": StatefulSetKind, "component": component},
		"patch":  map[string]any{"type": "strategic", "content": content},
	}
}

// PodLabels are the labels that k0smotron puts on the control plane pods
// (component cluster) or the etcd pods (component etcd) of a cluster.
func PodLabels(cluster, component string) map[string]string {
	return map[string]string{k0smotronAppLabel: k0smotronAppValue, k0smotronClusterLabel: cluster, k0smotronComponentLabel: component}
}

func toAny(in map[string]string) map[string]any {
	out := make(map[string]any, len(in))
	for key, value := range in {
		out[key] = value
	}
	return out
}

func k0sConfig(in ControlPlaneInput) map[string]any {
	sans := []any{in.Address}
	for _, address := range in.PodAddresses {
		sans = append(sans, address)
	}
	api := map[string]any{"sans": sans}
	// One pod advertises its address on the Subnet. Three pods share the
	// API address: k0s publishes externalAddress as the endpoint of the
	// kubernetes Service, and each pod advertises its own eth0.
	if in.NIC.Class == network.NetworkClassManaged && !HighlyAvailable(in.Cluster.Spec) {
		api["address"] = in.Address
	}
	clusterNetwork := in.Cluster.Spec.Network
	return map[string]any{
		"apiVersion": "k0s.k0sproject.io/v1beta1",
		"kind":       "ClusterConfig",
		"spec": map[string]any{
			"api": api,
			"network": map[string]any{
				"provider":    "kuberouter",
				"podCIDR":     clusterNetwork.PodCIDR,
				"serviceCIDR": clusterNetwork.ServiceCIDR,
			},
		},
	}
}

func RenderControlPlane(in ControlPlaneInput) (*unstructured.Unstructured, error) {
	patch, err := controlPlanePatch(in)
	if err != nil {
		return nil, err
	}
	cluster := in.Cluster
	owner, err := runtime.DefaultUnstructuredConverter.ToUnstructured(ptr.To(OwnerRef(cluster)))
	if err != nil {
		return nil, fmt.Errorf("convert the owner reference: %w", err)
	}
	spec := map[string]any{
		"version":         cluster.Spec.Version,
		"replicas":        int64(1),
		"externalAddress": in.Address,
		"service": map[string]any{
			"type":             "ClusterIP",
			"apiPort":          int64(APIPort),
			"konnectivityPort": int64(KonnectivityPort),
		},
		"storage": map[string]any{
			"type": "kine",
			"kine": map[string]any{"dataSourceURL": sqliteDataSource},
		},
		"persistence": map[string]any{
			"type":           "pvc",
			"autoDeletePVCs": true,
			"persistentVolumeClaim": map[string]any{
				"spec": map[string]any{
					"accessModes":      []any{"ReadWriteOnce"},
					"storageClassName": DataStorageClass,
					"resources":        map[string]any{"requests": map[string]any{"storage": DataSize}},
				},
			},
		},
		"resources": map[string]any{
			"requests": map[string]any{"cpu": ControlPlaneCPURequest, "memory": ControlPlaneMemoryRequest},
			"limits":   map[string]any{"cpu": "2", "memory": "4Gi"},
		},
		"k0sConfig": k0sConfig(in),
		"patches":   []any{statefulSetPatch(ControlPlane, patch)},
	}
	if HighlyAvailable(cluster.Spec) {
		if err := highlyAvailable(spec, in); err != nil {
			return nil, err
		}
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": k0smotronGroup + "/" + k0smotronVersion,
		"kind":       "Cluster",
		"metadata": map[string]any{
			"name":            cluster.Name,
			"namespace":       cluster.Namespace,
			"labels":          toAny(in.Labels),
			"ownerReferences": []any{owner},
		},
		"spec": spec,
	}}, nil
}

// highlyAvailable turns the spec of one pod with kine into three control
// plane pods and a three-member etcd. The control plane keeps no state of its
// own, so its pods use an emptyDir and move to another host without a volume.
// One constraint spreads both StatefulSets over the hosts: matchLabelKeys
// counts the control plane pods and the etcd pods apart.
func highlyAvailable(spec map[string]any, in ControlPlaneInput) error {
	etcd, err := etcdPatch(in)
	if err != nil {
		return err
	}
	spec["replicas"] = int64(computev1.ControlPlaneReplicasHighlyAvailable)
	spec["storage"] = map[string]any{
		"type": "etcd",
		"etcd": map[string]any{
			"image":          EtcdImage,
			"autoDeletePVCs": true,
			"persistence":    map[string]any{"storageClass": DataStorageClass, "size": EtcdDataSize},
			"resources": map[string]any{
				"requests": map[string]any{"cpu": EtcdCPURequest, "memory": EtcdMemoryRequest},
				"limits":   map[string]any{"cpu": "1", "memory": "2Gi"},
			},
		},
	}
	spec["persistence"] = map[string]any{"type": "emptyDir"}
	spec["topologySpreadConstraints"] = []any{map[string]any{
		"maxSkew":           int64(1),
		"topologyKey":       hostnameTopologyKey,
		"whenUnsatisfiable": "DoNotSchedule",
		"labelSelector": map[string]any{"matchLabels": map[string]any{
			k0smotronAppLabel: k0smotronAppValue, k0smotronClusterLabel: in.Cluster.Name,
		}},
		"matchLabelKeys": []any{k0smotronComponentLabel},
	}}
	spec["patches"] = append(spec["patches"].([]any), statefulSetPatch(EtcdComponent, etcd))
	return nil
}

func RenderToken(cluster computev1.KubernetesCluster, worker string, labels map[string]string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": k0smotronGroup + "/" + k0smotronVersion,
		"kind":       "JoinTokenRequest",
		"metadata": map[string]any{
			"name":      WorkerName(cluster.Name, worker),
			"namespace": cluster.Namespace,
			"labels":    toAny(mergeLabels(labels, WorkerLabels(cluster.Name, worker))),
		},
		"spec": map[string]any{
			"clusterName": cluster.Name,
			"expiry":      TokenExpiry,
			"role":        "worker",
		},
	}}
}
