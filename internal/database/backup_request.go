package database

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	databasev1 "github.com/cloudyfolks-io/bedrock/api/database/v1alpha1"
)

const (
	ReasonBackupNotSupported   = "BackupNotSupported"
	ReasonInvalidBackupRequest = "InvalidBackupRequest"

	maxRequestSkew = 5 * time.Minute

	annotationBackupRequestedAt = "bedrock.cloudyfolks.io/requested-at"
)

type BackupRequestPlan struct {
	Status *databasev1.DatabaseBackupRequest
	Create string
}

func RequestedBackupName(name string, at time.Time) string {
	return name + "-req-" + strconv.FormatInt(at.Unix(), 10)
}

func previousBackupRequest(db databasev1.Database) *databasev1.DatabaseBackupRequest {
	if db.Status.Backup == nil {
		return nil
	}
	return db.Status.Backup.Request
}

func refusedRequest(at *metav1.Time, reason, message string) *databasev1.DatabaseBackupRequest {
	return &databasev1.DatabaseBackupRequest{At: at, Phase: databasev1.DatabaseBackupRequestRefused, Reason: reason, Message: message}
}

func backupRequestRefusal(db databasev1.Database, at *metav1.Time) *databasev1.DatabaseBackupRequest {
	switch {
	case db.Spec.Engine == databasev1.DatabaseEngineValkey:
		return refusedRequest(at, ReasonBackupNotSupported, "a Valkey database has no backups")
	case !db.Spec.Backup.Enabled:
		return refusedRequest(at, ReasonBackupsDisabled, "backups are off for this database: set backup.enabled to true")
	}
	return nil
}

func PlanBackupRequest(db databasev1.Database, backups []*unstructured.Unstructured, ready bool, now time.Time) BackupRequestPlan {
	previous := previousBackupRequest(db)
	raw := db.Annotations[databasev1.AnnotationBackupRequested]
	if raw == "" {
		return BackupRequestPlan{Status: previous}
	}
	parsed, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		var kept *metav1.Time
		if previous != nil {
			kept = previous.At
		}
		return BackupRequestPlan{Status: refusedRequest(kept, ReasonInvalidBackupRequest, fmt.Sprintf("the annotation %s must hold an RFC 3339 time", databasev1.AnnotationBackupRequested))}
	}
	at := metav1.NewTime(parsed.UTC())
	if at.Time.After(now.Add(maxRequestSkew)) {
		var kept *metav1.Time
		if previous != nil {
			kept = previous.At
		}
		return BackupRequestPlan{Status: refusedRequest(kept, ReasonBackupRequestInFuture, "the time of the annotation "+databasev1.AnnotationBackupRequested+" is more than 5 minutes ahead")}
	}
	if previous != nil && previous.At != nil {
		switch {
		case at.Time.Before(previous.At.Time):
			return BackupRequestPlan{Status: previous}
		case at.Time.Equal(previous.At.Time):
			return continueRequest(db, *previous, backups, ready)
		}
	}
	if refusal := backupRequestRefusal(db, &at); refusal != nil {
		return BackupRequestPlan{Status: refusal}
	}
	if unfinishedRequestedBackup(db, backups) {
		return BackupRequestPlan{Status: refusedRequest(&at, ReasonBackupInProgress, "an earlier requested backup is not finished")}
	}
	name := RequestedBackupName(Name(db.UID), at.Time)
	plan := BackupRequestPlan{Status: &databasev1.DatabaseBackupRequest{At: &at, Phase: databasev1.DatabaseBackupRequestPending, BackupID: name}}
	if ready {
		plan.Create = name
	}
	return plan
}

func unfinishedRequestedBackup(db databasev1.Database, backups []*unstructured.Unstructured) bool {
	state := BackupStateOf(db.Spec.Engine)
	prefix := Name(db.UID) + "-req-"
	for _, backup := range backups {
		if !strings.HasPrefix(backup.GetName(), prefix) {
			continue
		}
		if completed, failed := state(backup); completed == nil && !failed {
			return true
		}
	}
	return false
}

func continueRequest(db databasev1.Database, previous databasev1.DatabaseBackupRequest, backups []*unstructured.Unstructured, ready bool) BackupRequestPlan {
	switch previous.Phase {
	case databasev1.DatabaseBackupRequestPending:
		plan := BackupRequestPlan{Status: &previous}
		if ready {
			plan.Create = previous.BackupID
		}
		return plan
	case databasev1.DatabaseBackupRequestRunning:
		return BackupRequestPlan{Status: followBackup(db, previous, backups)}
	}
	return BackupRequestPlan{Status: &previous}
}

func followBackup(db databasev1.Database, request databasev1.DatabaseBackupRequest, backups []*unstructured.Unstructured) *databasev1.DatabaseBackupRequest {
	state := BackupStateOf(db.Spec.Engine)
	for _, backup := range backups {
		if backup.GetName() != request.BackupID {
			continue
		}
		completed, failed := state(backup)
		switch {
		case failed:
			request.Phase = databasev1.DatabaseBackupRequestFailed
		case completed != nil:
			request.Phase = databasev1.DatabaseBackupRequestCompleted
		}
	}
	return &request
}
