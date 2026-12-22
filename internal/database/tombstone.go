package database

import (
	"context"
	"errors"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	databasev1 "github.com/cloudyfolks-io/bedrock/api/database/v1alpha1"
)

const (
	AnnotationDeleteAfter = "bedrock.cloudyfolks.io/delete-after"
	tombstoneKind         = "Tombstone"
	tombstonePrefix       = "tombstone-"
)

func TombstoneName(uid types.UID) string { return tombstonePrefix + string(uid) }

func TombstoneObject(db databasev1.Database, project Project, deleteAfter time.Time) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name: TombstoneName(db.UID), Namespace: PlatformNamespace,
			Labels:      commonv1.TenantLabels(tombstoneKind, db.Name, project.Tenant, project.Name),
			Annotations: map[string]string{AnnotationDeleteAfter: deleteAfter.UTC().Format(time.RFC3339)},
		},
		Data: map[string]string{"namespace": db.Namespace, "name": db.Name},
	}
}

func EnsureTombstone(ctx context.Context, c client.Client, db databasev1.Database, project Project, retention time.Duration, now time.Time) error {
	var existing corev1.ConfigMap
	err := c.Get(ctx, client.ObjectKey{Namespace: PlatformNamespace, Name: TombstoneName(db.UID)}, &existing)
	if err == nil {
		return nil
	}
	if !apierrors.IsNotFound(err) {
		return err
	}
	err = c.Create(ctx, TombstoneObject(db, project, now.Add(retention)), client.FieldOwner(databasev1.DatabaseFieldManager))
	return client.IgnoreNotFound(client.IgnoreAlreadyExists(err))
}

func TombstoneNamespace(ctx context.Context, c client.Reader, uid string) (string, bool, error) {
	var tombstone corev1.ConfigMap
	err := c.Get(ctx, client.ObjectKey{Namespace: PlatformNamespace, Name: TombstoneName(types.UID(uid))}, &tombstone)
	if apierrors.IsNotFound(err) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return tombstone.Data["namespace"], true, nil
}

func PurgeBackups(ctx context.Context, c client.Client, store BackupStore, cfg Config, now time.Time) error {
	var tombstones corev1.ConfigMapList
	if err := c.List(ctx, &tombstones, client.InNamespace(PlatformNamespace), client.MatchingLabels{commonv1.LabelKind: tombstoneKind}); err != nil {
		return err
	}
	restoring, err := restoreSources(ctx, c)
	if err != nil {
		return err
	}
	var failures []error
	for i := range tombstones.Items {
		tombstone := &tombstones.Items[i]
		if !purgeDue(tombstone, now) || restoring[tombstone.Name[len(tombstonePrefix):]] {
			continue
		}
		if err := purge(ctx, c, store, cfg, tombstone); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

func restoreSources(ctx context.Context, c client.Reader) (map[string]bool, error) {
	var databases databasev1.DatabaseList
	if err := c.List(ctx, &databases); err != nil {
		return nil, err
	}
	sources := map[string]bool{}
	for _, db := range databases.Items {
		if db.Spec.Restore != nil && db.Annotations[annotationReadyOnce] != "true" {
			sources[db.Spec.Restore.SourceUID] = true
		}
	}
	return sources, nil
}

func purgeDue(tombstone *corev1.ConfigMap, now time.Time) bool {
	after, err := time.Parse(time.RFC3339, tombstone.Annotations[AnnotationDeleteAfter])
	return err == nil && !now.Before(after)
}

func purge(ctx context.Context, c client.Client, store BackupStore, cfg Config, tombstone *corev1.ConfigMap) error {
	keys, err := BackupCredentials(ctx, c)
	if err != nil {
		return err
	}
	prefix := tombstone.Name[len(tombstonePrefix):] + "/"
	if err := store.S3.DeletePrefix(ctx, store.Endpoint, store.Region, keys, cfg.BackupBucket, prefix); err != nil {
		return err
	}
	users := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: tombstone.Name, Namespace: PlatformNamespace}}
	if err := c.Delete(ctx, users); client.IgnoreNotFound(err) != nil {
		return err
	}
	return client.IgnoreNotFound(c.Delete(ctx, tombstone))
}

func EnsureTombstoneUsers(ctx context.Context, c client.Client, db databasev1.Database, project Project) error {
	if db.Spec.Engine != databasev1.DatabaseEngineMySQL {
		return nil
	}
	var users corev1.Secret
	err := c.Get(ctx, client.ObjectKey{Namespace: PlatformNamespace, Name: Suffixed(db.UID, SecretSuperuser)}, &users)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	kept := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name: TombstoneName(db.UID), Namespace: PlatformNamespace,
			Labels: commonv1.TenantLabels(tombstoneKind, db.Name, project.Tenant, project.Name),
		},
		Type: corev1.SecretTypeOpaque,
		Data: users.Data,
	}
	return client.IgnoreAlreadyExists(c.Create(ctx, kept, client.FieldOwner(databasev1.DatabaseFieldManager)))
}
