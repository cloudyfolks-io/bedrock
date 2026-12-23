package container

import (
	"context"
	"slices"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	nodev1 "k8s.io/api/node/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
	networkv1 "github.com/cloudyfolks-io/bedrock/api/network/v1alpha1"
	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	storagev1 "github.com/cloudyfolks-io/bedrock/api/storage/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/kinds"
	"github.com/cloudyfolks-io/bedrock/internal/network/fabric"
)

var requiredKinds = []schema.GroupVersionKind{fabric.IPGVK}

func SetupWithManager(mgr ctrl.Manager) error {
	return kinds.SetupWhenServed(mgr, "container", requiredKinds, setupControllers)
}

func setupControllers(mgr ctrl.Manager) error {
	r := &Reconciler{Client: mgr.GetClient(), Secrets: mgr.GetAPIReader(), FabricIPs: mgr.GetCache(), Scheme: mgr.GetScheme(), Now: time.Now}
	return r.SetupWithManager(mgr)
}

func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("container").
		For(&computev1.Container{}).
		Owns(&appsv1.Deployment{}).
		Owns(&autoscalingv2.HorizontalPodAutoscaler{}).
		Watches(&corev1.Pod{}, handler.EnqueueRequestsFromMapFunc(containerOfPod)).
		Watches(&networkv1.Subnet{}, handler.EnqueueRequestsFromMapFunc(r.containersOf(usesSubnet))).
		Watches(&networkv1.SecurityGroup{}, handler.EnqueueRequestsFromMapFunc(r.containersOf(usesGroup))).
		Watches(&storagev1.FileShare{}, handler.EnqueueRequestsFromMapFunc(r.containersOf(UsesShare))).
		Watches(&nodev1.RuntimeClass{}, handler.EnqueueRequestsFromMapFunc(r.allContainers)).
		Watches(&platformv1.Cluster{}, handler.EnqueueRequestsFromMapFunc(r.allContainers)).
		Watches(&corev1.Namespace{}, handler.EnqueueRequestsFromMapFunc(r.inNamespace), builder.WithPredicates(predicate.LabelChangedPredicate{})).
		Watches(&platformv1.Setting{}, handler.EnqueueRequestsFromMapFunc(r.allContainers), builder.WithPredicates(predicate.NewPredicateFuncs(func(obj client.Object) bool {
			return obj.GetName() == RuntimeSetting || strings.HasPrefix(obj.GetName(), "network.")
		}))).
		Complete(r)
}

func containerOfPod(_ context.Context, obj client.Object) []reconcile.Request {
	labels := obj.GetLabels()
	if labels[commonv1.LabelKind] != Kind || labels[commonv1.LabelName] == "" {
		return nil
	}
	return []reconcile.Request{{NamespacedName: client.ObjectKey{Namespace: obj.GetNamespace(), Name: labels[commonv1.LabelName]}}}
}

type containerFilter func(c computev1.Container, name string) bool

func usesSubnet(c computev1.Container, name string) bool { return SubnetName(c.Spec) == name }

func usesGroup(c computev1.Container, name string) bool {
	return slices.Contains(c.Spec.Network.SecurityGroups, name)
}

// UsesShare says whether the container mounts the FileShare.
func UsesShare(c computev1.Container, name string) bool {
	return slices.ContainsFunc(c.Spec.Shares, func(mount computev1.ContainerShare) bool { return mount.ShareRef == name })
}

func (r *Reconciler) containersOf(uses containerFilter) handler.MapFunc {
	return func(ctx context.Context, obj client.Object) []reconcile.Request {
		var list computev1.ContainerList
		if err := r.Client.List(ctx, &list, client.InNamespace(obj.GetNamespace())); err != nil {
			return nil
		}
		var requests []reconcile.Request
		for _, c := range list.Items {
			if uses(c, obj.GetName()) {
				requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&c)})
			}
		}
		return requests
	}
}

func (r *Reconciler) inNamespace(ctx context.Context, namespace client.Object) []reconcile.Request {
	var list computev1.ContainerList
	if err := r.Client.List(ctx, &list, client.InNamespace(namespace.GetName())); err != nil {
		return nil
	}
	requests := make([]reconcile.Request, 0, len(list.Items))
	for _, c := range list.Items {
		requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&c)})
	}
	return requests
}

func (r *Reconciler) allContainers(ctx context.Context, _ client.Object) []reconcile.Request {
	var list computev1.ContainerList
	if err := r.Client.List(ctx, &list); err != nil {
		return nil
	}
	requests := make([]reconcile.Request, 0, len(list.Items))
	for _, c := range list.Items {
		requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&c)})
	}
	return requests
}
