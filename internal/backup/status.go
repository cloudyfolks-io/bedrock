package backup

import (
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	storagev1 "github.com/cloudyfolks-io/bedrock/api/storage/v1alpha1"
)

// Every backup that keep can hold stays listed, so a restore can name any of them.
const maxListedBackups = MaxKeep

type Summary struct {
	Phase     string
	Last      time.Time
	Completed []BackupInfo
}

func PhaseOf(veleroPhase string) string {
	switch veleroPhase {
	case phaseCompleted:
		return storagev1.BackupPhaseCompleted
	case "Failed", "PartiallyFailed", "FailedValidation":
		return storagev1.BackupPhaseFailed
	default:
		return storagev1.BackupPhaseInProgress
	}
}

func Summarize(infos []BackupInfo) Summary {
	if len(infos) == 0 {
		return Summary{Phase: storagev1.BackupPhasePending}
	}
	completed := completedNewestFirst(infos)
	summary := Summary{Phase: phaseOfNewest(infos), Completed: completed[:min(len(completed), maxListedBackups)]}
	if len(completed) > 0 {
		summary.Last = completed[0].Time
	}
	return summary
}

func phaseOfNewest(infos []BackupInfo) string {
	newest := infos[0]
	for _, info := range infos {
		if PhaseOf(info.Phase) == storagev1.BackupPhaseInProgress {
			return storagev1.BackupPhaseInProgress
		}
		if compareNewestFirst(info, newest) < 0 {
			newest = info
		}
	}
	return PhaseOf(newest.Phase)
}

func InfoOf(backup *unstructured.Unstructured, bytes int64) BackupInfo {
	phase, _, _ := unstructured.NestedString(backup.Object, "status", "phase")
	stamp, _, _ := unstructured.NestedString(backup.Object, "status", "completionTimestamp")
	completedAt, err := time.Parse(time.RFC3339, stamp)
	if err != nil {
		completedAt = backup.GetCreationTimestamp().Time
	}
	return BackupInfo{ID: backup.GetName(), Time: completedAt.UTC(), Phase: phase, Bytes: bytes}
}
