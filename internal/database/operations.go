package database

import (
	"fmt"
	"slices"
	"strconv"
	"time"

	databasev1 "github.com/cloudyfolks-io/bedrock/api/database/v1alpha1"
)

type Step string

const (
	StepResize       Step = "Resize"
	StepGrowStorage  Step = "GrowStorage"
	StepUpgrade      Step = "Upgrade"
	StepRefreshImage Step = "RefreshImage"
	StepRestart      Step = "Restart"
	StepSuspend      Step = "Suspend"
	StepResume       Step = "Resume"
)

type UpgradeFacts struct {
	Targets      []string
	LatestBackup *time.Time
	PreRequested bool
	PreFailedAt  *time.Time
	MaxAge       time.Duration
	Now          time.Time
}

type OperationFacts struct {
	Class            databasev1.DatabaseClassSpec
	ExpansionAllowed bool
	Upgrade          UpgradeFacts
}

type Result struct {
	Steps         []Step
	Refusal       *Refusal
	Hold          *Refusal
	RequestBackup bool
	RestartToken  string
}

func Plan(applied databasev1.DatabaseApplied, spec databasev1.DatabaseSpec, facts OperationFacts, annotations map[string]string) Result {
	if refusal := resizeRefusal(applied, spec, facts); refusal != nil {
		return Result{Refusal: refusal}
	}
	if refusal := upgradeRefusal(applied, spec, facts.Upgrade); refusal != nil {
		return Result{Refusal: refusal}
	}
	plan := Result{Steps: resizeSteps(applied, spec)}
	plan = withUpgrade(plan, applied, spec, facts.Upgrade)
	plan.Steps = append(plan.Steps, restartSteps(applied, annotations)...)
	plan.RestartToken = annotations[databasev1.AnnotationRestart]
	plan.Steps = append(plan.Steps, suspendSteps(applied, spec)...)
	return plan
}

func resizeRefusal(applied databasev1.DatabaseApplied, spec databasev1.DatabaseSpec, facts OperationFacts) *Refusal {
	classChanged := spec.Class != applied.Class
	grows := spec.StorageGi > applied.StorageGi
	if (classChanged || grows) && (spec.StorageGi < facts.Class.MinStorageGi || spec.StorageGi > facts.Class.MaxStorageGi) {
		return &Refusal{Reason: ReasonStorageOutOfRange, Message: fmt.Sprintf("storageGi must be from %d to %d for the class %s", facts.Class.MinStorageGi, facts.Class.MaxStorageGi, spec.Class)}
	}
	if grows && !facts.ExpansionAllowed {
		return &Refusal{Reason: ReasonExpansionNotSupported, Message: "the storage class does not allow volume expansion"}
	}
	return nil
}

func upgradeRefusal(applied databasev1.DatabaseApplied, spec databasev1.DatabaseSpec, facts UpgradeFacts) *Refusal {
	switch {
	case spec.Version == applied.Version:
		return nil
	case !slices.Contains(facts.Targets, spec.Version):
		return &Refusal{Reason: ReasonVersionNotAllowed, Message: "version " + spec.Version + " is not an enabled upgrade target of version " + applied.Version}
	case spec.Engine != databasev1.DatabaseEngineValkey && !spec.Backup.Enabled:
		return &Refusal{Reason: ReasonBackupsDisabled, Message: "enable backups to upgrade: an upgrade needs a backup that is younger than " + facts.MaxAge.String()}
	}
	return nil
}

func resizeSteps(applied databasev1.DatabaseApplied, spec databasev1.DatabaseSpec) []Step {
	var steps []Step
	if spec.Class != applied.Class {
		steps = append(steps, StepResize)
	}
	if spec.StorageGi > applied.StorageGi {
		steps = append(steps, StepGrowStorage)
	}
	return steps
}

func backupIsFresh(facts UpgradeFacts) bool {
	return facts.LatestBackup != nil && facts.Now.Sub(*facts.LatestBackup) <= facts.MaxAge
}

func withUpgrade(plan Result, applied databasev1.DatabaseApplied, spec databasev1.DatabaseSpec, facts UpgradeFacts) Result {
	switch {
	case spec.Version == applied.Version:
		return plan
	case spec.Engine == databasev1.DatabaseEngineValkey, backupIsFresh(facts):
		plan.Steps = append(plan.Steps, StepUpgrade)
	case facts.PreRequested:
		plan.Hold = &Refusal{Reason: ReasonBackupRequired, Message: "a backup younger than " + facts.MaxAge.String() + " must exist before the upgrade"}
	case facts.PreFailedAt != nil && facts.Now.Sub(*facts.PreFailedAt) < preBackupRetryAfter:
		plan.Hold = &Refusal{Reason: ReasonUpgradeBackupFailed, Message: "the backup before the upgrade failed; the next try starts " + facts.PreFailedAt.Add(preBackupRetryAfter).UTC().Format(time.RFC3339)}
	default:
		plan.Hold = &Refusal{Reason: ReasonBackupRequired, Message: "a backup younger than " + facts.MaxAge.String() + " must exist before the upgrade"}
		plan.RequestBackup = true
	}
	return plan
}

func restartSteps(applied databasev1.DatabaseApplied, annotations map[string]string) []Step {
	token := annotations[databasev1.AnnotationRestart]
	if token == "" || token == applied.RestartToken {
		return nil
	}
	if refresh, _ := strconv.ParseBool(annotations[databasev1.AnnotationRefreshImage]); refresh {
		return []Step{StepRefreshImage, StepRestart}
	}
	return []Step{StepRestart}
}

func suspendSteps(applied databasev1.DatabaseApplied, spec databasev1.DatabaseSpec) []Step {
	switch {
	case spec.Suspended && !applied.Suspended:
		return []Step{StepSuspend}
	case !spec.Suspended && applied.Suspended:
		return []Step{StepResume}
	}
	return nil
}

func ImageToApply(statusImage, appliedVersion, wantedVersion, catalogImage string, refresh bool) string {
	if statusImage == "" || refresh || wantedVersion != appliedVersion {
		return catalogImage
	}
	return statusImage
}

func PreUpgradeBackupName(uid string, now time.Time) string {
	return uid + "-pre-" + strconv.FormatInt(now.Unix(), 10)
}
