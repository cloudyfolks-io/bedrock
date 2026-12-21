package container

import (
	"context"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/cloudyfolks-io/bedrock/api/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/kinds"
	"github.com/cloudyfolks-io/bedrock/internal/network"
	"github.com/cloudyfolks-io/bedrock/internal/network/fabric"
)

// SetupBuildsWithManager registers the controllers of the optional Build
// product. The operator calls it only for a release that includes the product.
func SetupBuildsWithManager(mgr ctrl.Manager) error {
	required := append(requiredKinds,
		fabric.SubnetGVK, fabric.VpcGVK, fabric.OvnEipGVK, fabric.OvnSnatRuleGVK,
		network.VPCAttachment().GroupVersionKind(),
	)
	return kinds.SetupWhenServed(mgr, "build", required, setupBuildControllers)
}

func setupBuildControllers(mgr ctrl.Manager) error {
	r := &BuildReconciler{Client: mgr.GetClient(), Secrets: mgr.GetAPIReader(), Scheme: mgr.GetScheme(), Now: time.Now}
	if err := r.SetupWithManager(mgr); err != nil {
		return err
	}
	return (&BuildConfigReconciler{Client: mgr.GetClient()}).SetupWithManager(mgr)
}

func (r *BuildReconciler) SetupWithManager(mgr ctrl.Manager) error {
	pending := handler.EnqueueRequestsFromMapFunc(r.pendingBuilds)
	return ctrl.NewControllerManagedBy(mgr).
		Named("build").
		For(&v1alpha1.Build{}).
		Owns(&batchv1.Job{}).
		Watches(&corev1.Pod{}, handler.EnqueueRequestsFromMapFunc(buildOfPod)).
		Watches(&v1alpha1.Subnet{}, handler.EnqueueRequestsFromMapFunc(r.buildsOfSubnet)).
		Watches(buildNetworkObject(fabric.SubnetGVK), pending, builder.WithPredicates(managedEgressSubnetChanged())).
		Watches(buildNetworkObject(fabric.VpcGVK), pending, builder.WithPredicates(network.EgressVpcChanged())).
		Watches(buildNetworkObject(fabric.OvnEipGVK), pending, builder.WithPredicates(network.EgressNATChanged(r.Client))).
		Watches(buildNetworkObject(fabric.OvnSnatRuleGVK), pending, builder.WithPredicates(network.EgressNATChanged(r.Client))).
		Watches(network.VPCAttachment(), pending, builder.WithPredicates(predicate.NewPredicateFuncs(func(obj client.Object) bool {
			return obj.GetNamespace() == network.VPCAttachmentNamespace && obj.GetName() == network.VPCAttachmentName ||
				obj.GetNamespace() == network.EgressAttachmentNamespace && obj.GetName() == network.EgressAttachmentName
		}))).
		Watches(&v1alpha1.Cluster{}, pending).
		Watches(&v1alpha1.Setting{}, pending, builder.WithPredicates(predicate.NewPredicateFuncs(func(obj client.Object) bool {
			return strings.HasPrefix(obj.GetName(), "network.") || obj.GetName() == SettingBuildEnabled
		}))).
		Complete(r)
}

func managedEgressSubnetChanged() predicate.Predicate {
	named := predicate.NewPredicateFuncs(func(obj client.Object) bool {
		return obj.GetName() == network.EgressManagedSubnetName || obj.GetName() == network.TenantWorkloadSubnet
	})
	return predicate.And(named, predicate.Funcs{UpdateFunc: func(e event.UpdateEvent) bool {
		old := e.ObjectOld.(*unstructured.Unstructured)
		current := e.ObjectNew.(*unstructured.Unstructured)
		return fabric.SubnetReady(old) != fabric.SubnetReady(current) ||
			old.GetLabels()[network.LabelComponent] != current.GetLabels()[network.LabelComponent] ||
			old.GetDeletionTimestamp().IsZero() != current.GetDeletionTimestamp().IsZero()
	}})
}

func (r *BuildReconciler) pendingBuilds(ctx context.Context, obj client.Object) []reconcile.Request {
	_, managed := obj.(*unstructured.Unstructured)
	var builds v1alpha1.BuildList
	if err := r.Client.List(ctx, &builds); err != nil {
		return nil
	}
	var requests []reconcile.Request
	for _, build := range builds.Items {
		if managed && (build.Spec.Network.SubnetRef != "" || build.Status.Reason != ReasonManagedEgressNotConfigured) {
			continue
		}
		if build.Status.JobName == "" && !IsTerminalBuildPhase(build.Status.Phase) {
			requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&build)})
		}
	}
	return requests
}

func buildOfPod(_ context.Context, obj client.Object) []reconcile.Request {
	labels := obj.GetLabels()
	if labels[v1alpha1.LabelKind] != BuildKind || labels[v1alpha1.LabelName] == "" {
		return nil
	}
	return []reconcile.Request{{NamespacedName: client.ObjectKey{Namespace: obj.GetNamespace(), Name: labels[v1alpha1.LabelName]}}}
}

func (r *BuildReconciler) buildsOfSubnet(ctx context.Context, obj client.Object) []reconcile.Request {
	var list v1alpha1.BuildList
	if err := r.Client.List(ctx, &list, client.InNamespace(obj.GetNamespace())); err != nil {
		return nil
	}
	var requests []reconcile.Request
	for _, b := range list.Items {
		if b.Spec.Network.SubnetRef == obj.GetName() && !IsTerminalBuildPhase(b.Status.Phase) {
			requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&b)})
		}
	}
	return requests
}
