package backup

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	storagev1 "github.com/cloudyfolks-io/bedrock/api/storage/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/backup/target"
	"github.com/cloudyfolks-io/bedrock/internal/settings"
	"github.com/cloudyfolks-io/bedrock/internal/ssa"
)

const (
	SystemNamespace       = "bedrock-system"
	TargetSettingKey      = "backup.target"
	CredentialsSettingKey = "backup.credentials-secret"

	ReasonTargetInvalid      = "BackupTargetInvalid"
	ReasonCredentialsInvalid = "BackupCredentialsInvalid"

	requeueInstalling = 30 * time.Second
	requeueIdle       = 5 * time.Minute
	// requeueUnavailable is how often the location is read again while
	// Velero reports it Unavailable or has not validated it yet.
	requeueUnavailable = time.Minute

	keyAccessKeyID     = "access-key-id"
	keySecretAccessKey = "secret-access-key"
	keyRepositoryPass  = "repository-password"
	keyCA              = "ca.crt"
)

var requiredCredentialKeys = []string{keyAccessKeyID, keySecretAccessKey, keyRepositoryPass}

type TargetReconciler struct {
	Client    client.Client
	APIReader client.Reader
	Recorder  record.EventRecorder
}

func (r *TargetReconciler) Reconcile(ctx context.Context, _ ctrl.Request) (ctrl.Result, error) {
	rawTarget, err := settingValue(ctx, r.Client, TargetSettingKey)
	if err != nil {
		return ctrl.Result{}, err
	}
	if rawTarget == "" {
		if err := r.setAvailable(ctx, nil); err != nil {
			return ctrl.Result{}, err
		}
		if err := r.removeOwned(ctx); err != nil {
			return r.finish(err)
		}
		return r.finish(r.dropStaleRepositories(ctx))
	}
	tgt, err := target.Parse(rawTarget)
	if err != nil {
		r.warn(TargetSettingKey, ReasonTargetInvalid, err.Error())
		return ctrl.Result{RequeueAfter: requeueIdle}, r.setAvailable(ctx, unavailable(ReasonTargetInvalid, err.Error()))
	}
	secretName, err := settingValue(ctx, r.Client, CredentialsSettingKey)
	if err != nil {
		return ctrl.Result{}, err
	}
	secret, problem, err := r.credentialsSecret(ctx, secretName)
	if err != nil {
		return ctrl.Result{}, err
	}
	if problem != "" {
		r.warn(TargetSettingKey, ReasonCredentialsInvalid, problem)
		return ctrl.Result{RequeueAfter: requeueIdle}, r.setAvailable(ctx, unavailable(ReasonCredentialsInvalid, problem))
	}
	err = r.applyAll(ctx, tgt, secret)
	if err == nil {
		err = r.dropStaleRepositories(ctx)
	}
	result, err := r.finish(err)
	if err != nil {
		return result, err
	}
	return r.reportLocation(ctx, result)
}

func unavailable(reason, message string) *metav1.Condition {
	return &metav1.Condition{Type: platformv1.ConditionBackupTargetAvailable, Status: metav1.ConditionFalse, Reason: reason, Message: message}
}

// reportLocation mirrors the phase of the BackupStorageLocation in the
// Cluster condition BackupTargetAvailable. On the 3-node lab the location
// pointed at a bucket of a deleted test fixture ("NoSuchBucket") and
// nothing but Velero's own status said so.
func (r *TargetReconciler) reportLocation(ctx context.Context, result ctrl.Result) (ctrl.Result, error) {
	location := veleroStub("BackupStorageLocation", LocationName)
	err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(location), location)
	if meta.IsNoMatchError(err) {
		return result, nil
	}
	if err != nil && !apierrors.IsNotFound(err) {
		return ctrl.Result{}, err
	}
	condition := locationCondition(location, apierrors.IsNotFound(err))
	if condition.Status != metav1.ConditionTrue && (result.RequeueAfter == 0 || result.RequeueAfter > requeueUnavailable) {
		result.RequeueAfter = requeueUnavailable
	}
	return result, r.setAvailable(ctx, &condition)
}

func locationCondition(location *unstructured.Unstructured, missing bool) metav1.Condition {
	condition := metav1.Condition{Type: platformv1.ConditionBackupTargetAvailable}
	phase, _, _ := unstructured.NestedString(location.Object, "status", "phase")
	message, _, _ := unstructured.NestedString(location.Object, "status", "message")
	switch {
	case missing:
		condition.Status, condition.Reason, condition.Message = metav1.ConditionFalse, "LocationMissing", "the Velero BackupStorageLocation "+VeleroNamespace+"/"+LocationName+" does not exist"
	case phase == "Available":
		condition.Status, condition.Reason = metav1.ConditionTrue, "Available"
	case phase == "Unavailable":
		condition.Status, condition.Reason = metav1.ConditionFalse, "Unavailable"
		condition.Message = "Velero cannot use backup.target: " + cmpOr(message, "the location is unavailable") + ". Check the bucket, the endpoint and the Secret of backup.credentials-secret"
	default:
		condition.Status, condition.Reason, condition.Message = metav1.ConditionUnknown, "Validating", "Velero has not validated the location yet"
	}
	if len(condition.Message) > 32768 {
		condition.Message = condition.Message[:32768]
	}
	return condition
}

func cmpOr(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}

// setAvailable writes the condition to the Cluster, or removes it for nil.
// A cluster without its Cluster object has nothing to report on.
func (r *TargetReconciler) setAvailable(ctx context.Context, condition *metav1.Condition) error {
	var cluster platformv1.Cluster
	if err := r.Client.Get(ctx, client.ObjectKey{Name: platformv1.ClusterName}, &cluster); err != nil {
		return client.IgnoreNotFound(err)
	}
	patched := cluster.DeepCopy()
	if condition == nil {
		meta.RemoveStatusCondition(&patched.Status.Conditions, platformv1.ConditionBackupTargetAvailable)
	} else {
		next := *condition
		next.ObservedGeneration = cluster.Generation
		commonv1.SetCondition(&patched.Status.Conditions, next)
	}
	if equality.Semantic.DeepEqual(cluster.Status, patched.Status) {
		return nil
	}
	return r.Client.Status().Patch(ctx, patched, client.MergeFromWithOptions(&cluster, client.MergeFromWithOptimisticLock{}))
}

func (r *TargetReconciler) finish(err error) (ctrl.Result, error) {
	switch {
	case err == nil:
		return ctrl.Result{RequeueAfter: requeueIdle}, nil
	case isVeleroMissing(err):
		return ctrl.Result{RequeueAfter: requeueInstalling}, nil
	default:
		return ctrl.Result{}, err
	}
}

func (r *TargetReconciler) warn(settingName, reason, message string) {
	ref := &platformv1.Setting{ObjectMeta: metav1.ObjectMeta{Name: settingName}}
	r.Recorder.Event(ref, corev1.EventTypeWarning, reason, message)
}

func (r *TargetReconciler) credentialsSecret(ctx context.Context, name string) (*corev1.Secret, string, error) {
	if name == "" {
		return nil, CredentialsSettingKey + " is empty", nil
	}
	secret := &corev1.Secret{}
	err := r.APIReader.Get(ctx, types.NamespacedName{Namespace: SystemNamespace, Name: name}, secret)
	if apierrors.IsNotFound(err) {
		return nil, fmt.Sprintf("secret %s/%s does not exist", SystemNamespace, name), nil
	}
	if err != nil {
		return nil, "", err
	}
	if missing := missingKeys(secret.Data); len(missing) > 0 {
		return nil, "secret " + name + " lacks the keys " + strings.Join(missing, ", "), nil
	}
	return secret, "", nil
}

func missingKeys(data map[string][]byte) []string {
	var missing []string
	for _, key := range requiredCredentialKeys {
		if len(data[key]) == 0 {
			missing = append(missing, key)
		}
	}
	return missing
}

func (r *TargetReconciler) applyAll(ctx context.Context, tgt target.Target, secret *corev1.Secret) error {
	objects := []runtime.Object{
		RepositorySecret(string(secret.Data[keyRepositoryPass])),
		CredentialsSecret(string(secret.Data[keyAccessKeyID]), string(secret.Data[keySecretAccessKey])),
		AgentCredentialsSecret(string(secret.Data[keyAccessKeyID]), string(secret.Data[keySecretAccessKey]), secret.Data[keyCA]),
		SnapshotClass(),
		StorageLocation(tgt, secret.Data[keyCA]),
	}
	for _, obj := range objects {
		if err := ssa.Apply(ctx, r.Client, obj, storagev1.BackupFieldManager); err != nil {
			return err
		}
	}
	return nil
}

func (r *TargetReconciler) removeOwned(ctx context.Context) error {
	owned := []client.Object{
		veleroStub("BackupStorageLocation", LocationName),
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: CredentialsSecretName, Namespace: VeleroNamespace}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: RepositorySecretName, Namespace: VeleroNamespace}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: AgentCredentialsName, Namespace: SystemNamespace}},
	}
	for _, obj := range owned {
		if err := deleteOwned(ctx, r.Client, obj); err != nil {
			return err
		}
	}
	return nil
}

// ReasonStaleRepositoriesRemoved is the event on the Setting backup.target
// when the operator removes the BackupRepositories of an earlier location.
const ReasonStaleRepositoriesRemoved = "StaleRepositoriesRemoved"

// dropStaleRepositories deletes the Velero BackupRepositories of the
// location that are older than the location itself, or all of them when
// the location is gone. Velero marks them NotReady when the location is
// deleted ("re-establish on BSL change, create or delete") and ignores the
// creation of a new location with the same name, so the first backups
// after a removed and set again backup.target failed (S1-A O-repo). A
// deleted BackupRepository holds no data: the next backup makes a new one,
// which connects to the repository in the bucket or creates it.
func (r *TargetReconciler) dropStaleRepositories(ctx context.Context) error {
	location := veleroStub("BackupStorageLocation", LocationName)
	err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(location), location)
	if meta.IsNoMatchError(err) {
		return nil
	}
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	gone := apierrors.IsNotFound(err)
	created := location.GetCreationTimestamp()
	repositories := &unstructured.UnstructuredList{}
	repositories.SetGroupVersionKind(schema.GroupVersionKind{Group: "velero.io", Version: "v1", Kind: "BackupRepositoryList"})
	err = r.APIReader.List(ctx, repositories, client.InNamespace(VeleroNamespace), client.MatchingLabels{RepositoryLocationLabel: LocationName})
	if meta.IsNoMatchError(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var removed []string
	for i := range repositories.Items {
		repository := &repositories.Items[i]
		if made := repository.GetCreationTimestamp(); !gone && !made.Before(&created) {
			continue
		}
		if err := client.IgnoreNotFound(r.Client.Delete(ctx, repository)); err != nil {
			return err
		}
		removed = append(removed, repository.GetName())
	}
	if len(removed) > 0 {
		ref := &platformv1.Setting{ObjectMeta: metav1.ObjectMeta{Name: TargetSettingKey}}
		r.Recorder.Eventf(ref, corev1.EventTypeNormal, ReasonStaleRepositoriesRemoved, "removed the Velero BackupRepositories %s of an earlier backup location; the next backups make new ones", strings.Join(removed, ", "))
	}
	return nil
}

func veleroStub(kind, name string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(schema.GroupVersionKind{Group: "velero.io", Version: "v1", Kind: kind})
	u.SetNamespace(VeleroNamespace)
	u.SetName(name)
	return u
}

func deleteOwned(ctx context.Context, c client.Client, obj client.Object) error {
	err := c.Get(ctx, client.ObjectKeyFromObject(obj), obj)
	if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if _, owned := obj.GetLabels()[commonv1.LabelKind]; !owned {
		return nil
	}
	return client.IgnoreNotFound(c.Delete(ctx, obj))
}

func isVeleroMissing(err error) bool {
	return meta.IsNoMatchError(err) || apierrors.IsNotFound(err)
}

func settingValue(ctx context.Context, c client.Client, key string) (string, error) {
	setting := &platformv1.Setting{}
	err := c.Get(ctx, types.NamespacedName{Name: key}, setting)
	if err != nil && !apierrors.IsNotFound(err) {
		return "", err
	}
	if err == nil && setting.Spec.Value != "" {
		return setting.Spec.Value, nil
	}
	return settingDefault(key), nil
}

func settingDefault(key string) string {
	def, _ := settings.Lookup(key)
	return def.Default
}

var singleRequest = []reconcile.Request{{NamespacedName: types.NamespacedName{Name: "backup"}}}

func toSingleRequest(context.Context, client.Object) []reconcile.Request {
	return singleRequest
}

func backupSettingNames(obj client.Object) bool {
	return slices.Contains([]string{TargetSettingKey, CredentialsSettingKey}, obj.GetName())
}

func (r *TargetReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("backup-target").
		Watches(&platformv1.Setting{}, handler.EnqueueRequestsFromMapFunc(toSingleRequest), builder.WithPredicates(predicate.NewPredicateFuncs(backupSettingNames))).
		Complete(r)
}
