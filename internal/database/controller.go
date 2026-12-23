package database

import (
	"context"
	"errors"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	databasev1 "github.com/cloudyfolks-io/bedrock/api/database/v1alpha1"
)

const (
	gateRequeue     = 30 * time.Second
	deleteRequeue   = 5 * time.Second
	progressRequeue = 10 * time.Second
	readyRequeue    = time.Minute

	ConditionGateReady     = "GateReady"
	ConditionEndpointReady = "EndpointReady"
	ConditionBackupHealthy = "BackupHealthy"
)

type Gate struct{ Reason, Message string }

type Reconciler struct {
	Client   client.Client
	Live     client.Reader
	Images   []string
	Store    BackupStore
	Alloc    *Allocator
	Engine   EngineFactory
	Recorder record.EventRecorder
	Now      func() time.Time
}

func (r *Reconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var db databasev1.Database
	if err := r.Client.Get(ctx, req.NamespacedName, &db); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	suspend, err := suspensionOf(ctx, r.Client, db)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !db.DeletionTimestamp.IsZero() {
		// A finalizer of a user keeps the object, and the proxy runs on.
		var halted error
		if suspend.stopped {
			_, halted = r.halt(ctx, db)
		}
		result, err := r.finalize(ctx, db)
		return result, errors.Join(halted, err)
	}
	var engineRuns bool
	if suspend.stopped {
		if engineRuns, err = r.halt(ctx, db); err != nil {
			return ctrl.Result{}, errors.Join(err, r.reportStopFailure(ctx, db, suspend))
		}
	}
	if suspend.stopped && hasLegacyEndpoint(db) {
		gone, err := r.withdrawLegacyEndpoint(ctx, db)
		if err != nil || !gone {
			return ctrl.Result{RequeueAfter: deleteRequeue}, err
		}
	}
	var authorization *Refusal
	withdrawn := true
	if !suspend.stopped && hasLegacyEndpoint(db) {
		authorization, err = r.legacyEndpointAuthorization(ctx, db)
		if err != nil {
			return ctrl.Result{}, err
		}
		if authorization != nil {
			withdrawn, err = r.withdrawLegacyEndpoint(ctx, db)
			if err != nil {
				return ctrl.Result{}, err
			}
		}
	}
	cfg, err := LoadConfig(ctx, r.Client)
	if err != nil {
		return ctrl.Result{}, err
	}
	if authorization != nil {
		_, err := r.publish(ctx, cfg, &db, Observed{Refusal: authorization, Suspension: suspend, EngineRuns: engineRuns})
		if !withdrawn {
			return ctrl.Result{RequeueAfter: deleteRequeue}, err
		}
		return ctrl.Result{RequeueAfter: gateRequeue}, err
	}
	// After the authorization: a legacy database that waits for an approval
	// stays stopped.
	if !suspend.stopped {
		if err := r.wake(ctx, db); err != nil {
			return ctrl.Result{}, err
		}
	}
	project, inProject, err := ProjectOf(ctx, r.Client, db.Namespace)
	if err != nil {
		return ctrl.Result{}, err
	}
	gate, err := r.gate(ctx, cfg, db, inProject)
	if err != nil {
		return ctrl.Result{}, err
	}
	if gate != nil {
		observed := Observed{Refusal: &Refusal{Reason: gate.Reason, Message: gate.Message}, Suspension: suspend, EngineRuns: engineRuns}
		_, err := r.publish(ctx, cfg, &db, observed)
		return ctrl.Result{RequeueAfter: gateRequeue}, err
	}
	if err := EnsureFinalizer(ctx, r.Client, &db); err != nil {
		return ctrl.Result{}, err
	}
	observed, err := r.converge(ctx, cfg, project, &db, suspend.stopped)
	if err != nil {
		return ctrl.Result{}, err
	}
	// The objects of a database that is new and stopped exist only now.
	if suspend.stopped {
		if engineRuns, err = r.halt(ctx, db); err != nil {
			return ctrl.Result{}, errors.Join(err, r.reportStopFailure(ctx, db, suspend))
		}
	}
	observed.Suspension, observed.EngineRuns = suspend, engineRuns
	verdict, err := r.publish(ctx, cfg, &db, observed)
	if engineRuns {
		return ctrl.Result{RequeueAfter: progressRequeue}, err
	}
	return ctrl.Result{RequeueAfter: requeueFor(verdict)}, err
}

func (r *Reconciler) gate(ctx context.Context, cfg Config, db databasev1.Database, inProject bool) (*Gate, error) {
	switch {
	case !inProject:
		return &Gate{Reason: ReasonNotInProject, Message: "the namespace is not a project namespace"}, nil
	case !cfg.Enabled:
		return &Gate{Reason: ReasonDatabaseDisabled, Message: "the Setting " + keyEnabled + " is false"}, nil
	}
	available, err := engineAvailable(ctx, r.Client, db.Spec.Engine)
	if err != nil {
		return nil, err
	}
	if !available {
		return &Gate{Reason: ReasonEngineNotAvailable, Message: "the engine " + db.Spec.Engine + " has no running operator addon"}, nil
	}
	refusal, err := engineRulesRefusal(ctx, r.Client, db)
	if err != nil || refusal == nil {
		return nil, err
	}
	return &Gate{Reason: refusal.Reason, Message: refusal.Message}, nil
}

func (r *Reconciler) finalize(ctx context.Context, db databasev1.Database) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(&db, Finalizer) {
		return ctrl.Result{}, nil
	}
	gone, err := r.removeLegacyFrontend(ctx, db)
	if err != nil || !gone {
		return ctrl.Result{RequeueAfter: deleteRequeue}, err
	}
	gone, err = r.releaseLegacyVIP(ctx, db)
	if err != nil || !gone {
		return ctrl.Result{RequeueAfter: deleteRequeue}, err
	}
	cfg, err := LoadConfig(ctx, r.Client)
	if err != nil {
		return ctrl.Result{}, err
	}
	project, _, err := ProjectOf(ctx, r.Client, db.Namespace)
	if err != nil {
		return ctrl.Result{}, err
	}
	if err := EnsureTombstone(ctx, r.Client, db, project, cfg.RetentionAfterDelete, r.now()); err != nil {
		return ctrl.Result{}, fmt.Errorf("leave the tombstone: %w", err)
	}
	if err := EnsureTombstoneUsers(ctx, r.Client, db, project); err != nil {
		return ctrl.Result{}, fmt.Errorf("keep the system passwords: %w", err)
	}
	if err := DeleteProxySecret(ctx, r.Client, db); err != nil {
		return ctrl.Result{}, fmt.Errorf("delete the proxy certificate: %w", err)
	}
	gone, err = DeleteEngineObjects(ctx, r.Client, db)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("delete the engine objects: %w", err)
	}
	if !gone {
		return ctrl.Result{RequeueAfter: deleteRequeue}, nil
	}
	gone, err = RetireOrphanedEngineWorkloads(ctx, r.Client, db)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("retire the orphaned engine pods: %w", err)
	}
	if !gone {
		return ctrl.Result{RequeueAfter: deleteRequeue}, nil
	}
	return ctrl.Result{}, ReleaseFinalizer(ctx, r.Client, &db)
}

func (r *Reconciler) publish(ctx context.Context, cfg Config, db *databasev1.Database, observed Observed) (Verdict, error) {
	now := r.now()
	verdict := Phase(Observation{
		Suspended:        observed.Suspension.stopped,
		ProjectSuspended: observed.Suspension.byProject,
		EngineRuns:       observed.EngineRuns,
		Restoring:        db.Spec.Restore != nil,
		Bootstrapped:     observed.Bootstrapped,
		ReadyBefore:      db.Annotations[annotationReadyOnce] == "true",
		EngineReady:      observed.EngineReady,
		EngineReason:     observed.EngineReason,
		GateReady:        observed.GateReady,
		EndpointReady:    observed.EndpointReady,
		Refusal:          observed.Refusal,
		Upgrading:        observed.Upgrading,
		Age:              now.Sub(db.CreationTimestamp.Time),
		ProvisionTimeout: cfg.ProvisionTimeout,
	})
	if verdict.Phase == databasev1.DatabasePhaseReady && db.Annotations[annotationReadyOnce] != "true" {
		if err := markReadyOnce(ctx, r.Client, db); err != nil {
			return verdict, err
		}
	}
	backup := BackupHealth(BackupObservation{Enabled: db.Spec.Backup.Enabled, Age: now.Sub(db.CreationTimestamp.Time), Now: now, Status: observed.Backup})
	previous := db.Status.Phase
	err := r.writeStatus(ctx, *db, func(status *databasev1.DatabaseStatus) {
		status.Phase = verdict.Phase
		status.Instances = observed.Instances
		status.Backup = observed.Backup
		status.Stats = observed.Stats
		if observed.Image != "" {
			status.Image = observed.Image
		}
		if observed.Applied != nil {
			status.Applied = observed.Applied
		}
		if status.Applied != nil {
			status.Applied.Suspended = observed.Suspension.stopped && !observed.EngineRuns
		}
		if len(status.Addresses) > 0 {
			status.CredentialsSecret = AdminCopyName(*db)
		}
		for _, condition := range conditionsOf(observed, verdict, backup, db.Generation) {
			commonv1.SetCondition(&status.Conditions, condition)
		}
	})
	if err == nil && previous != verdict.Phase {
		r.emit(*db, verdict)
	}
	return verdict, err
}

func (r *Reconciler) reportStopFailure(ctx context.Context, db databasev1.Database, suspend suspension) error {
	reason := ReasonSuspended
	if suspend.byProject {
		reason = commonv1.ReasonProjectSuspended
	}
	return r.writeStatus(ctx, db, func(status *databasev1.DatabaseStatus) {
		commonv1.SetCondition(&status.Conditions, metav1.Condition{Type: commonv1.ConditionReady, Status: metav1.ConditionFalse, Reason: reason, Message: "the database cannot be stopped", ObservedGeneration: db.Generation})
	})
}

func markReadyOnce(ctx context.Context, c client.Client, db *databasev1.Database) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := c.Get(ctx, client.ObjectKeyFromObject(db), db); err != nil {
			return err
		}
		before := db.DeepCopy()
		if db.Annotations == nil {
			db.Annotations = map[string]string{}
		}
		db.Annotations[annotationReadyOnce] = "true"
		return c.Patch(ctx, db, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}), client.FieldOwner(databasev1.DatabaseFieldManager))
	})
}

func conditionsOf(observed Observed, verdict Verdict, backup BackupVerdict, generation int64) []metav1.Condition {
	truth := func(ok bool) metav1.ConditionStatus {
		if ok {
			return metav1.ConditionTrue
		}
		return metav1.ConditionFalse
	}
	reasoned := func(ok bool, yes, no, message string) (string, string) {
		if ok {
			return yes, message
		}
		return no, message
	}
	engineReason, engineMessage := reasoned(observed.EngineReady, "EngineHealthy", ReasonEngineWaiting, observed.EngineReason)
	if observed.EngineReady {
		engineMessage = "the engine is healthy"
	}
	gateReason, _ := reasoned(observed.GateReady, "GateRunning", ReasonGateWaiting, "")
	endpointReason, _ := reasoned(observed.EndpointReady, "EndpointRunning", ReasonProxyWaiting, "")
	backupStatus := truth(backup.Healthy)
	if backup.Unknown {
		backupStatus = metav1.ConditionUnknown
	}
	return []metav1.Condition{
		{Type: commonv1.ConditionReady, Status: truth(verdict.Phase == databasev1.DatabasePhaseReady), Reason: verdict.Reason, Message: verdict.Message, ObservedGeneration: generation},
		{Type: ConditionEngineReady, Status: truth(observed.EngineReady), Reason: engineReason, Message: engineMessage, ObservedGeneration: generation},
		{Type: ConditionGateReady, Status: truth(observed.GateReady), Reason: gateReason, Message: "the gate deployment of the database", ObservedGeneration: generation},
		{Type: ConditionEndpointReady, Status: truth(observed.EndpointReady), Reason: endpointReason, Message: "the proxy deployment and frontend of the database", ObservedGeneration: generation},
		{Type: ConditionBackupHealthy, Status: backupStatus, Reason: backup.Reason, Message: backup.Message, ObservedGeneration: generation},
	}
}

func (r *Reconciler) emit(db databasev1.Database, verdict Verdict) {
	if r.Recorder == nil {
		return
	}
	switch verdict.Phase {
	case databasev1.DatabasePhaseReady:
		r.Recorder.Event(&db, corev1.EventTypeNormal, databasev1.DatabasePhaseReady, verdict.Message)
	case databasev1.DatabasePhaseUnhealthy, databasev1.DatabasePhaseFailed:
		r.Recorder.Event(&db, corev1.EventTypeWarning, verdict.Phase, verdict.Reason+": "+verdict.Message)
	}
}

func (r *Reconciler) writeStatus(ctx context.Context, db databasev1.Database, change func(*databasev1.DatabaseStatus)) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var current databasev1.Database
		if err := r.Client.Get(ctx, client.ObjectKeyFromObject(&db), &current); err != nil {
			return client.IgnoreNotFound(err)
		}
		desired := current.DeepCopy()
		change(&desired.Status)
		desired.Status.ObservedGeneration = current.Generation
		if equality.Semantic.DeepEqual(current.Status, desired.Status) {
			return nil
		}
		return r.Client.Status().Update(ctx, desired, client.FieldOwner(databasev1.DatabaseFieldManager))
	})
}
