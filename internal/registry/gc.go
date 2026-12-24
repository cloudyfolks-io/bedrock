package registry

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/backup/schedule"
	"github.com/cloudyfolks-io/bedrock/internal/registry/inventory"
	"github.com/cloudyfolks-io/bedrock/internal/release"
	"github.com/cloudyfolks-io/bedrock/internal/settings"
	"github.com/cloudyfolks-io/bedrock/internal/ssa"
)

// Distribution removes blobs safely only while it takes no write. A collection
// blocks writes at the gate, turns the hosted registry read-only, runs the
// collector as a Job and undoes all of it. The ConfigMap of the state, the Job
// and the Deployment say how far it is, so a restarted operator goes on.

const (
	ConditionGarbageCollection = "GarbageCollection"
	// AnnotationCollect on the Addon starts a collection, once for each value.
	AnnotationCollect = "bedrock.cloudyfolks.io/run-garbage-collection"
	// AnnotationReadOnly marks the registry pods that take no write.
	AnnotationReadOnly = "bedrock.cloudyfolks.io/registry-read-only"
	gcScheduleSetting  = "registry.gc-schedule"
	scheduleNever      = "never"

	collectorName = "registry-gc"
	// Another manager than that of the workloads: its apply adds the read-only
	// fields, an empty one removes them, and no other apply touches them.
	collectorManager = "bedrock-registry-gc"
	readOnlyEnv      = "REGISTRY_STORAGE_MAINTENANCE_READONLY"
	readOnlyValue    = "{enabled: true}"

	phaseIdle       = ""
	phaseDraining   = "Draining"
	phaseCollecting = "Collecting"
	phaseRestoring  = "Restoring"
	reasonIdle      = "Idle"
	reasonFailed    = "Failed"

	// How long the registry has to roll out before a collection gives up, and
	// before writes come back without the roll.
	rolloutDeadline   = 10 * time.Minute
	collectorDeadline = time.Hour
)

// collection is what the state keeps of the garbage collection.
type collection struct {
	Phase string    `json:"phase,omitempty"`
	Since time.Time `json:"since,omitzero"`
	// Run names the collection: the value of the annotation, or its time.
	Run string `json:"run,omitempty"`
	// Request is the last value of the annotation that was taken.
	Request string `json:"request,omitempty"`
	// Checked is when the Schedule was last served, or first seen.
	Checked  time.Time `json:"checked,omitzero"`
	Schedule string    `json:"schedule,omitempty"`
	// Blobs and Bytes are what the bucket held before the collector ran.
	Blobs   int    `json:"blobs,omitempty"`
	Bytes   int64  `json:"bytes,omitempty"`
	Failure string `json:"failure,omitempty"`
	Result  string `json:"result,omitempty"`
	// Collected is when the last collector that succeeded started. An older
	// link without a manifest points at nothing.
	Collected time.Time `json:"collected,omitzero"`
}

func (s collection) condition(generation int64) metav1.Condition {
	condition := metav1.Condition{Type: ConditionGarbageCollection, Status: metav1.ConditionFalse, Reason: s.Phase, ObservedGeneration: generation}
	switch s.Phase {
	case phaseDraining:
		condition.Message = "run " + s.Run + ": pushes are refused; the registry turns read-only"
	case phaseCollecting:
		condition.Message = "run " + s.Run + ": pushes are refused; the collector runs"
	case phaseRestoring:
		condition.Message = "run " + s.Run + ": pushes are refused; the registry takes writes again soon"
	default:
		if s.Failure != "" {
			condition.Reason, condition.Message = reasonFailed, "run "+s.Run+": "+s.Failure
			return condition
		}
		condition.Status, condition.Reason = metav1.ConditionTrue, reasonIdle
		condition.Message = cmp.Or(s.Result, "no garbage collection has run")
	}
	return condition
}

func readCollection(ctx context.Context, c client.Reader) (collection, error) {
	var stored corev1.ConfigMap
	var state collection
	if err := c.Get(ctx, client.ObjectKey{Namespace: Namespace, Name: StateConfigMap}, &stored); err != nil {
		return state, client.IgnoreNotFound(err)
	}
	if raw := stored.Data[collectionKey]; raw != "" {
		if err := json.Unmarshal([]byte(raw), &state); err != nil {
			return state, fmt.Errorf("read the garbage collection from %s: %w", StateConfigMap, err)
		}
	}
	return state, nil
}

// dropFailure makes a failure the result of the last run.
func (s *collection) dropFailure() {
	if s.Failure != "" {
		s.Result, s.Failure = "run "+s.Run+": "+s.Failure, ""
	}
}

// save writes the state and whether writes are blocked in one patch.
func (r *PlatformReconciler) save(ctx context.Context, state collection) error {
	raw, err := json.Marshal(state)
	if err != nil {
		return err
	}
	var writes any
	if state.Phase != phaseIdle {
		writes = writesBlocked
	}
	return mergeState(ctx, r.Client, map[string]any{collectionKey: string(raw), writesKey: writes})
}

func (r *PlatformReconciler) reader() client.Reader {
	return cmp.Or[client.Reader](r.State, r.Client)
}

func (r *PlatformReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// collect takes the garbage collection one step on. It returns the state and
// when to look again.
func (r *PlatformReconciler) collect(ctx context.Context, addon platformv1.Addon, off bool) (collection, time.Duration, error) {
	state, err := readCollection(ctx, r.reader())
	if err != nil {
		return state, 0, err
	}
	switch state.Phase {
	case phaseIdle:
		if off {
			// No new run can clear a failure while the add-on is off.
			if state.Failure == "" {
				return state, steadyRequeue, nil
			}
			state.dropFailure()
			return state, steadyRequeue, client.IgnoreNotFound(r.save(ctx, state))
		}
		return r.start(ctx, addon, state)
	case phaseDraining:
		return r.drain(ctx, state, off)
	case phaseCollecting:
		return r.runCollector(ctx, state, off)
	}
	return r.restore(ctx, state, off)
}

// start begins a collection that the annotation or the schedule asks for, when
// there is something to remove.
func (r *PlatformReconciler) start(ctx context.Context, addon platformv1.Addon, state collection) (collection, time.Duration, error) {
	values, err := settings.Effective(ctx, r.Client)
	if err != nil {
		return state, 0, err
	}
	now := r.now().UTC().Truncate(time.Second)
	request := addon.Annotations[AnnotationCollect]
	asked := request != "" && request != state.Request
	next := steadyRequeue
	expr := values[gcScheduleSetting]
	// A new installation and a new schedule wait for their first time.
	if expr != state.Schedule || expr != scheduleNever && state.Checked.IsZero() {
		state.Schedule, state.Checked = expr, now
		// The state does not exist before the workloads do. An error here
		// would keep them from being made.
		if err := r.save(ctx, state); apierrors.IsNotFound(err) {
			return collection{}, pendingRequeue, nil
		} else if err != nil {
			return state, 0, err
		}
	}
	if expr != scheduleNever {
		due, err := schedule.Next(expr, state.Checked)
		switch {
		case err != nil:
			logf.FromContext(ctx).Error(err, "read the Setting "+gcScheduleSetting)
		// A schedule that never fires has the zero time as its next one.
		case due.IsZero():
		case !due.After(now):
			asked = true
		case !asked:
			return state, max(min(due.Sub(now), next), time.Second), nil
		}
	}
	if !asked {
		return state, next, nil
	}
	ready, bucket, err := r.collectable(ctx)
	if err != nil || !ready {
		return state, pendingRequeue, err
	}
	count, _, err := (&inventory.Scanner{}).Unreferenced(ctx, bucket)
	if err != nil {
		logf.FromContext(ctx).Error(err, "look for blobs to remove")
		return state, retryRequeue, nil
	}
	run := now.Format(time.RFC3339)
	if request != "" && request != state.Request {
		run, state.Request = request, request
	}
	state.Run, state.Checked, state.Failure, state.Result = run, now, "", ""
	if count == 0 {
		state.Result = "run " + run + " found nothing to remove"
		return state, next, client.IgnoreNotFound(r.save(ctx, state))
	}
	state.Phase, state.Since = phaseDraining, now
	return state, time.Second, client.IgnoreNotFound(r.save(ctx, state))
}

// collectable says whether a collection can start: during an upgrade the
// workloads stay as they are, and a registry that does not run cannot turn
// read-only.
func (r *PlatformReconciler) collectable(ctx context.Context) (bool, inventory.Bucket, error) {
	var cluster platformv1.Cluster
	if err := r.Client.Get(ctx, client.ObjectKey{Name: platformv1.ClusterName}, &cluster); err != nil {
		return false, inventory.Bucket{}, client.IgnoreNotFound(err)
	}
	if !release.Settled(cluster, r.Release) {
		return false, inventory.Bucket{}, nil
	}
	if _, ready, err := r.hosted(ctx); err != nil || !ready {
		return false, inventory.Bucket{}, err
	}
	bucket, found, err := hostedStore(ctx, r.Client, r.S3, r.Endpoint)
	return found, bucket, err
}

// hosted says whether the Deployment of the hosted registry exists, and
// whether it has rolled out.
func (r *PlatformReconciler) hosted(ctx context.Context) (live *unstructured.Unstructured, rolled bool, err error) {
	live = &unstructured.Unstructured{}
	live.SetGroupVersionKind(appsv1.SchemeGroupVersion.WithKind("Deployment"))
	err = r.reader().Get(ctx, client.ObjectKey{Namespace: Namespace, Name: "registry"}, live)
	if apierrors.IsNotFound(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return live, release.DefaultGate(live).Ready, nil
}

// readOnlyPatch adds what makes the hosted registry read-only. Without a run
// it holds no field, so applying it removes them.
func readOnlyPatch(run string) *unstructured.Unstructured {
	patch := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1", "kind": "Deployment",
		"metadata": map[string]any{"namespace": Namespace, "name": "registry"},
	}}
	if run != "" {
		patch.Object["spec"] = map[string]any{"template": map[string]any{
			"metadata": map[string]any{"annotations": map[string]any{AnnotationReadOnly: run}},
			"spec": map[string]any{"containers": []any{map[string]any{
				"name": "registry",
				"env":  []any{map[string]any{"name": readOnlyEnv, "value": readOnlyValue}},
			}}},
		}}
	}
	return patch
}

func (r *PlatformReconciler) setReadOnly(ctx context.Context, run string) error {
	live, _, err := r.hosted(ctx)
	if err != nil || live == nil {
		return err
	}
	return ssa.Apply(ctx, r.Client, readOnlyPatch(run), collectorManager)
}

func (r *PlatformReconciler) podsOf(ctx context.Context, app string) ([]corev1.Pod, error) {
	var pods corev1.PodList
	err := r.reader().List(ctx, &pods, client.InNamespace(Namespace), client.MatchingLabels{"app": app})
	return pods.Items, err
}

// isReadOnly says that no registry pod takes writes any more. The status of a
// Deployment does not count a pod that terminates, and that one still writes.
func (r *PlatformReconciler) isReadOnly(ctx context.Context, run string) (bool, error) {
	live, rolled, err := r.hosted(ctx)
	if err != nil || !rolled {
		return false, err
	}
	marked, _, _ := unstructured.NestedString(live.Object, "spec", "template", "metadata", "annotations", AnnotationReadOnly)
	if marked != run {
		return false, nil
	}
	pods, err := r.podsOf(ctx, "registry")
	if err != nil {
		return false, err
	}
	for _, pod := range pods {
		if pod.Status.Phase != corev1.PodSucceeded && pod.Status.Phase != corev1.PodFailed && pod.Annotations[AnnotationReadOnly] != run {
			return false, nil
		}
	}
	return true, nil
}

func (r *PlatformReconciler) toRestoring(ctx context.Context, state collection, failure string) (collection, time.Duration, error) {
	state.Phase, state.Since, state.Failure = phaseRestoring, r.now().UTC().Truncate(time.Second), failure
	return state, time.Second, r.save(ctx, state)
}

func (r *PlatformReconciler) drain(ctx context.Context, state collection, off bool) (collection, time.Duration, error) {
	if off {
		return r.toRestoring(ctx, state, "the add-on was turned off")
	}
	if err := r.setReadOnly(ctx, state.Run); err != nil {
		return state, 0, err
	}
	late := r.now().Sub(state.Since) > rolloutDeadline
	ready, err := r.isReadOnly(ctx, state.Run)
	if err != nil {
		return state, 0, err
	}
	if !ready {
		if late {
			return r.toRestoring(ctx, state, "the registry did not turn read-only within "+rolloutDeadline.String())
		}
		return state, pendingRequeue, nil
	}
	// No purge runs from here until the state says that the collector does.
	if r.Exclusive != nil {
		if !r.Exclusive.TryLock() {
			if late {
				return r.toRestoring(ctx, state, "deletions of registries ran for "+rolloutDeadline.String())
			}
			return state, pendingRequeue, nil
		}
		defer r.Exclusive.Unlock()
	}
	bucket, found, err := hostedStore(ctx, r.Client, r.S3, r.Endpoint)
	if err != nil {
		return state, 0, err
	}
	var blobs map[string]int64
	if found {
		blobs, err = bucket.Blobs(ctx)
	}
	if !found || err != nil {
		if late {
			return r.toRestoring(ctx, state, "the object store did not answer")
		}
		return state, pendingRequeue, nil
	}
	state.Phase, state.Since = phaseCollecting, r.now().UTC().Truncate(time.Second)
	state.Blobs, state.Bytes = len(blobs), total(blobs)
	if err := r.save(ctx, state); err != nil {
		return state, 0, err
	}
	return state, pendingRequeue, client.IgnoreAlreadyExists(r.Client.Create(ctx, collectorJob(r.Image)))
}

func total(blobs map[string]int64) int64 {
	var sum int64
	for _, size := range blobs {
		sum += size
	}
	return sum
}

// collectorJob runs the collector on the configuration of the registry. It
// never deletes untagged manifests: a seeded image can have no tag.
func collectorJob(image string) *batchv1.Job {
	secret := func(variable, name, key string) corev1.EnvVar {
		return corev1.EnvVar{Name: variable, ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: name}, Key: key,
		}}}
	}
	yes, no, user, backoff, deadline := true, false, int64(10000), int32(1), int64(collectorDeadline/time.Second)
	labels := map[string]string{"app": collectorName}
	return &batchv1.Job{
		TypeMeta:   metav1.TypeMeta{APIVersion: "batch/v1", Kind: "Job"},
		ObjectMeta: metav1.ObjectMeta{Namespace: Namespace, Name: collectorName, Labels: labels},
		Spec: batchv1.JobSpec{
			BackoffLimit: &backoff, ActiveDeadlineSeconds: &deadline,
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					RestartPolicy:                corev1.RestartPolicyNever,
					AutomountServiceAccountToken: &no,
					SecurityContext: &corev1.PodSecurityContext{RunAsNonRoot: &yes, RunAsUser: &user, RunAsGroup: &user,
						SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}},
					Containers: []corev1.Container{{
						Name: "collector", Image: image,
						Command: []string{"registry"},
						Args:    []string{"garbage-collect", "--quiet", "/etc/registry/config/config.yml"},
						Env: []corev1.EnvVar{
							{Name: "OTEL_TRACES_EXPORTER", Value: "none"},
							secret(StoreAccessKey, StoreIdentity, StoreAccessKey),
							secret(StoreSecretKey, StoreIdentity, StoreSecretKey),
						},
						SecurityContext: &corev1.SecurityContext{AllowPrivilegeEscalation: &no, ReadOnlyRootFilesystem: &yes,
							Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}}},
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m"), corev1.ResourceMemory: resource.MustParse("128Mi")},
							Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1Gi")},
						},
						VolumeMounts: []corev1.VolumeMount{{Name: "config", MountPath: "/etc/registry/config", ReadOnly: true}},
					}},
					Volumes: []corev1.Volume{{Name: "config", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
						LocalObjectReference: corev1.LocalObjectReference{Name: "registry"},
					}}}},
				},
			},
		},
	}
}

func (r *PlatformReconciler) job(ctx context.Context) (*batchv1.Job, error) {
	var job batchv1.Job
	err := r.reader().Get(ctx, client.ObjectKey{Namespace: Namespace, Name: collectorName}, &job)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	return &job, err
}

func (r *PlatformReconciler) runCollector(ctx context.Context, state collection, off bool) (collection, time.Duration, error) {
	if !off {
		if err := r.setReadOnly(ctx, state.Run); err != nil {
			return state, 0, err
		}
	}
	job, err := r.job(ctx)
	if err != nil {
		return state, 0, err
	}
	if job == nil {
		pods, err := r.podsOf(ctx, collectorName)
		if err != nil || len(pods) > 0 {
			return state, pendingRequeue, err
		}
		if off {
			return r.toRestoring(ctx, state, "the add-on was turned off")
		}
		return state, pendingRequeue, client.IgnoreAlreadyExists(r.Client.Create(ctx, collectorJob(r.Image)))
	}
	for _, condition := range job.Status.Conditions {
		if condition.Status != corev1.ConditionTrue {
			continue
		}
		switch condition.Type {
		case batchv1.JobComplete:
			state.Collected = state.Since
			return r.toRestoring(ctx, state, "")
		case batchv1.JobFailed:
			return r.toRestoring(ctx, state, "the collector failed: "+condition.Reason+" "+condition.Message)
		}
	}
	return state, pendingRequeue, nil
}

// restore gives writes back. That happens only when no pod of the Job exists:
// a collector that still runs would remove what a new push stores. A pod on a
// dead host keeps them blocked until the host is fenced or removed.
func (r *PlatformReconciler) restore(ctx context.Context, state collection, off bool) (collection, time.Duration, error) {
	job, err := r.job(ctx)
	if err != nil {
		return state, 0, err
	}
	if job != nil {
		err := r.Client.Delete(ctx, job, client.PropagationPolicy(metav1.DeletePropagationBackground))
		return state, time.Second, client.IgnoreNotFound(err)
	}
	pods, err := r.podsOf(ctx, collectorName)
	if err != nil || len(pods) > 0 {
		return state, pendingRequeue, err
	}
	if !off {
		if err := r.setReadOnly(ctx, ""); err != nil {
			return state, 0, err
		}
		_, rolled, err := r.hosted(ctx)
		if err != nil {
			return state, 0, err
		}
		if !rolled && r.now().Sub(state.Since) <= rolloutDeadline {
			return state, pendingRequeue, nil
		}
	}
	ended := "run " + state.Run + " ended"
	bucket, found, err := hostedStore(ctx, r.Client, r.S3, r.Endpoint)
	if err != nil {
		return state, 0, err
	}
	if found {
		// Writes come back even when the store does not answer: only the
		// numbers are lost.
		if blobs, err := bucket.Blobs(ctx); err != nil {
			logf.FromContext(ctx).Error(err, "count the blobs after the garbage collection")
		} else {
			ended = fmt.Sprintf("run %s freed %d blobs of %d bytes", state.Run, state.Blobs-len(blobs), state.Bytes-total(blobs))
			if r.Collected != nil {
				r.Collected(blobs)
			}
		}
	}
	if state.Failure == "" {
		state.Result = ended
	}
	if off {
		state.dropFailure()
	}
	state.Phase, state.Since, state.Blobs, state.Bytes = phaseIdle, time.Time{}, 0, 0
	return state, time.Second, r.save(ctx, state)
}
