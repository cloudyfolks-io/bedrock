package database

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	databasev1 "github.com/cloudyfolks-io/bedrock/api/database/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/platform"
)

var (
	Finalizer = platform.Finalizer(Kind)

	ClusterGVK         = schema.GroupVersionKind{Group: "postgresql.cnpg.io", Version: "v1", Kind: "Cluster"}
	ScheduledBackupGVK = schema.GroupVersionKind{Group: "postgresql.cnpg.io", Version: "v1", Kind: "ScheduledBackup"}
	BackupGVK          = schema.GroupVersionKind{Group: "postgresql.cnpg.io", Version: "v1", Kind: "Backup"}
	ObjectStoreGVK     = schema.GroupVersionKind{Group: "barmancloud.cnpg.io", Version: "v1", Kind: "ObjectStore"}
	ServiceGVK         = schema.GroupVersionKind{Version: "v1", Kind: "Service"}
	SecretGVK          = schema.GroupVersionKind{Version: "v1", Kind: "Secret"}
	DeploymentGVK      = schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "Deployment"}
	NetworkPolicyGVK   = schema.GroupVersionKind{Group: "networking.k8s.io", Version: "v1", Kind: "NetworkPolicy"}
	CertificateGVK     = schema.GroupVersionKind{Group: "cert-manager.io", Version: "v1", Kind: "Certificate"}
	PersistentClaimGVK = schema.GroupVersionKind{Version: "v1", Kind: "PersistentVolumeClaim"}
	ConfigMapGVK       = schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"}
	PodGVK             = schema.GroupVersionKind{Version: "v1", Kind: "Pod"}
	NamespaceGVK       = schema.GroupVersionKind{Version: "v1", Kind: "Namespace"}
)

func EngineGVKs() []schema.GroupVersionKind {
	return append([]schema.GroupVersionKind{
		ScheduledBackupGVK, ClusterGVK, ObjectStoreGVK,
		DeploymentGVK, ServiceGVK, NetworkPolicyGVK, CertificateGVK, SecretGVK,
		ConfigMapGVK, PodGVK, PersistentClaimGVK,
	}, additionalEngineGVKs()...)
}

type Project struct {
	Namespace string
	Tenant    string
	Name      string
}

func ProjectOf(ctx context.Context, c client.Reader, namespace string) (Project, bool, error) {
	ns := &metav1.PartialObjectMetadata{}
	ns.SetGroupVersionKind(NamespaceGVK)
	if err := c.Get(ctx, client.ObjectKey{Name: namespace}, ns); err != nil {
		return Project{}, false, client.IgnoreNotFound(err)
	}
	labels := ns.GetLabels()
	project := Project{Namespace: namespace, Tenant: labels[commonv1.LabelTenant], Name: labels[commonv1.LabelProject]}
	return project, project.Tenant != "" && project.Name != "", nil
}

func OwnerOf(db databasev1.Database, project Project) platform.Owner {
	return platform.Owner{Kind: Kind, Name: db.Name, Namespace: db.Namespace, UID: db.UID, Tenant: project.Tenant, Project: project.Name}
}

func Adopt(obj *unstructured.Unstructured, db databasev1.Database, project Project) *unstructured.Unstructured {
	adopted := platform.Adopt(obj, OwnerOf(db, project))
	labels := adopted.GetLabels()
	labels[LabelManagedBy] = ManagedBy
	labels[LabelInstance] = Name(db.UID)
	adopted.SetLabels(labels)
	return adopted
}

func OwnedMetadata(db databasev1.Database, project Project) (map[string]string, map[string]string) {
	probe := Adopt(&unstructured.Unstructured{Object: map[string]any{}}, db, project)
	return probe.GetLabels(), probe.GetAnnotations()
}

func InstanceSelector(db databasev1.Database) client.MatchingLabels {
	return client.MatchingLabels{LabelManagedBy: ManagedBy, LabelInstance: Name(db.UID)}
}

func engineSelector(db databasev1.Database, gvk schema.GroupVersionKind) client.MatchingLabels {
	if gvk == SecretGVK {
		return client.MatchingLabels{LabelInstance: Name(db.UID)}
	}
	return InstanceSelector(db)
}

func OwnerExists(c client.Reader) func(context.Context, platform.Owner) (bool, error) {
	return func(ctx context.Context, owner platform.Owner) (bool, error) {
		if owner.Kind != Kind || owner.UID == "" {
			return true, nil
		}
		var db databasev1.Database
		err := c.Get(ctx, client.ObjectKey{Namespace: owner.Namespace, Name: owner.Name}, &db)
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		return db.UID == owner.UID, nil
	}
}

func EnsureFinalizer(ctx context.Context, c client.Client, db *databasev1.Database) error {
	return patchFinalizer(ctx, c, db, controllerutil.AddFinalizer)
}

func ReleaseFinalizer(ctx context.Context, c client.Client, db *databasev1.Database) error {
	return patchFinalizer(ctx, c, db, controllerutil.RemoveFinalizer)
}

func patchFinalizer(ctx context.Context, c client.Client, db *databasev1.Database, change func(client.Object, string) bool) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := c.Get(ctx, client.ObjectKeyFromObject(db), db); err != nil {
			return client.IgnoreNotFound(err)
		}
		before := db.DeepCopy()
		if !change(db, Finalizer) {
			return nil
		}
		return c.Patch(ctx, db, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}), client.FieldOwner(databasev1.DatabaseFieldManager))
	})
}

func EngineObjects(ctx context.Context, c client.Reader, db databasev1.Database) ([]*unstructured.Unstructured, error) {
	var found []*unstructured.Unstructured
	for _, gvk := range EngineGVKs() {
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(gvk.GroupVersion().WithKind(gvk.Kind + "List"))
		err := c.List(ctx, list, client.InNamespace(PlatformNamespace), engineSelector(db, gvk))
		if meta.IsNoMatchError(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for i := range list.Items {
			found = append(found, &list.Items[i])
		}
	}
	return found, nil
}

func DeleteProxySecret(ctx context.Context, c client.Client, db databasev1.Database) error {
	certificate := &unstructured.Unstructured{}
	certificate.SetGroupVersionKind(CertificateGVK)
	certificate.SetNamespace(db.Namespace)
	certificate.SetName(EndpointName(db))
	if err := c.Delete(ctx, certificate); client.IgnoreNotFound(err) != nil && !meta.IsNoMatchError(err) {
		return err
	}
	var secret corev1.Secret
	err := c.Get(ctx, client.ObjectKey{Namespace: db.Namespace, Name: EndpointName(db)}, &secret)
	if apierrors.IsNotFound(err) || err == nil && secret.Labels[LabelInstance] != Name(db.UID) {
		return nil
	}
	if err != nil {
		return err
	}
	return client.IgnoreNotFound(c.Delete(ctx, &secret))
}

func DeleteEngineObjects(ctx context.Context, c client.Client, db databasev1.Database) (bool, error) {
	found, err := EngineObjects(ctx, c, db)
	if err != nil {
		return false, err
	}
	for _, obj := range found {
		if obj.GetDeletionTimestamp().IsZero() {
			if err := c.Delete(ctx, obj); client.IgnoreNotFound(err) != nil {
				return false, err
			}
		}
	}
	return len(found) == 0, nil
}

// RetireOrphanedEngineWorkloads runs once Bedrock's own engine objects are
// gone. Engine operators label their pods and claims with the instance but
// their own managed-by value, so DeleteEngineObjects does not see them. The
// MySQL operator ends a volume resize by deleting its StatefulSet with orphan
// propagation; when the database is deleted before the next reconcile, the
// delete finalizers run instead of a recreate, the pod keeps no owner for the
// garbage collector, and it pins its claim. With the engine resource gone,
// nothing else will retire instance pods or claims that have no owner, so
// delete them under UID and resource-version preconditions. Objects with an
// owner are left to the garbage collector. Report gone only when no pod or
// claim of the instance remains, and log what the delete still waits for.
func RetireOrphanedEngineWorkloads(ctx context.Context, c client.Client, db databasev1.Database) (bool, error) {
	selector := client.MatchingLabels{LabelInstance: Name(db.UID)}
	var pods corev1.PodList
	if err := c.List(ctx, &pods, client.InNamespace(PlatformNamespace), selector); err != nil {
		return false, err
	}
	var claims corev1.PersistentVolumeClaimList
	if err := c.List(ctx, &claims, client.InNamespace(PlatformNamespace), selector); err != nil {
		return false, err
	}
	var remaining []string
	for _, objs := range [][]client.Object{podObjects(pods.Items), claimObjects(claims.Items)} {
		for _, obj := range objs {
			remaining = append(remaining, fmt.Sprintf("%T/%s", obj, obj.GetName()))
			if !obj.GetDeletionTimestamp().IsZero() || len(obj.GetOwnerReferences()) != 0 {
				continue
			}
			uid, version := obj.GetUID(), obj.GetResourceVersion()
			err := c.Delete(ctx, obj, client.Preconditions{UID: &uid, ResourceVersion: &version})
			if client.IgnoreNotFound(err) != nil && !apierrors.IsConflict(err) {
				return false, err
			}
		}
	}
	if len(remaining) > 0 {
		log.FromContext(ctx).Info("waiting for the engine pods and claims of the deleted database", "remaining", remaining)
	}
	return len(remaining) == 0, nil
}

func podObjects(items []corev1.Pod) []client.Object {
	out := make([]client.Object, 0, len(items))
	for i := range items {
		out = append(out, &items[i])
	}
	return out
}

func claimObjects(items []corev1.PersistentVolumeClaim) []client.Object {
	out := make([]client.Object, 0, len(items))
	for i := range items {
		out = append(out, &items[i])
	}
	return out
}
