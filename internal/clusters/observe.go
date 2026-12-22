package clusters

import (
	"context"
	"errors"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
)

func (r *Reconciler) observe(ctx context.Context, cluster computev1.KubernetesCluster) (Observed, error) {
	controlPlane, err := r.observeControlPlane(ctx, cluster)
	if err != nil {
		return Observed{}, err
	}
	observed := Observed{ControlPlane: controlPlane, VMNames: map[string]string{}}
	if controlPlane.Ready {
		observed.KubeconfigSecret = KubeconfigSecretName(cluster.Name)
	}
	for _, worker := range cluster.Spec.Workers {
		view := WorkerView{Name: worker.Name}
		vm, found, err := r.ownedVM(ctx, cluster, worker.Name)
		var conflict nameConflict
		if err != nil && !errors.As(err, &conflict) {
			return Observed{}, err
		}
		if err != nil {
			view.Reason, view.Message = ReasonNameConflict, conflict.Error()
		}
		if found {
			view.Exists, view.Phase = true, vm.Status.Phase
			if ready := meta.FindStatusCondition(vm.Status.Conditions, commonv1.ConditionReady); ready != nil && ready.Status != metav1.ConditionTrue {
				view.Reason, view.Message = ready.Reason, ready.Message
			}
			observed.VMNames[worker.Name] = vm.Name
		}
		observed.Workers = append(observed.Workers, view)
	}
	return observed, nil
}

func (r *Reconciler) observeControlPlane(ctx context.Context, cluster computev1.KubernetesCluster) (ControlPlaneView, error) {
	replicas := Replicas(cluster.Spec)
	view := ControlPlaneView{Replicas: replicas}
	desired := &unstructured.Unstructured{}
	desired.SetGroupVersionKind(clusterGVK)
	err := r.Client.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: cluster.Name}, desired)
	if apierrors.IsNotFound(err) || notFound(err) {
		return view, nil
	}
	if err != nil {
		return view, err
	}
	if !metav1.IsControlledBy(desired, &cluster) {
		return view, nil
	}
	ready, err := r.readyPods(ctx, cluster, desired, StatefulSetName(cluster.Name), ControlPlanePodNames(cluster.Name, replicas))
	if err != nil {
		return view, err
	}
	view.ReadyReplicas = ready
	reported, _, _ := unstructured.NestedInt64(desired.Object, "status", "readyReplicas")
	if reported < int64(Quorum(replicas)) || ready < Quorum(replicas) {
		return view, nil
	}
	if HighlyAvailable(cluster.Spec) {
		members, err := r.readyPods(ctx, cluster, desired, EtcdStatefulSetName(cluster.Name), EtcdPodNames(cluster.Name, replicas))
		if err != nil || members < Quorum(replicas) {
			return view, err
		}
	}
	exists, err := r.kubeconfigExists(ctx, cluster, desired)
	view.Ready = exists
	return view, err
}

// readyPods counts the ready pods of a StatefulSet that the k0smotron
// Cluster owns.
func (r *Reconciler) readyPods(ctx context.Context, cluster computev1.KubernetesCluster, k0s *unstructured.Unstructured, statefulSet string, pods []string) (int32, error) {
	var sts appsv1.StatefulSet
	err := r.Client.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: statefulSet}, &sts)
	if apierrors.IsNotFound(err) || (err == nil && !metav1.IsControlledBy(&sts, k0s)) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	var ready int32
	for _, name := range pods {
		var pod corev1.Pod
		err := r.Client.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: name}, &pod)
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return 0, err
		}
		if metav1.IsControlledBy(&pod, &sts) && podReady(pod) {
			ready++
		}
	}
	return ready, nil
}

func podReady(pod corev1.Pod) bool {
	for _, condition := range pod.Status.Conditions {
		if condition.Type == corev1.PodReady && condition.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

func (r *Reconciler) kubeconfigExists(ctx context.Context, cluster computev1.KubernetesCluster, k0s *unstructured.Unstructured) (bool, error) {
	var secret corev1.Secret
	err := r.secretReader().Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: KubeconfigSecretName(cluster.Name)}, &secret)
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	return err == nil && metav1.IsControlledBy(&secret, k0s), err
}
