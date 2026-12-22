package database

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	databasev1 "github.com/cloudyfolks-io/bedrock/api/database/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/database/engine"
	"github.com/cloudyfolks-io/bedrock/internal/database/mysql"
	"github.com/cloudyfolks-io/bedrock/internal/objectstorage"
	"github.com/cloudyfolks-io/bedrock/internal/objectstorage/s3"
	"github.com/cloudyfolks-io/bedrock/internal/platform"
)

const (
	BackupSecretName     = "database-backups-s3"
	SizeSampleInterval   = 10 * time.Minute
	annotationBucket     = "bedrock.cloudyfolks.io/bucket-ready"
	maxBackupItems       = 100
	backupPhaseCompleted = "completed"
)

type BackupStore struct {
	S3       *s3.Client
	Endpoint string
	Region   string
}

func BackupIdentity() platform.Identity {
	return platform.Identity{
		Store:           objectstorage.Store(),
		Name:            BackupSecretName,
		TargetNamespace: PlatformNamespace,
		AccessKeyNames:  []string{"ACCESS_KEY_ID", "AWS_ACCESS_KEY_ID"},
		SecretKeyNames:  []string{"ACCESS_SECRET_KEY", "AWS_SECRET_ACCESS_KEY"},
		Manager:         databasev1.DatabaseFieldManager,
	}
}

func (s BackupStore) Credentials(secret corev1.Secret) s3.Credentials {
	return s3.Credentials{AccessKey: string(secret.Data["ACCESS_KEY_ID"]), SecretKey: string(secret.Data["ACCESS_SECRET_KEY"])}
}

func EnsureBackupStore(ctx context.Context, c client.Client, store BackupStore, bucket string) (bool, error) {
	ready, err := platform.EnsureStoreIdentity(ctx, c, BackupIdentity())
	if err != nil || !ready {
		return false, err
	}
	var secret corev1.Secret
	if err := c.Get(ctx, client.ObjectKey{Namespace: PlatformNamespace, Name: BackupSecretName}, &secret); err != nil {
		return false, err
	}
	if secret.Annotations[annotationBucket] == bucket {
		return true, nil
	}
	if err := platform.EnsureStoreBucket(ctx, store.S3, store.Endpoint, store.Region, store.Credentials(secret), bucket); err != nil {
		return false, err
	}
	return true, annotateBucket(ctx, c, bucket)
}

func annotateBucket(ctx context.Context, c client.Client, bucket string) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var secret corev1.Secret
		if err := c.Get(ctx, client.ObjectKey{Namespace: PlatformNamespace, Name: BackupSecretName}, &secret); err != nil {
			return err
		}
		before := secret.DeepCopy()
		if secret.Annotations == nil {
			secret.Annotations = map[string]string{}
		}
		secret.Annotations[annotationBucket] = bucket
		return c.Patch(ctx, &secret, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}), client.FieldOwner(databasev1.DatabaseFieldManager))
	})
}

func BackupCredentials(ctx context.Context, c client.Reader) (s3.Credentials, error) {
	var secret corev1.Secret
	if err := c.Get(ctx, client.ObjectKey{Namespace: PlatformNamespace, Name: BackupSecretName}, &secret); err != nil {
		return s3.Credentials{}, err
	}
	return BackupStore{}.Credentials(secret), nil
}

func BackupSpecOf(cfg Config, store BackupStore, backup databasev1.DatabaseBackupSpec) engine.BackupSpec {
	retention := cfg.RetentionDays
	if backup.RetentionDays != nil {
		retention = int(*backup.RetentionDays)
	}
	return engine.BackupSpec{
		Enabled: backup.Enabled, Bucket: cfg.BackupBucket, Endpoint: store.Endpoint, Region: store.Region,
		RetentionDays: retention, SecretName: BackupSecretName,
	}
}

func RetentionRefusal(cfg Config, backup databasev1.DatabaseBackupSpec) *Refusal {
	if backup.RetentionDays == nil {
		return nil
	}
	days := int(*backup.RetentionDays)
	if days >= cfg.RetentionMin && days <= cfg.RetentionMax {
		return nil
	}
	return refusal(ReasonRetentionOutOfRange, "backup.retentionDays must be from %d to %d", cfg.RetentionMin, cfg.RetentionMax)
}

func SizeSampleDue(previous *databasev1.DatabaseBackupStatus, now time.Time) bool {
	return previous == nil || previous.SizeSampledAt == nil || now.Sub(previous.SizeSampledAt.Time) >= SizeSampleInterval
}

func ListBackups(ctx context.Context, c client.Reader, db databasev1.Database) ([]*unstructured.Unstructured, error) {
	gvk, supported := backupGVK(db.Spec.Engine)
	if !supported {
		return nil, nil
	}
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(gvk.GroupVersion().WithKind(gvk.Kind + "List"))
	err := c.List(ctx, list, client.InNamespace(PlatformNamespace))
	if meta.IsNoMatchError(err) || apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var own []*unstructured.Unstructured
	for i := range list.Items {
		if backupClusterOf(&list.Items[i]) == Name(db.UID) {
			own = append(own, &list.Items[i])
		}
	}
	return own, nil
}

func timeField(obj *unstructured.Unstructured, fields ...string) *metav1.Time {
	raw, _, _ := unstructured.NestedString(obj.Object, append([]string{"status"}, fields...)...)
	parsed, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return nil
	}
	return &metav1.Time{Time: parsed.UTC()}
}

func BackupStatusOf(backups []*unstructured.Unstructured, sizeBytes int64, sampledAt *metav1.Time) *databasev1.DatabaseBackupStatus {
	items := make([]databasev1.DatabaseBackupItem, 0, len(backups))
	var completed []metav1.Time
	for _, backup := range backups {
		item := backupItemOf(backup)
		phase := item.Phase
		if phase == backupPhaseCompleted && item.CompletedAt != nil {
			completed = append(completed, *item.CompletedAt)
		}
		items = append(items, item)
	}
	sort.SliceStable(items, func(i, j int) bool { return newer(items[i], items[j]) })
	if len(items) > maxBackupItems {
		items = items[:maxBackupItems]
	}
	status := &databasev1.DatabaseBackupStatus{Items: items, SizeBytes: sizeBytes, SizeSampledAt: sampledAt}
	if len(completed) > 0 {
		sort.Slice(completed, func(i, j int) bool { return completed[i].Before(&completed[j]) })
		status.LastAt = &completed[len(completed)-1]
	}
	return status
}

func nativeRecoveryWindow(ctx context.Context, c client.Reader, db databasev1.Database, project Project, spec engine.BackupSpec, lastAt *metav1.Time, now time.Time) (*metav1.Time, *metav1.Time) {
	if db.Spec.Engine != databasev1.DatabaseEnginePostgreSQL || !spec.Enabled || db.UID == "" ||
		db.CreationTimestamp.IsZero() || spec.Bucket == "" || spec.Endpoint == "" || spec.SecretName == "" {
		return nil, nil
	}

	store := &unstructured.Unstructured{}
	store.SetGroupVersionKind(ObjectStoreGVK)
	key := client.ObjectKey{Namespace: PlatformNamespace, Name: Name(db.UID)}
	err := c.Get(ctx, key, store)
	created := store.GetCreationTimestamp()
	if err != nil || store.GetUID() == "" || store.GetDeletionTimestamp() != nil || created.IsZero() ||
		platform.OwnerOf(store) != OwnerOf(db, project) {
		return nil, nil
	}

	destination, _, _ := unstructured.NestedString(store.Object, "spec", "configuration", "destinationPath")
	endpoint, _, _ := unstructured.NestedString(store.Object, "spec", "configuration", "endpointURL")
	accessKey, _, _ := unstructured.NestedMap(store.Object, "spec", "configuration", "s3Credentials", "accessKeyId")
	secretKey, _, _ := unstructured.NestedMap(store.Object, "spec", "configuration", "s3Credentials", "secretAccessKey")
	server := string(db.UID)
	if destination != "s3://"+spec.Bucket+"/"+server+"/" || endpoint != spec.Endpoint ||
		accessKey["name"] != spec.SecretName || accessKey["key"] != "ACCESS_KEY_ID" ||
		secretKey["name"] != spec.SecretName || secretKey["key"] != "ACCESS_SECRET_KEY" {
		return nil, nil
	}

	from := timeField(store, "serverRecoveryWindow", server, "firstRecoverabilityPoint")
	to := timeField(store, "serverRecoveryWindow", server, "lastSuccessfulBackupTime")
	if from == nil || to == nil || from.Time.Before(db.CreationTimestamp.Time) || to.Time.Before(from.Time) ||
		to.Time.Before(created.Time) || to.Time.After(now) || (lastAt != nil && to.Time.Before(lastAt.Time)) {
		return nil, nil
	}
	if store.GetGeneration() > 1 {
		specWriteKnown := false
		for _, entry := range store.GetManagedFields() {
			if entry.Subresource != "" || entry.FieldsV1 == nil {
				continue
			}
			var fields map[string]json.RawMessage
			if json.Unmarshal(entry.FieldsV1.GetRawBytes(), &fields) != nil {
				return nil, nil
			}
			if _, ownsSpec := fields["f:spec"]; ownsSpec {
				if entry.Time == nil || !to.Time.After(entry.Time.Time) {
					return nil, nil
				}
				specWriteKnown = true
			}
		}
		if !specWriteKnown {
			return nil, nil
		}
	}
	first, _, _ := unstructured.NestedString(store.Object, "status", "serverRecoveryWindow", server, "firstRecoverabilityPoint")
	lower := from.Time.Truncate(time.Microsecond)
	if !databasev1.HasDatabaseTimePrecision(first) {
		lower = lower.Add(time.Microsecond)
	}
	upper := to.Time.Truncate(time.Microsecond)
	if lower.After(upper) {
		return nil, nil
	}
	return &metav1.Time{Time: lower}, &metav1.Time{Time: upper}
}

func backupItemOf(backup *unstructured.Unstructured) databasev1.DatabaseBackupItem {
	if backup.GetKind() != mysql.BackupGVK.Kind {
		phase, _, _ := unstructured.NestedString(backup.Object, "status", "phase")
		// CNPG sets startedAt of a plugin backup only on success, so a failed backup sorts by its reconcile or create time.
		started := timeField(backup, "startedAt")
		if started == nil {
			started = timeField(backup, "reconciliationStartedAt")
		}
		if created := backup.GetCreationTimestamp(); started == nil && !created.IsZero() {
			started = &metav1.Time{Time: created.UTC()}
		}
		return databasev1.DatabaseBackupItem{ID: backup.GetName(), Phase: phase, StartedAt: started, CompletedAt: timeField(backup, "stoppedAt")}
	}
	completed, failed := mysql.BackupState(backup)
	created := backup.GetCreationTimestamp()
	item := databasev1.DatabaseBackupItem{ID: backup.GetName(), Phase: "running", StartedAt: &created}
	switch {
	case failed:
		item.Phase = "failed"
	case completed != nil:
		item.Phase, item.CompletedAt = backupPhaseCompleted, &metav1.Time{Time: completed.UTC()}
	}
	return item
}

// expiredMySQLBackups returns the finished requested and pre-upgrade backups made before cutoff.
// The Percona schedule keep counts only the backups of its schedule, so nothing else removes these.
// The newest succeeded backup of any kind is kept: a restore resolves its source to it.
func expiredMySQLBackups(name string, backups []*unstructured.Unstructured, cutoff time.Time) []*unstructured.Unstructured {
	var newest *unstructured.Unstructured
	var newestAt time.Time
	for _, backup := range backups {
		if completed, _ := mysql.BackupState(backup); completed != nil && completed.After(newestAt) {
			newest, newestAt = backup, *completed
		}
	}
	var expired []*unstructured.Unstructured
	for _, backup := range backups {
		if backup == newest {
			continue
		}
		own := strings.HasPrefix(backup.GetName(), name+"-req-") || strings.HasPrefix(backup.GetName(), name+"-pre-")
		completed, failed := mysql.BackupState(backup)
		created := backup.GetCreationTimestamp()
		if own && (completed != nil || failed) && !created.IsZero() && created.Time.Before(cutoff) && backup.GetDeletionTimestamp() == nil {
			expired = append(expired, backup)
		}
	}
	return expired
}

func newer(a, b databasev1.DatabaseBackupItem) bool {
	switch {
	case a.StartedAt == nil || b.StartedAt == nil:
		return a.StartedAt != nil && b.StartedAt == nil || a.StartedAt == nil && b.StartedAt == nil && a.ID < b.ID
	case a.StartedAt.Equal(b.StartedAt):
		return a.ID < b.ID
	}
	return a.StartedAt.After(b.StartedAt.Time)
}

func SampleBackupSize(ctx context.Context, c client.Reader, store BackupStore, cfg Config, db databasev1.Database, now time.Time) (int64, *metav1.Time, error) {
	previous := db.Status.Backup
	if !SizeSampleDue(previous, now) {
		return previous.SizeBytes, previous.SizeSampledAt, nil
	}
	keys, err := BackupCredentials(ctx, c)
	if err != nil {
		return 0, nil, err
	}
	usage, err := store.S3.UsageOfPrefix(ctx, store.Endpoint, store.Region, keys, cfg.BackupBucket, string(db.UID)+"/")
	if err != nil {
		return keptSize(previous), keptTime(previous), err
	}
	return usage.Bytes, &metav1.Time{Time: now.UTC()}, nil
}

func keptSize(previous *databasev1.DatabaseBackupStatus) int64 {
	if previous == nil {
		return 0
	}
	return previous.SizeBytes
}

func keptTime(previous *databasev1.DatabaseBackupStatus) *metav1.Time {
	if previous == nil {
		return nil
	}
	return previous.SizeSampledAt
}
