package clusters

import (
	"context"
	"fmt"
	"slices"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/network"
	"github.com/cloudyfolks-io/bedrock/internal/network/fabric"
	"github.com/cloudyfolks-io/bedrock/internal/ssa"
)

func fabricObject(ctx context.Context, reader client.Reader, gvk schema.GroupVersionKind, name string) (*unstructured.Unstructured, bool, error) {
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(gvk)
	err := reader.Get(ctx, client.ObjectKey{Name: name}, obj)
	if notFound(err) {
		return nil, false, nil
	}
	return obj, err == nil, err
}

func ownedByCluster(obj *unstructured.Unstructured, cluster computev1.KubernetesCluster) bool {
	_, uid, ok := network.OwnerOf(obj)
	return ok && uid == cluster.UID
}

// ensureAPIAddress makes the Fabric Vip and the SwitchLBRules of a highly
// available control plane and returns the address that Fabric gave the Vip.
// Bedrock makes the Vip once and never changes it: the address is in the
// certificate of the API server and in every join token.
func (r *Reconciler) ensureAPIAddress(ctx context.Context, cluster computev1.KubernetesCluster, labels map[string]string, resolved Resolved) (string, *Gate, error) {
	in := APIAddressInput{Cluster: cluster, Labels: labels, VPC: resolved.VPC, Address: cluster.Status.ControlPlane.Address, PodAddresses: resolved.PodAddresses}
	plane := network.LBSubnetName(resolved.VPC)
	if _, found, err := fabricObject(ctx, r.Client, fabric.SubnetGVK, plane); err != nil || !found {
		return "", gateOf(ReasonAPIAddressPending, "waiting for the load balancer Subnet %s of the Network", plane), err
	}
	desired := RenderAPIVip(in)
	vip, found, err := fabricObject(ctx, r.Client, fabric.VipGVK, desired.GetName())
	if err != nil {
		return "", nil, err
	}
	if found && !ownedByCluster(vip, cluster) {
		return "", gateOf(ReasonNameConflict, "the Fabric Vip %s belongs to another owner", desired.GetName()), nil
	}
	if !found {
		if err := ssa.Apply(ctx, r.Client, desired, computev1.KubernetesClusterFieldManager); err != nil {
			return "", nil, fmt.Errorf("apply the API Vip: %w", err)
		}
		if vip, _, err = fabricObject(ctx, r.Client, fabric.VipGVK, desired.GetName()); err != nil {
			return "", nil, err
		}
	}
	address := fabric.VipAddress(vip)
	if address == "" {
		return "", gateOf(ReasonAPIAddressPending, "waiting for Fabric to give the Vip %s an address", desired.GetName()), nil
	}
	if in.Address != "" && address != in.Address {
		return "", gateOf(ReasonAPIAddressPending, "the Vip %s has the address %s, but the cluster uses %s: delete the Vip so that Bedrock asks Fabric for %s again", desired.GetName(), address, in.Address, in.Address), nil
	}
	in.Address = address
	if in.PodAddresses, err = r.servingAddresses(ctx, cluster, in.PodAddresses); err != nil {
		return "", nil, err
	}
	if err := r.applyAPIRules(ctx, cluster, in); err != nil {
		return "", nil, err
	}
	return address, nil, nil
}

// servingAddresses are the pod addresses of the ready control plane pods,
// the endpoints of the API rules. Fabric checks an endpoint from the host of
// the pod, so the check of a pod on a host that is down never fails and the
// address stays in the rotation. The node controller marks the pods of that
// host not ready, and Bedrock then takes their addresses out itself. Before
// any pod is ready, all addresses stay.
func (r *Reconciler) servingAddresses(ctx context.Context, cluster computev1.KubernetesCluster, addresses []string) ([]string, error) {
	k0s := &unstructured.Unstructured{}
	k0s.SetGroupVersionKind(clusterGVK)
	err := r.Client.Get(ctx, client.ObjectKeyFromObject(&cluster), k0s)
	if apierrors.IsNotFound(err) || notFound(err) || (err == nil && !metav1.IsControlledBy(k0s, &cluster)) {
		return addresses, nil
	}
	if err != nil {
		return nil, err
	}
	var sts appsv1.StatefulSet
	err = r.Client.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: StatefulSetName(cluster.Name)}, &sts)
	if apierrors.IsNotFound(err) || (err == nil && !metav1.IsControlledBy(&sts, k0s)) {
		return addresses, nil
	}
	if err != nil {
		return nil, err
	}
	ready := map[string]bool{}
	for _, name := range ControlPlanePodNames(cluster.Name, Replicas(cluster.Spec)) {
		var pod corev1.Pod
		err := r.Client.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: name}, &pod)
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if !metav1.IsControlledBy(&pod, &sts) || !podReady(pod) {
			continue
		}
		for key, value := range pod.Annotations {
			if network.IsAddressAnnotation(key) {
				ready[value] = true
			}
		}
	}
	serving := slices.DeleteFunc(slices.Clone(addresses), func(address string) bool { return !ready[address] })
	if len(serving) == 0 {
		return addresses, nil
	}
	return serving, nil
}

func (r *Reconciler) applyAPIRules(ctx context.Context, cluster computev1.KubernetesCluster, in APIAddressInput) error {
	for _, rule := range RenderAPIRules(in) {
		existing, found, err := fabricObject(ctx, r.Client, fabric.SwitchLBRuleGVK, rule.GetName())
		if err != nil {
			return err
		}
		if found && !ownedByCluster(existing, cluster) {
			return nameConflict{Kind: fabric.SwitchLBRuleGVK.Kind, Name: rule.GetName()}
		}
		if err := ssa.Apply(ctx, r.Client, rule, computev1.KubernetesClusterFieldManager); err != nil {
			return fmt.Errorf("apply the API rule %s: %w", rule.GetName(), err)
		}
	}
	return nil
}

// deleteAPIAddress removes the Fabric objects of the API address. Fabric
// objects have no owner references to a namespaced object, so Bedrock deletes
// them itself; the network sweeper removes what a crash leaves.
func (r *Reconciler) deleteAPIAddress(ctx context.Context, cluster computev1.KubernetesCluster) (bool, error) {
	gone := true
	for name, kind := range APIObjectNames(cluster) {
		gvk := fabric.VipGVK
		if kind == fabric.SwitchLBRuleGVK.Kind {
			gvk = fabric.SwitchLBRuleGVK
		}
		obj, found, err := fabricObject(ctx, r.Client, gvk, name)
		if err != nil {
			return false, err
		}
		if !found || !ownedByCluster(obj, cluster) {
			continue
		}
		gone = false
		if obj.GetDeletionTimestamp().IsZero() {
			if err := r.Client.Delete(ctx, obj); err != nil && !apierrors.IsNotFound(err) {
				return false, err
			}
		}
	}
	return gone, nil
}

func (r *Reconciler) recordPodAddresses(ctx context.Context, cluster computev1.KubernetesCluster, pool []string) ([]string, error) {
	recorded := slices.Clone(pool)
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var current computev1.KubernetesCluster
		if err := r.reader().Get(ctx, client.ObjectKeyFromObject(&cluster), &current); err != nil {
			return err
		}
		if existing := current.Status.ControlPlane.PodAddresses; len(existing) > 0 {
			recorded = slices.Clone(existing)
			return nil
		}
		recorded = slices.Clone(pool)
		current.Status.ControlPlane.PodAddresses = recorded
		return r.Client.Status().Update(ctx, &current, client.FieldOwner(computev1.KubernetesClusterFieldManager))
	})
	return recorded, err
}

// pinReplicas writes spec.controlPlane.replicas once, before Bedrock makes
// anything, so a later change of the Setting never changes the storage of a
// cluster. A control plane from an older release keeps one replica.
func (r *Reconciler) pinReplicas(ctx context.Context, cluster *computev1.KubernetesCluster) (*Gate, error) {
	if cluster.Spec.ControlPlane.Replicas != nil {
		return nil, nil
	}
	replicas, err := r.initialReplicas(ctx, *cluster)
	if err != nil {
		return nil, err
	}
	if replicas == computev1.ControlPlaneReplicasHighlyAvailable && cluster.Spec.ControlPlane.Address != "" {
		return gateOf(ReasonInvalidSpec, "spec.controlPlane.address: the Setting %s is 3, and a control plane with 3 replicas gets its address from the load balancer plane: set spec.controlPlane.replicas to 1 or leave address empty", ReplicasSetting), nil
	}
	err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var current computev1.KubernetesCluster
		if err := r.reader().Get(ctx, client.ObjectKeyFromObject(cluster), &current); err != nil {
			return err
		}
		if current.Spec.ControlPlane.Replicas != nil {
			*cluster = current
			return nil
		}
		base := current.DeepCopy()
		current.Spec.ControlPlane.Replicas = &replicas
		if err := r.Client.Patch(ctx, &current, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}), client.FieldOwner(computev1.KubernetesClusterFieldManager)); err != nil {
			return err
		}
		*cluster = current
		return nil
	})
	return nil, err
}

func (r *Reconciler) initialReplicas(ctx context.Context, cluster computev1.KubernetesCluster) (int32, error) {
	existing := &unstructured.Unstructured{}
	existing.SetGroupVersionKind(clusterGVK)
	err := r.Client.Get(ctx, client.ObjectKeyFromObject(&cluster), existing)
	if err != nil && !notFound(err) {
		return 0, err
	}
	if err == nil {
		if replicas, found, _ := unstructured.NestedInt64(existing.Object, "spec", "replicas"); found && replicas == int64(computev1.ControlPlaneReplicasHighlyAvailable) {
			return computev1.ControlPlaneReplicasHighlyAvailable, nil
		}
		return computev1.ControlPlaneReplicasSingle, nil
	}
	if cluster.Status.ControlPlane.Address != "" && len(cluster.Status.ControlPlane.PodAddresses) == 0 {
		return computev1.ControlPlaneReplicasSingle, nil
	}
	var setting platformv1.Setting
	err = r.Client.Get(ctx, client.ObjectKey{Name: ReplicasSetting}, &setting)
	if err != nil && !notFound(err) {
		return 0, err
	}
	if setting.Spec.Value == "3" {
		return computev1.ControlPlaneReplicasHighlyAvailable, nil
	}
	return computev1.ControlPlaneReplicasSingle, nil
}
