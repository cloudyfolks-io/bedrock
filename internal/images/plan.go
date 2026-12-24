package images

import (
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
)

type World struct {
	PlatformHost string
	Cron         *unstructured.Unstructured
	DataVolume   *unstructured.Unstructured
	ImportClaim  *corev1.PersistentVolumeClaim
	SourceClaim  *corev1.PersistentVolumeClaim
	Snapshots    []unstructured.Unstructured
	DataSources  []unstructured.Unstructured

	AllDataSources []unstructured.Unstructured
	DataVolumes    []unstructured.Unstructured
	Claims         []corev1.PersistentVolumeClaim
	Prev           computev1.ImageStatus

	// Encrypting is set while a volume type encrypts.
	Encrypting      bool
	SourceEncrypted bool
}

type Plan struct {
	Apply []*unstructured.Unstructured
	// Create holds objects that are made once. A refusal does not fail the image.
	Create  []*unstructured.Unstructured
	Delete  []*unstructured.Unstructured
	Result  Result
	Requeue time.Duration
}

func Decide(s Subject, w World, now time.Time) Plan {
	plan := decideByMode(s, w)
	copySources(s, w, &plan)
	plan.Result = keepPrevious(plan.Result, w.Prev)
	if plan.Requeue == 0 {
		plan.Requeue = requeueOf(plan.Result.Phase)
	}
	return plan
}

func keepPrevious(r Result, prev computev1.ImageStatus) Result {
	if r.DataSource == "" {
		r.DataSource, r.Digest, r.SizeBytes = prev.DataSource, prev.Digest, prev.SizeBytes
	}
	if r.Versions == nil {
		r.Versions = prev.Versions
	}
	return r
}

func requeueOf(phase string) time.Duration {
	switch phase {
	case computev1.ImagePhasePending, computev1.ImagePhaseImporting:
		return 10 * time.Second
	case computev1.ImagePhaseWaitingForUpload:
		return 30 * time.Second
	case computev1.ImagePhaseFailed:
		return time.Minute
	default:
		return 0
	}
}

func decideByMode(s Subject, w World) Plan {
	switch {
	case UsesCron(s.Spec) && s.Hosted:
		return refuseSchedule(w)
	case UsesCron(s.Spec):
		return decideCron(s, w)
	}
	return decideVolume(s, w)
}

// refuseSchedule: CDI polls a schedule from the namespace cdi, where neither
// the login that the hosted registry asks for nor its CA is.
func refuseSchedule(w World) Plan {
	plan := failed(ReasonScheduleNotSupported, "an image of the hosted registry cannot have a schedule")
	if w.Cron != nil {
		plan.Delete = []*unstructured.Unstructured{w.Cron.DeepCopy()}
	}
	return plan
}
