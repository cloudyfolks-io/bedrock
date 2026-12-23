package backup

import (
	"errors"
	"fmt"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	storagev1 "github.com/cloudyfolks-io/bedrock/api/storage/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/backup/schedule"
)

var (
	ErrTargetNotFound      = errors.New("target not found")
	ErrKeepInvalid         = errors.New("keep out of range")
	ErrScheduleTooFrequent = errors.New("schedule fires more than once per hour")
	ErrScheduleInvalid     = errors.New("schedule is not a 5-field cron expression")
)

func KeepOf(vmb storagev1.VirtualMachineBackup) int {
	if vmb.Spec.Keep == 0 {
		return DefaultKeep
	}
	return int(vmb.Spec.Keep)
}

func checkCommon(vmb storagev1.VirtualMachineBackup) error {
	if vmb.Spec.Target != "" && vmb.Spec.Target != LocationName {
		return fmt.Errorf("%w: %q", ErrTargetNotFound, vmb.Spec.Target)
	}
	if vmb.Spec.Keep < 0 || vmb.Spec.Keep > MaxKeep {
		return fmt.Errorf("%w: %d, allowed 1 to %d", ErrKeepInvalid, vmb.Spec.Keep, MaxKeep)
	}
	return nil
}

func checkSchedule(expr string, now time.Time) error {
	if err := schedule.Validate(expr); err != nil {
		return fmt.Errorf("%w: %v", ErrScheduleInvalid, err)
	}
	interval, err := schedule.MinInterval(expr, now)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrScheduleInvalid, err)
	}
	if interval < MinScheduleInterval {
		return fmt.Errorf("%w: %q fires every %s", ErrScheduleTooFrequent, expr, interval)
	}
	return nil
}

func ScheduleFor(vmb storagev1.VirtualMachineBackup, scope Scope, now time.Time) (*unstructured.Unstructured, error) {
	if err := checkCommon(vmb); err != nil {
		return nil, err
	}
	if err := checkSchedule(vmb.Spec.Schedule, now); err != nil {
		return nil, err
	}
	return withOwner(Schedule(scope, vmb.Name, vmb.Spec.VMRef, vmb.Spec.Schedule, ScheduleTTL), vmb, scope), nil
}

func OneShotFor(vmb storagev1.VirtualMachineBackup, scope Scope) (*unstructured.Unstructured, error) {
	if err := checkCommon(vmb); err != nil {
		return nil, err
	}
	return withOwner(Backup(scope, vmb.Name, vmb.Spec.VMRef, OneShotTTL), vmb, scope), nil
}

// WithoutClaimCheck marks the backups of a VM that mounts file shares. The
// backup leaves the claim of a share out, and the KubeVirt plugin of Velero
// refuses a VM with such a claim unless the backup is one for metadata. The
// label changes nothing else: the claims of the disks are still backed up.
func WithoutClaimCheck(obj *unstructured.Unstructured) *unstructured.Unstructured {
	marked := obj.DeepCopy()
	path := []string{"metadata", "labels"}
	if marked.GetKind() == "Schedule" {
		path = []string{"spec", "template", "metadata", "labels"}
	}
	labels, _, _ := unstructured.NestedMap(marked.Object, path...)
	if labels == nil {
		labels = map[string]any{}
	}
	labels[MetadataBackupLabel] = "true"
	// The path holds maps in every object that this package builds.
	_ = unstructured.SetNestedMap(marked.Object, labels, path...)
	return marked
}
