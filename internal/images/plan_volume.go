package images

import (
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
)

const snapshotFailureBackoff = 5 * time.Minute

func decideVolume(s Subject, w World) Plan {
	spec := s.Spec
	hash := SourceHash(spec)
	current := newestWithHash(ownedSnapshots(w.Snapshots, s.Owner.UID), hash)
	switch {
	case w.Cron != nil:
		return Plan{
			Delete:  []*unstructured.Unstructured{w.Cron.DeepCopy()},
			Result:  Result{Phase: computev1.ImagePhasePending, Reason: ReasonImportScheduled},
			Requeue: 2 * time.Second,
		}
	case s.Kind == KindClusterImage && spec.Source.Upload != nil:
		return failed(ReasonUploadNotSupported, "a cluster image cannot take an upload")
	case current != nil && SnapshotReady(current):
		return decideGolden(s, w, *current)
	case current != nil && SnapshotError(current) != "":
		return snapshotFailed(current)
	case current != nil:
		return pending(computev1.ImagePhaseImporting, ReasonSnapshotting, "", 10*time.Second)
	case spec.Source.VolumeRef != nil && w.SourceClaim == nil:
		message := fmt.Sprintf("claim %s not found in %s", spec.Source.VolumeRef.Name, s.Namespace)
		return pending(computev1.ImagePhasePending, ReasonVolumeNotFound, message, 30*time.Second)
	case w.DataVolume == nil && w.SourceInUse != "":
		return pending(computev1.ImagePhasePending, ReasonSourceInUse, w.SourceInUse, 30*time.Second)
	case w.DataVolume == nil:
		dv := ImportDataVolume(s, importSizeGi(spec, w.SourceClaim))
		if w.FullCopy {
			annotations := dv.GetAnnotations()
			annotations[annotationUsePopulator] = "false"
			dv.SetAnnotations(annotations)
		}
		return Plan{
			Apply:   []*unstructured.Unstructured{dv},
			Result:  Result{Phase: computev1.ImagePhasePending, Reason: ReasonImportScheduled},
			Requeue: 5 * time.Second,
		}
	case w.DataVolume.GetAnnotations()[AnnotationSourceHash] != hash || staleRegistryCA(s, w.DataVolume):
		return Plan{
			Delete:  []*unstructured.Unstructured{w.DataVolume.DeepCopy()},
			Result:  Result{Phase: computev1.ImagePhasePending, Reason: ReasonSourceChanged},
			Requeue: 2 * time.Second,
		}
	default:
		return decideImport(s, w)
	}
}

// staleRegistryCA tells that an unfinished import names the CA of the hosted
// registry when there is none, or the other way round. CDI takes no change of
// a DataVolume.
func staleRegistryCA(s Subject, dv *unstructured.Unstructured) bool {
	phase, _, _ := unstructured.NestedString(dv.Object, "status", "phase")
	return phase != "Succeeded" && (dv.GetAnnotations()[AnnotationRegistryCA] == "true") != s.RegistryCA
}

func decideImport(s Subject, w World) Plan {
	result := PhaseOfDataVolume(w.DataVolume)
	switch {
	case result.Reason == ReasonSnapshotting && w.ImportClaim == nil:
		return pending(computev1.ImagePhasePending, ReasonClaimNotFound, "the import claim is missing", 0)
	case result.Reason == ReasonSnapshotting:
		digest := DigestOfClaim(s.Spec, w.ImportClaim)
		return Plan{
			Apply:  []*unstructured.Unstructured{GoldenSnapshot(s, ImportName(s.Name), digest)},
			Result: result,
		}
	case result.Phase == computev1.ImagePhaseWaitingForUpload && w.PlatformHost == "":
		result.Reason = ReasonPlatformHostNotSet
	case result.Phase == computev1.ImagePhaseWaitingForUpload:
		result.UploadURL = UploadURL(w.PlatformHost)
	}
	return Plan{Result: result}
}

func decideGolden(s Subject, w World, current unstructured.Unstructured) Plan {
	owned := ownedSnapshots(w.Snapshots, s.Owner.UID)
	target := snapshotOf(findNamed(w.DataSources, s.Name))
	kept := retain(owned, current.GetName(), target, Keep(s.Spec))
	versions := versionsOf(kept, Keep(s.Spec), annotatedDigest)

	plan := Plan{Apply: versionDataSources(s, readyOnly(kept))}
	plan.Apply = append(plan.Apply, DataSource(s, s.Name, current.GetName()))
	reference := findNamed(owned, target)
	if reference == nil {
		reference = &current
	}
	stale, blocked := prune(s, w, owned, kept, reference)
	if w.DataVolume != nil {
		stale = append(stale, w.DataVolume.DeepCopy())
	}
	plan.Delete = stale
	if blocked {
		plan.Requeue = pruneRetry
	}

	if aliasReady(w.DataSources, s.Name) {
		plan.Result = Result{
			Phase:      computev1.ImagePhaseReady,
			Reason:     ReasonImported,
			Digest:     annotatedDigest(current),
			SizeBytes:  RestoreBytes(&current),
			DataSource: s.Name,
			Versions:   versions,
		}
		return plan
	}
	plan.Result = Result{Phase: computev1.ImagePhaseImporting, Reason: ReasonWaitingForDataSource, Versions: versions}
	return plan
}

func versionDataSources(s Subject, snapshots []unstructured.Unstructured) []*unstructured.Unstructured {
	objects := make([]*unstructured.Unstructured, 0, len(snapshots)+1)
	for _, snapshot := range snapshots {
		objects = append(objects, DataSource(s, snapshot.GetName(), snapshot.GetName()))
	}
	return objects
}

func newestWithHash(snapshots []unstructured.Unstructured, hash string) *unstructured.Unstructured {
	var newest *unstructured.Unstructured
	for i := range snapshots {
		candidate := &snapshots[i]
		if candidate.GetAnnotations()[AnnotationSourceHash] != hash {
			continue
		}
		if newest == nil || newer(candidate, newest) {
			newest = candidate
		}
	}
	return newest
}

func newer(a, b *unstructured.Unstructured) bool {
	timeA, timeB := a.GetCreationTimestamp().Time, b.GetCreationTimestamp().Time
	if timeA.Equal(timeB) {
		return a.GetName() > b.GetName()
	}
	return timeA.After(timeB)
}

func aliasReady(sources []unstructured.Unstructured, alias string) bool {
	for i := range sources {
		if sources[i].GetName() == alias {
			return conditionStatus(&sources[i], "Ready") == "True"
		}
	}
	return false
}

func importSizeGi(spec computev1.ImageSpec, source *corev1.PersistentVolumeClaim) int32 {
	if spec.Source.VolumeRef == nil || source == nil {
		return SizeGi(spec)
	}
	quantity := source.Spec.Resources.Requests[corev1.ResourceStorage]
	return max(spec.SizeGi, roundUpGi(quantity))
}

func roundUpGi(quantity resource.Quantity) int32 {
	const gi = int64(1) << 30
	return int32((quantity.Value() + gi - 1) / gi)
}

func ptrTime(t metav1.Time) *metav1.Time {
	return &t
}

func snapshotFailed(snapshot *unstructured.Unstructured) Plan {
	plan := failed(ReasonSnapshotFailed, SnapshotError(snapshot))
	plan.Requeue = snapshotFailureBackoff
	return plan
}

func failed(reason, message string) Plan {
	return Plan{Result: Result{Phase: computev1.ImagePhaseFailed, Reason: reason, Message: message}}
}

func pending(phase, reason, message string, requeue time.Duration) Plan {
	return Plan{Result: Result{Phase: phase, Reason: reason, Message: message}, Requeue: requeue}
}
