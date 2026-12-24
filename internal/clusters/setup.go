package clusters

import (
	"context"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	nodev1 "k8s.io/api/node/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
	networkv1 "github.com/cloudyfolks-io/bedrock/api/network/v1alpha1"
	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/addons"
)

func SetupWithManager(mgr ctrl.Manager) error {
	r := &Reconciler{Client: mgr.GetClient(), Secrets: mgr.GetAPIReader(), Reader: mgr.GetAPIReader(), FabricIPs: mgr.GetAPIReader(), Scheme: mgr.GetScheme(), Now: time.Now}
	return r.SetupWithManager(mgr)
}

func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	clusterObject := &unstructured.Unstructured{}
	clusterObject.SetGroupVersionKind(clusterGVK)
	return ctrl.NewControllerManagedBy(mgr).
		Named("kubernetescluster").
		For(&computev1.KubernetesCluster{}).
		Owns(&computev1.VirtualMachine{}).
		Owns(clusterObject).
		Watches(&corev1.Pod{}, handler.EnqueueRequestsFromMapFunc(clusterOfPod)).
		Watches(&networkv1.Subnet{}, handler.EnqueueRequestsFromMapFunc(r.clustersOf(usesSubnet))).
		Watches(&networkv1.SecurityGroup{}, handler.EnqueueRequestsFromMapFunc(r.clustersOf(usesGroup))).
		Watches(&platformv1.Addon{}, handler.EnqueueRequestsFromMapFunc(r.allClusters), builder.WithPredicates(predicate.NewPredicateFuncs(func(obj client.Object) bool {
			return obj.GetName() == addons.Clusters
		}))).
		Watches(&platformv1.Setting{}, handler.EnqueueRequestsFromMapFunc(r.allClusters), builder.WithPredicates(predicate.NewPredicateFuncs(func(obj client.Object) bool {
			return obj.GetName() == VersionsSetting || strings.HasPrefix(obj.GetName(), "network.") || obj.GetName() == "container.runtime-class" || obj.GetName() == certificateSettingKey
		}))).
		Watches(&platformv1.Cluster{}, handler.EnqueueRequestsFromMapFunc(r.allClusters)).
		Watches(&corev1.Namespace{}, handler.EnqueueRequestsFromMapFunc(r.inNamespace), builder.WithPredicates(predicate.LabelChangedPredicate{})).
		Watches(&nodev1.RuntimeClass{}, handler.EnqueueRequestsFromMapFunc(r.allClusters)).
		WithOptions(controller.Options{MaxConcurrentReconciles: 1}).
		Complete(r)
}

func clusterOfPod(_ context.Context, obj client.Object) []reconcile.Request {
	labels := obj.GetLabels()
	owner := metav1.GetControllerOf(obj)
	if labels["app"] != "k0smotron" || labels["cluster"] == "" || owner == nil || owner.Kind != "StatefulSet" ||
		(owner.Name != StatefulSetName(labels["cluster"]) && owner.Name != EtcdStatefulSetName(labels["cluster"])) {
		return nil
	}
	return []reconcile.Request{{NamespacedName: client.ObjectKey{Namespace: obj.GetNamespace(), Name: labels["cluster"]}}}
}

type clusterFilter func(cluster computev1.KubernetesCluster, name string) bool

func usesSubnet(cluster computev1.KubernetesCluster, name string) bool {
	return SubnetName(cluster.Spec) == name
}

func usesGroup(cluster computev1.KubernetesCluster, name string) bool {
	return slices.Contains(GroupNames(cluster.Spec), name)
}

func (r *Reconciler) clustersOf(uses clusterFilter) handler.MapFunc {
	return func(ctx context.Context, obj client.Object) []reconcile.Request {
		var list computev1.KubernetesClusterList
		if err := r.Client.List(ctx, &list, client.InNamespace(obj.GetNamespace())); err != nil {
			return nil
		}
		var requests []reconcile.Request
		for index := range list.Items {
			if uses(list.Items[index], obj.GetName()) {
				requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&list.Items[index])})
			}
		}
		return requests
	}
}

func (r *Reconciler) inNamespace(ctx context.Context, namespace client.Object) []reconcile.Request {
	var list computev1.KubernetesClusterList
	if err := r.Client.List(ctx, &list, client.InNamespace(namespace.GetName())); err != nil {
		return nil
	}
	requests := make([]reconcile.Request, 0, len(list.Items))
	for index := range list.Items {
		requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&list.Items[index])})
	}
	return requests
}

func (r *Reconciler) allClusters(ctx context.Context, _ client.Object) []reconcile.Request {
	var list computev1.KubernetesClusterList
	if err := r.Client.List(ctx, &list); err != nil {
		return nil
	}
	requests := make([]reconcile.Request, 0, len(list.Items))
	for index := range list.Items {
		requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&list.Items[index])})
	}
	return requests
}
