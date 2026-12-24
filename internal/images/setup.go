package images

import (
	"context"
	"errors"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	storagev1 "github.com/cloudyfolks-io/bedrock/api/storage/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/hostruntime"
	"github.com/cloudyfolks-io/bedrock/internal/kinds"
	"github.com/cloudyfolks-io/bedrock/internal/release"
)

type ImageReconciler struct {
	Client client.Client
	// Events reads the events of claims without a cache; nil reads with Client.
	Events client.Reader
	Now    func() time.Time
}

func (r *ImageReconciler) events() client.Reader {
	if r.Events != nil {
		return r.Events
	}
	return r.Client
}

type ClusterImageReconciler struct {
	Client client.Client
	Now    func() time.Time
}

func (r *ImageReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var img computev1.Image
	if err := r.Client.Get(ctx, req.NamespacedName, &img); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !img.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}
	var namespace corev1.Namespace
	if err := r.Client.Get(ctx, client.ObjectKey{Name: img.Namespace}, &namespace); client.IgnoreNotFound(err) != nil {
		return ctrl.Result{}, err
	}
	tenant, project := tenantOf(namespace)
	now := r.Now()
	plan, err := reconcileSubject(ctx, r.Client, r.events(), SubjectOfImage(img, tenant, project), img.Status, now)
	if plan.Result.Phase == "" {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: plan.Requeue}, errors.Join(err, writeStatus(ctx, r.Client, &img, imageStatus, plan.Result, now))
}

func (r *ClusterImageReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var img computev1.ClusterImage
	if err := r.Client.Get(ctx, req.NamespacedName, &img); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !img.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}
	now := r.Now()
	plan, err := reconcileSubject(ctx, r.Client, r.Client, SubjectOfClusterImage(img), img.Status, now)
	if plan.Result.Phase == "" {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: plan.Requeue}, errors.Join(err, writeStatus(ctx, r.Client, &img, clusterImageStatus, plan.Result, now))
}

func imageStatus(img *computev1.Image) *computev1.ImageStatus {
	return &img.Status
}

func clusterImageStatus(img *computev1.ClusterImage) *computev1.ImageStatus {
	return &img.Status
}

func SetupWithManager(mgr ctrl.Manager) error {
	return kinds.SetupWhenServed(mgr, "images", ownedGVKs, setupControllers)
}

func setupControllers(mgr ctrl.Manager) error {
	images := ownedKinds(ctrl.NewControllerManagedBy(mgr).Named("image").For(&computev1.Image{})).
		Watches(&platformv1.Setting{}, handler.EnqueueRequestsFromMapFunc(enqueueImages(mgr.GetClient())), builder.WithPredicates(platformSettings())).
		Watches(&storagev1.VolumeType{}, handler.EnqueueRequestsFromMapFunc(enqueueImages(mgr.GetClient())), builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&corev1.PersistentVolumeClaim{}, handler.EnqueueRequestsFromMapFunc(enqueueImages(mgr.GetClient())), builder.WithPredicates(copySourceDeleted())).
		WatchesMetadata(&corev1.Secret{}, handler.EnqueueRequestsFromMapFunc(enqueueImages(mgr.GetClient())), builder.WithPredicates(registriesSecret()))
	if err := images.Complete(&ImageReconciler{Client: mgr.GetClient(), Events: mgr.GetAPIReader(), Now: time.Now}); err != nil {
		return err
	}
	clusterImages := ownedKinds(ctrl.NewControllerManagedBy(mgr).Named("clusterimage").For(&computev1.ClusterImage{})).
		Watches(&platformv1.Setting{}, handler.EnqueueRequestsFromMapFunc(enqueueClusterImages(mgr.GetClient())), builder.WithPredicates(platformSettings())).
		Watches(&storagev1.VolumeType{}, handler.EnqueueRequestsFromMapFunc(enqueueClusterImages(mgr.GetClient())), builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&corev1.PersistentVolumeClaim{}, handler.EnqueueRequestsFromMapFunc(enqueueClusterImages(mgr.GetClient())), builder.WithPredicates(copySourceDeleted())).
		WatchesMetadata(&corev1.Secret{}, handler.EnqueueRequestsFromMapFunc(enqueueClusterImages(mgr.GetClient())), builder.WithPredicates(registriesSecret()))
	return clusterImages.Complete(&ClusterImageReconciler{Client: mgr.GetClient(), Now: time.Now})
}

func platformSettings() predicate.Predicate {
	return predicate.NewPredicateFuncs(func(obj client.Object) bool {
		return obj.GetName() == settingAdditionalCA || obj.GetName() == settingPlatformHost || obj.GetName() == settingRegistryHost
	})
}

// copySourceDeleted matches the loss of a source claim, which its image makes
// again.
func copySourceDeleted() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc:  func(event.CreateEvent) bool { return false },
		UpdateFunc:  func(event.UpdateEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
		DeleteFunc:  func(e event.DeleteEvent) bool { return e.Object.GetLabels()[LabelCopySource] == "true" },
	}
}

// registriesSecret matches the list of registries to trust. The operator
// watches Secrets in its own namespace only.
func registriesSecret() predicate.Predicate {
	return predicate.NewPredicateFuncs(func(obj client.Object) bool {
		return obj.GetNamespace() == release.SystemNamespace && obj.GetName() == hostruntime.RegistriesSecret
	})
}

func enqueueImages(c client.Reader) handler.MapFunc {
	return func(ctx context.Context, _ client.Object) []reconcile.Request {
		var list computev1.ImageList
		if err := c.List(ctx, &list); err != nil {
			return nil
		}
		requests := make([]reconcile.Request, 0, len(list.Items))
		for _, img := range list.Items {
			requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&img)})
		}
		return requests
	}
}

func enqueueClusterImages(c client.Reader) handler.MapFunc {
	return func(ctx context.Context, _ client.Object) []reconcile.Request {
		var list computev1.ClusterImageList
		if err := c.List(ctx, &list); err != nil {
			return nil
		}
		requests := make([]reconcile.Request, 0, len(list.Items))
		for _, img := range list.Items {
			requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&img)})
		}
		return requests
	}
}

var ownedGVKs = []schema.GroupVersionKind{DataVolumeGVK, DataImportCronGVK, DataSourceGVK, VolumeSnapshotGVK}

func ownedKinds(builder *ctrl.Builder) *ctrl.Builder {
	for _, gvk := range ownedGVKs {
		builder = builder.Owns(unstructuredOf(gvk))
	}
	return builder
}

func unstructuredOf(gvk schema.GroupVersionKind) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(gvk)
	return obj
}
