package database

import (
	"context"
	"errors"
	"fmt"
	"slices"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	databasev1 "github.com/cloudyfolks-io/bedrock/api/database/v1alpha1"
	networkv1 "github.com/cloudyfolks-io/bedrock/api/network/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/database/engine"
	"github.com/cloudyfolks-io/bedrock/internal/database/mysql"
)

// suspension says whether a database must not run, and who says so.
type suspension struct {
	stopped, byProject bool
}

// suspensionOf is the one place that decides it. spec.suspended stays as the
// user wrote it.
func suspensionOf(ctx context.Context, c client.Reader, db databasev1.Database) (suspension, error) {
	// The typed Namespace, so that the read is as new as the watch that asked for it.
	var ns corev1.Namespace
	if err := c.Get(ctx, client.ObjectKey{Name: db.Namespace}, &ns); client.IgnoreNotFound(err) != nil {
		return suspension{}, err
	}
	byProject := commonv1.Suspended(&ns)
	return suspension{stopped: db.Spec.Suspended || byProject, byProject: byProject}, nil
}

// halt stops what runs for a database. It works on the live objects, so that a
// database without a valid spec stops too. It reports an engine that still runs:
// nothing reaches it, because the gate and the proxy are stopped.
func (r *Reconciler) halt(ctx context.Context, db databasev1.Database) (bool, error) {
	err := errors.Join(r.scaleEndpoints(ctx, db, 0, true), r.suspendSchedule(ctx, db, true))
	primary, found, primaryErr := r.clusterOf(ctx, db)
	if primaryErr != nil || !found || !primary.GetDeletionTimestamp().IsZero() {
		return false, errors.Join(err, primaryErr)
	}
	if primary.GetAnnotations()[commonv1.AnnotationStoppedBySuspension] == "" {
		// The mark makes wake start the engine, so it is not set on a cluster
		// that a restore pauses or has left paused.
		held, heldErr := r.restoreHoldsPause(ctx, db, primary)
		if heldErr != nil {
			return false, errors.Join(err, heldErr)
		}
		if !held {
			if markErr := r.mark(ctx, db, `"true"`); markErr != nil {
				return false, errors.Join(err, markErr)
			}
		}
	}
	waits, waitErr := r.engineMustRun(ctx, db, primary)
	if waitErr != nil || waits {
		return waits, errors.Join(err, waitErr)
	}
	if !engineStopped(db.Spec.Engine, primary) {
		err = errors.Join(err, r.suspendEngine(ctx, db, true))
	}
	// CNPG keeps every pod until the cluster is healthy.
	return db.Spec.Engine == databasev1.DatabaseEnginePostgreSQL && !hibernated(primary), err
}

func hibernated(cluster *unstructured.Unstructured) bool {
	conditions, _, _ := unstructured.NestedSlice(cluster.Object, "status", "conditions")
	return slices.ContainsFunc(conditions, func(entry any) bool {
		condition, _ := entry.(map[string]any)
		return condition["type"] == "cnpg.io/hibernation" && condition["status"] == "True"
	})
}

// wake starts again what halt stopped. It does not wait for a spec that renders,
// because an upgrade of a stopped engine would then never get its backup.
func (r *Reconciler) wake(ctx context.Context, db databasev1.Database) error {
	primary, found, err := r.clusterOf(ctx, db)
	if err != nil || !found || primary.GetAnnotations()[commonv1.AnnotationStoppedBySuspension] == "" {
		return err
	}
	// A legacy proxy starts only with the approval of an administrator.
	proxy := !hasLegacyEndpoint(db)
	if proxy {
		if proxy, err = r.proxyAddressFree(ctx, db); err != nil {
			return err
		}
	}
	if err := errors.Join(r.scaleEndpoints(ctx, db, 1, proxy), r.suspendSchedule(ctx, db, false)); err != nil {
		return err
	}
	// The restore of MySQL pauses the cluster and unpauses it by itself.
	restoring, err := r.mysqlRestoreRuns(ctx, db)
	if err != nil {
		return err
	}
	if !restoring {
		if err := r.suspendEngine(ctx, db, false); err != nil {
			return err
		}
	}
	return r.mark(ctx, db, "null")
}

func (r *Reconciler) suspendEngine(ctx context.Context, db databasev1.Database, on bool) error {
	patch, err := EngineSuspendPatch(db.Spec.Engine, Name(db.UID), on)
	if err != nil {
		return err
	}
	return ApplyPatch(ctx, r.Client, patch)
}

func (r *Reconciler) mark(ctx context.Context, db databasev1.Database, value string) error {
	body := `{"metadata":{"annotations":{"` + commonv1.AnnotationStoppedBySuspension + `":` + value + `}}}`
	return r.mergePatch(ctx, primaryGVK(db.Spec.Engine), client.ObjectKey{Namespace: PlatformNamespace, Name: Name(db.UID)}, body)
}

func (r *Reconciler) mergePatch(ctx context.Context, gvk schema.GroupVersionKind, key client.ObjectKey, body string) error {
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(gvk)
	obj.SetNamespace(key.Namespace)
	obj.SetName(key.Name)
	return client.IgnoreNotFound(r.Client.Patch(ctx, obj, client.RawPatch(types.MergePatchType, []byte(body)), client.FieldOwner(databasev1.DatabaseFieldManager)))
}

func engineStopped(kind string, primary *unstructured.Unstructured) bool {
	switch kind {
	case databasev1.DatabaseEngineMySQL:
		paused, _, _ := unstructured.NestedBool(primary.Object, "spec", "pause")
		return paused
	case databasev1.DatabaseEngineValkey:
		replicas, found, _ := unstructured.NestedInt64(primary.Object, "spec", "replicas")
		return found && replicas == 0
	}
	return primary.GetAnnotations()["cnpg.io/hibernation"] == "on"
}

// engineMustRun holds back the pause of MySQL during a restore and until the
// group is healthy: a stop in the middle of the first setup or of an upgrade can
// need a manual repair. CNPG holds back the hibernation by itself.
func (r *Reconciler) engineMustRun(ctx context.Context, db databasev1.Database, primary *unstructured.Unstructured) (bool, error) {
	if db.Spec.Engine != databasev1.DatabaseEngineMySQL {
		return false, nil
	}
	restoring, err := r.mysqlRestoreRuns(ctx, db)
	if err != nil || restoring {
		return restoring, err
	}
	return !engineStopped(db.Spec.Engine, primary) && !mysql.Health(primary).Ready, nil
}

// restoreHoldsPause says whether the pause of the cluster belongs to a restore:
// one that runs, or one that failed and left the data half restored.
func (r *Reconciler) restoreHoldsPause(ctx context.Context, db databasev1.Database, primary *unstructured.Unstructured) (bool, error) {
	restore, err := r.mysqlRestoreOf(ctx, db)
	if restore == nil {
		return false, err
	}
	if !mysql.RestoreEnded(restore) {
		return true, nil
	}
	return !mysql.RestoreHealth(restore).Ready && engineStopped(db.Spec.Engine, primary), nil
}

func (r *Reconciler) mysqlRestoreRuns(ctx context.Context, db databasev1.Database) (bool, error) {
	restore, err := r.mysqlRestoreOf(ctx, db)
	return restore != nil && !mysql.RestoreEnded(restore), err
}

func (r *Reconciler) mysqlRestoreOf(ctx context.Context, db databasev1.Database) (*unstructured.Unstructured, error) {
	if db.Spec.Engine != databasev1.DatabaseEngineMySQL || db.Spec.Restore == nil {
		return nil, nil
	}
	restore := &unstructured.Unstructured{}
	restore.SetGroupVersionKind(mysql.RestoreGVK)
	err := r.Live.Get(ctx, client.ObjectKey{Namespace: PlatformNamespace, Name: mysql.RestoreName(Name(db.UID))}, restore)
	if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return restore, nil
}

func (r *Reconciler) scaleEndpoints(ctx context.Context, db databasev1.Database, replicas int64, proxy bool) error {
	err := r.scale(ctx, client.ObjectKey{Namespace: PlatformNamespace, Name: GateName(db.UID)}, replicas, nil)
	if !proxy {
		return err
	}
	return errors.Join(err, r.scale(ctx, client.ObjectKey{Namespace: db.Namespace, Name: EndpointName(db)}, replicas, &db))
}

// scale sets the replicas of a Deployment, when the owner controls it.
func (r *Reconciler) scale(ctx context.Context, key client.ObjectKey, replicas int64, owner *databasev1.Database) error {
	deployment := &unstructured.Unstructured{}
	deployment.SetGroupVersionKind(DeploymentGVK)
	if err := r.Live.Get(ctx, key, deployment); err != nil {
		return client.IgnoreNotFound(err)
	}
	have, found, _ := unstructured.NestedInt64(deployment.Object, "spec", "replicas")
	if found && have == replicas || owner != nil && !ownedByDatabase(deployment, *owner) {
		return nil
	}
	return r.mergePatch(ctx, DeploymentGVK, key, fmt.Sprintf(`{"spec":{"replicas":%d}}`, replicas))
}

func (r *Reconciler) suspendSchedule(ctx context.Context, db databasev1.Database, on bool) error {
	if db.Spec.Engine != databasev1.DatabaseEnginePostgreSQL {
		return nil
	}
	key := client.ObjectKey{Namespace: PlatformNamespace, Name: engine.Named(Name(db.UID), "daily")}
	schedule := &unstructured.Unstructured{}
	schedule.SetGroupVersionKind(ScheduledBackupGVK)
	err := r.Live.Get(ctx, key, schedule)
	if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
		return nil
	}
	if have, _, _ := unstructured.NestedBool(schedule.Object, "spec", "suspend"); err != nil || have == on {
		return err
	}
	return r.mergePatch(ctx, ScheduledBackupGVK, key, fmt.Sprintf(`{"spec":{"suspend":%t}}`, on))
}

// proxyAddressFree says whether the proxy can start: a stopped proxy has no pod,
// so Fabric can give its address away.
func (r *Reconciler) proxyAddressFree(ctx context.Context, db databasev1.Database) (bool, error) {
	name := db.Spec.SubnetRef
	if name == "" {
		name = "default"
	}
	address, found := proxyAddressOf(db, name)
	if !found {
		return true, nil
	}
	held, err := heldByAnotherPod(ctx, r.Live, db, networkv1.Subnet{ObjectMeta: metav1.ObjectMeta{Namespace: db.Namespace, Name: name}}, address)
	return !held, err
}
