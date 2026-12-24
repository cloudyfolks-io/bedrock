package database

import (
	"context"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	nodev1 "k8s.io/api/node/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	databasev1 "github.com/cloudyfolks-io/bedrock/api/database/v1alpha1"
	networkv1 "github.com/cloudyfolks-io/bedrock/api/network/v1alpha1"
	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/database/exec"
	"github.com/cloudyfolks-io/bedrock/internal/objectstorage"
	"github.com/cloudyfolks-io/bedrock/internal/objectstorage/s3"
)

func SetupWithManager(mgr ctrl.Manager, images []string) error {
	platform := &PlatformReconciler{Client: mgr.GetClient()}
	if err := platform.SetupWithManager(mgr); err != nil {
		return err
	}
	if err := mgr.Add(&Sweeper{Client: mgr.GetClient(), Store: BackupStore{S3: &s3.Client{}, Endpoint: objectstorage.Endpoint, Region: objectstorage.Region}}); err != nil {
		return err
	}
	engine := NewEngineFactory(mgr.GetAPIReader(), exec.Runner{Pods: mgr.GetAPIReader(), Executor: exec.KubeExecutor{Config: mgr.GetConfig(), OutputLimit: outputLimit}, Locks: &exec.Locks{}})
	if err := (&UserReconciler{Client: mgr.GetClient(), Engine: engine}).SetupWithManager(mgr); err != nil {
		return err
	}
	if err := (&SchemaReconciler{Client: mgr.GetClient(), Engine: engine}).SetupWithManager(mgr); err != nil {
		return err
	}
	if err := (&OffsiteReconciler{Client: mgr.GetClient(), Live: mgr.GetAPIReader(), Images: images}).SetupWithManager(mgr); err != nil {
		return err
	}
	store := BackupStore{S3: &s3.Client{}, Endpoint: objectstorage.Endpoint, Region: objectstorage.Region}
	reconciler := &Reconciler{
		Client: mgr.GetClient(), Live: mgr.GetAPIReader(), Images: images, Store: store, Alloc: &Allocator{}, Engine: engine,
		Recorder: mgr.GetEventRecorderFor("bedrock-database"),
	}
	return reconciler.SetupWithManager(mgr)
}

const outputLimit = 1 << 20

func (r *UserReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("database-user").
		For(&databasev1.DatabaseUser{}).
		Watches(&databasev1.Database{}, handler.EnqueueRequestsFromMapFunc(r.usersOfDatabase)).
		Watches(&databasev1.DatabaseSchema{}, handler.EnqueueRequestsFromMapFunc(r.usersOfSchema)).
		Complete(r)
}

func (r *UserReconciler) usersOfDatabase(ctx context.Context, obj client.Object) []reconcile.Request {
	return r.usersReferencing(ctx, obj.GetNamespace(), obj.GetName())
}

func (r *UserReconciler) usersOfSchema(ctx context.Context, obj client.Object) []reconcile.Request {
	schema, ok := obj.(*databasev1.DatabaseSchema)
	if !ok {
		return nil
	}
	return r.usersReferencing(ctx, schema.Namespace, schema.Spec.DatabaseRef)
}

func (r *UserReconciler) usersReferencing(ctx context.Context, namespace, database string) []reconcile.Request {
	var users databasev1.DatabaseUserList
	if err := r.Client.List(ctx, &users, client.InNamespace(namespace)); err != nil {
		return nil
	}
	var requests []reconcile.Request
	for i := range users.Items {
		if users.Items[i].Spec.DatabaseRef == database {
			requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&users.Items[i])})
		}
	}
	return requests
}

func (r *SchemaReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("database-schema").
		For(&databasev1.DatabaseSchema{}).
		Watches(&databasev1.Database{}, handler.EnqueueRequestsFromMapFunc(r.schemasOfDatabase)).
		Complete(r)
}

func (r *SchemaReconciler) schemasOfDatabase(ctx context.Context, obj client.Object) []reconcile.Request {
	var schemas databasev1.DatabaseSchemaList
	if err := r.Client.List(ctx, &schemas, client.InNamespace(obj.GetNamespace())); err != nil {
		return nil
	}
	var requests []reconcile.Request
	for i := range schemas.Items {
		if schemas.Items[i].Spec.DatabaseRef == obj.GetName() {
			requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&schemas.Items[i])})
		}
	}
	return requests
}

func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("database").
		For(&databasev1.Database{}).
		Owns(&appsv1.Deployment{}).
		Owns(&networkv1.SecurityGroup{}).
		Watches(&appsv1.Deployment{}, handler.EnqueueRequestsFromMapFunc(r.databaseOfInstance), builder.WithPredicates(predicate.NewPredicateFuncs(inPlatformNamespace))).
		Watches(&corev1.Namespace{}, handler.EnqueueRequestsFromMapFunc(r.databasesOfNamespace), builder.WithPredicates(predicate.LabelChangedPredicate{})).
		Watches(&networkv1.Subnet{}, handler.EnqueueRequestsFromMapFunc(r.databasesOfSubnet)).
		Watches(&platformv1.Setting{}, handler.EnqueueRequestsFromMapFunc(r.allDatabases), builder.WithPredicates(predicate.NewPredicateFuncs(databaseSetting))).
		Watches(&platformv1.Cluster{}, handler.EnqueueRequestsFromMapFunc(r.allDatabases)).
		Watches(&nodev1.RuntimeClass{}, handler.EnqueueRequestsFromMapFunc(r.allDatabases)).
		Watches(&platformv1.Addon{}, handler.EnqueueRequestsFromMapFunc(r.allDatabases), builder.WithPredicates(predicate.NewPredicateFuncs(engineAddon))).
		Complete(r)
}

func inPlatformNamespace(obj client.Object) bool { return obj.GetNamespace() == PlatformNamespace }

func (r *Reconciler) databaseOfInstance(ctx context.Context, obj client.Object) []reconcile.Request {
	uid := obj.GetLabels()[LabelInstance]
	var list databasev1.DatabaseList
	if uid == "" || r.Client.List(ctx, &list) != nil {
		return nil
	}
	for i := range list.Items {
		if Name(list.Items[i].UID) == uid {
			return []reconcile.Request{{NamespacedName: client.ObjectKeyFromObject(&list.Items[i])}}
		}
	}
	return nil
}

func (r *Reconciler) databasesOfNamespace(ctx context.Context, obj client.Object) []reconcile.Request {
	var list databasev1.DatabaseList
	if err := r.Client.List(ctx, &list, client.InNamespace(obj.GetName())); err != nil {
		return nil
	}
	requests := make([]reconcile.Request, 0, len(list.Items))
	for i := range list.Items {
		requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&list.Items[i])})
	}
	return requests
}

func (r *Reconciler) databasesOfSubnet(ctx context.Context, obj client.Object) []reconcile.Request {
	var list databasev1.DatabaseList
	if err := r.Client.List(ctx, &list, client.InNamespace(obj.GetNamespace())); err != nil {
		return nil
	}
	var requests []reconcile.Request
	for i := range list.Items {
		if subnet := list.Items[i].Spec.SubnetRef; subnet == obj.GetName() || subnet == "" && obj.GetName() == "default" {
			requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&list.Items[i])})
		}
	}
	return requests
}

func databaseSetting(obj client.Object) bool {
	return strings.HasPrefix(obj.GetName(), settingPrefix) || strings.HasPrefix(obj.GetName(), "network.") || obj.GetName() == "container.runtime-class"
}

func (r *Reconciler) allDatabases(ctx context.Context, _ client.Object) []reconcile.Request {
	var list databasev1.DatabaseList
	if err := r.Client.List(ctx, &list); err != nil {
		return nil
	}
	requests := make([]reconcile.Request, 0, len(list.Items))
	for i := range list.Items {
		requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&list.Items[i])})
	}
	return requests
}

var platformRequest = []reconcile.Request{{NamespacedName: types.NamespacedName{Name: PlatformNamespace}}}

type PlatformReconciler struct {
	Client client.Client
}

func (r *PlatformReconciler) Reconcile(ctx context.Context, _ ctrl.Request) (ctrl.Result, error) {
	cfg, err := LoadConfig(ctx, r.Client)
	if err != nil || !cfg.Enabled {
		return ctrl.Result{}, nil
	}
	return ctrl.Result{}, EnsurePlatform(ctx, r.Client, cfg)
}

func (r *PlatformReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("database-platform").
		Watches(&platformv1.Setting{}, handler.EnqueueRequestsFromMapFunc(func(context.Context, client.Object) []reconcile.Request { return platformRequest }), builder.WithPredicates(predicate.NewPredicateFuncs(databaseSetting))).
		Complete(r)
}

func CachedTypes() []client.Object {
	return []client.Object{
		&databasev1.Database{}, &databasev1.DatabaseUser{}, &databasev1.DatabaseSchema{},
		&platformv1.Setting{}, &platformv1.Addon{}, &networkv1.Subnet{}, &networkv1.SecurityGroup{},
		&appsv1.Deployment{}, &platformv1.Cluster{}, &nodev1.RuntimeClass{}, &corev1.Namespace{},
	}
}
