package registry

import (
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/addons"
	"github.com/cloudyfolks-io/bedrock/internal/objectstorage/s3"
	"github.com/cloudyfolks-io/bedrock/internal/registry/inventory"
	"github.com/cloudyfolks-io/bedrock/internal/registry/inventory/inventorytest"
	"github.com/cloudyfolks-io/bedrock/internal/ssa"
)

var collectionStart = time.Date(2026, 12, 23, 1, 0, 0, 0, time.UTC)

type collecting struct {
	t       *testing.T
	cluster client.Client
	bucket  *inventorytest.Bucket
	now     time.Time
	lock    sync.RWMutex
	pruned  []map[string]int64
}

func newCollecting(t *testing.T, objects ...client.Object) *collecting {
	t.Helper()
	cluster := &platformv1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: platformv1.ClusterName}, Status: platformv1.ClusterStatus{Version: "v1.0.0"}}
	base := []client.Object{addon(true), setting(hostSetting, "registry.example.com"), cluster, storeSecret(),
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: Namespace, Name: StateConfigMap}},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: Namespace}},
	}
	c := &collecting{t: t, cluster: fakeCluster(t, nil, append(base, objects...)...), bucket: inventorytest.New(t), now: collectionStart}
	// The workloads ran before the first collection. They are applied, so that
	// an apply of another manager keeps what is theirs.
	if err := ssa.Apply(t.Context(), c.cluster, hostedDeployment(t), fieldManager); err != nil {
		t.Fatal(err)
	}
	c.rolledOut()
	c.step()
	return c
}

// hostedDeployment is the Deployment as the render makes it. The fake API
// server cannot apply the other workloads; the test with a real one does.
func hostedDeployment(t *testing.T) *appsv1.Deployment {
	t.Helper()
	objects, err := templates()
	if err != nil {
		t.Fatal(err)
	}
	for _, object := range objects {
		if object.GetKind() == "Deployment" && object.GetName() == "registry" {
			var deployment appsv1.Deployment
			deployment.TypeMeta = metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"}
			if err := runtime.DefaultUnstructuredConverter.FromUnstructured(object.Object, &deployment); err != nil {
				t.Fatal(err)
			}
			return &deployment
		}
	}
	t.Fatal("no Deployment registry")
	return nil
}

// step is one pass of a new operator: nothing is kept between two of them.
func (c *collecting) step() ctrl.Result {
	c.t.Helper()
	reconciler := &PlatformReconciler{
		Client: c.cluster, S3: &s3.Client{}, Endpoint: c.bucket.URL, Random: counting(), Release: "v1.0.0",
		Image: "registry:test", GateImage: "bedrock:test", Now: func() time.Time { return c.now }, Exclusive: &c.lock,
		Collected: func(stored map[string]int64) { c.pruned = append(c.pruned, stored) },
	}
	result, err := reconciler.Reconcile(c.t.Context(), ctrl.Request{})
	if err != nil {
		c.t.Fatal(err)
	}
	return result
}

func (c *collecting) garbage() {
	c.bucket.Blob("acme/images/app", "an upload without a manifest")
}

func (c *collecting) collected() {
	digest := inventorytest.Digest("an upload without a manifest")
	c.bucket.Delete(inventorytest.BlobKey(digest))
}

func (c *collecting) run(value string) {
	c.t.Helper()
	var live platformv1.Addon
	if err := c.cluster.Get(c.t.Context(), client.ObjectKey{Name: addons.Registry}, &live); err != nil {
		c.t.Fatal(err)
	}
	live.Annotations = map[string]string{AnnotationCollect: value}
	if err := c.cluster.Update(c.t.Context(), &live); err != nil {
		c.t.Fatal(err)
	}
}

func (c *collecting) condition() metav1.Condition {
	c.t.Helper()
	var live platformv1.Addon
	if err := c.cluster.Get(c.t.Context(), client.ObjectKey{Name: addons.Registry}, &live); err != nil {
		c.t.Fatal(err)
	}
	found := meta.FindStatusCondition(live.Status.Conditions, ConditionGarbageCollection)
	if found == nil {
		c.t.Fatalf("no condition: %+v", live.Status.Conditions)
	}
	if meta.FindStatusCondition(live.Status.Conditions, ConditionRuntime) == nil && live.Spec.Enabled {
		c.t.Fatalf("the runtime condition is gone: %+v", live.Status.Conditions)
	}
	return *found
}

func (c *collecting) expect(reason string, blocked bool) {
	c.t.Helper()
	if got := c.condition(); got.Reason != reason {
		c.t.Fatalf("condition %s %q, want %s", got.Reason, got.Message, reason)
	}
	held, err := WritesBlocked(c.cluster)(c.t.Context())
	if err != nil || held != blocked {
		c.t.Fatalf("%s: writes blocked %t, want %t: %v", reason, held, blocked, err)
	}
}

func (c *collecting) deployment() (appsv1.Deployment, bool) {
	c.t.Helper()
	var live appsv1.Deployment
	err := c.cluster.Get(c.t.Context(), client.ObjectKey{Namespace: Namespace, Name: "registry"}, &live)
	if client.IgnoreNotFound(err) != nil {
		c.t.Fatal(err)
	}
	return live, err == nil
}

func (c *collecting) readOnly() bool {
	c.t.Helper()
	live, _ := c.deployment()
	return slices.Contains(live.Spec.Template.Spec.Containers[0].Env, corev1.EnvVar{Name: readOnlyEnv, Value: readOnlyValue})
}

func (c *collecting) rolledOut() {
	c.t.Helper()
	var list appsv1.DeploymentList
	if err := c.cluster.List(c.t.Context(), &list, client.InNamespace(Namespace)); err != nil {
		c.t.Fatal(err)
	}
	for _, item := range list.Items {
		replicas := *item.Spec.Replicas
		item.Status = appsv1.DeploymentStatus{ObservedGeneration: item.Generation + 1, Replicas: replicas, UpdatedReplicas: replicas, AvailableReplicas: replicas}
		if err := c.cluster.Status().Update(c.t.Context(), &item); err != nil {
			c.t.Fatal(err)
		}
	}
}

func (c *collecting) rollingOut() {
	c.t.Helper()
	live, _ := c.deployment()
	live.Status.AvailableReplicas = 0
	if err := c.cluster.Status().Update(c.t.Context(), &live); err != nil {
		c.t.Fatal(err)
	}
}

func (c *collecting) create(object client.Object) {
	c.t.Helper()
	if err := c.cluster.Create(c.t.Context(), object); err != nil {
		c.t.Fatal(err)
	}
}

func (c *collecting) remove(object client.Object) {
	c.t.Helper()
	if err := c.cluster.Delete(c.t.Context(), object); err != nil {
		c.t.Fatal(err)
	}
}

func registryPod(name, run string) *corev1.Pod {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: Namespace, Name: name, Labels: map[string]string{"app": "registry"}}}
	if run != "" {
		pod.Annotations = map[string]string{AnnotationReadOnly: run}
	}
	return pod
}

func collectorPod() *corev1.Pod {
	return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: Namespace, Name: "registry-gc-x", Labels: map[string]string{"app": collectorName}}}
}

func (c *collecting) job() (batchv1.Job, bool) {
	c.t.Helper()
	var job batchv1.Job
	err := c.cluster.Get(c.t.Context(), client.ObjectKey{Namespace: Namespace, Name: collectorName}, &job)
	if client.IgnoreNotFound(err) != nil {
		c.t.Fatal(err)
	}
	return job, err == nil
}

func (c *collecting) finish(condition batchv1.JobConditionType) {
	c.t.Helper()
	job, _ := c.job()
	job.Status.Conditions = []batchv1.JobCondition{{Type: condition, Status: corev1.ConditionTrue, Message: "BackoffLimitExceeded"}}
	if err := c.cluster.Status().Update(c.t.Context(), &job); err != nil {
		c.t.Fatal(err)
	}
}

// toCollecting takes a run by annotation to its running Job.
func (c *collecting) toCollecting() {
	c.t.Helper()
	c.garbage()
	c.run("one")
	c.step()
	c.step()
	c.rolledOut()
	c.step()
	c.expect("Collecting", true)
}

// The registry purges the session of an upload that nobody finishes, and leaves
// its data.
func TestOperatorAbortsAnUploadThatNobodyFinished(t *testing.T) {
	c := newCollecting(t)
	data := "_uploads/0b6c9d0e/data"
	c.bucket.Start(inventory.Repositories+"acme/images/app/"+data, "old", collectionStart.Add(-25*time.Hour))
	c.bucket.Start(inventory.Repositories+"acme/images/other/"+data, "young", collectionStart.Add(-23*time.Hour))
	c.bucket.Start("cache/"+data, "of-the-cache", collectionStart.Add(-25*time.Hour))
	c.step()
	if left := c.bucket.Unfinished(); !slices.Equal(left, []string{"young", "of-the-cache"}) {
		t.Fatalf("unfinished %q", left)
	}
}

func TestGarbageCollectionBlocksWritesAroundTheReadOnlyJob(t *testing.T) {
	c := newCollecting(t)
	c.expect("Idle", false)
	c.garbage()
	c.run("one")
	old := registryPod("registry-old", "")
	c.create(old)

	c.step()
	c.expect("Draining", true)
	if _, found := c.job(); found {
		t.Fatal("a Job while the registry takes writes")
	}
	c.step()
	if !c.readOnly() {
		t.Fatal("the registry is not read-only")
	}
	c.rolledOut()
	// A terminating pod of before still takes writes.
	c.step()
	c.expect("Draining", true)
	c.remove(old)
	c.create(registryPod("registry-new", "one"))

	c.step()
	c.expect("Collecting", true)
	job, found := c.job()
	if !found {
		t.Fatal("no Job")
	}
	pod := job.Spec.Template.Spec
	command := strings.Join(append(pod.Containers[0].Command, pod.Containers[0].Args...), " ")
	if command != "registry garbage-collect --quiet /etc/registry/config/config.yml" || pod.Containers[0].Image != "registry:test" ||
		*job.Spec.BackoffLimit != 1 || job.Spec.ActiveDeadlineSeconds == nil || pod.RestartPolicy != corev1.RestartPolicyNever ||
		pod.Containers[0].Resources.Requests == nil || pod.Containers[0].Resources.Limits == nil || job.Spec.Template.Labels["app"] != collectorName {
		t.Fatalf("job %+v", job.Spec)
	}
	c.step()
	c.expect("Collecting", true)

	c.collected()
	c.create(collectorPod())
	c.finish(batchv1.JobComplete)
	c.step()
	c.expect("Restoring", true)
	c.step()
	if _, found := c.job(); found {
		t.Fatal("the Job stays")
	}
	c.expect("Restoring", true)
	if !c.readOnly() {
		t.Fatal("read-write while a pod of the Job exists")
	}
	c.remove(collectorPod())
	// The fake API server does not count generations.
	c.rollingOut()
	c.step()
	c.expect("Restoring", true)
	if c.readOnly() {
		t.Fatal("still read-only")
	}
	c.rolledOut()
	c.step()
	c.expect("Idle", false)
	if message := c.condition().Message; message != "run one freed 1 blobs of 28 bytes" {
		t.Fatalf("message %q", message)
	}
	if len(c.pruned) != 1 {
		t.Fatalf("pruned %d times", len(c.pruned))
	}
	// Links that are older than this run point at nothing that it removed.
	if state, err := readCollection(t.Context(), c.cluster); err != nil || !state.Collected.Equal(collectionStart) {
		t.Fatalf("collected %v %v", state.Collected, err)
	}
	// The same value runs once.
	c.garbage()
	c.step()
	c.expect("Idle", false)
}

// The operator can stop between the state that says Collecting and the Job.
func TestARestartedOperatorStartsTheMissingCollector(t *testing.T) {
	c := newCollecting(t)
	c.toCollecting()
	job, _ := c.job()
	c.remove(&job)
	// A pod of the lost Job may still collect.
	c.create(collectorPod())
	c.step()
	if _, found := c.job(); found {
		t.Fatal("a second collector beside the first")
	}
	c.remove(collectorPod())
	c.step()
	if _, found := c.job(); !found {
		t.Fatal("no Job")
	}
	c.expect("Collecting", true)
}

func TestFailedGarbageCollectionRestoresWritesOnlyAfterItsPodsAreGone(t *testing.T) {
	c := newCollecting(t)
	c.toCollecting()
	c.create(collectorPod())
	c.finish(batchv1.JobFailed)
	for range 3 {
		c.now = c.now.Add(time.Hour)
		c.step()
		c.expect("Restoring", true)
	}
	c.remove(collectorPod())
	c.step()
	c.expect("Failed", false)
	if state, err := readCollection(t.Context(), c.cluster); err != nil || !state.Collected.IsZero() {
		t.Fatalf("a failed run counts as none: %v %v", state.Collected, err)
	}
	if message := c.condition().Message; !strings.Contains(message, "BackoffLimitExceeded") || c.readOnly() {
		t.Fatalf("message %q", message)
	}
}

func TestGarbageCollectionGivesUpWhenTheRegistryDoesNotTurnReadOnly(t *testing.T) {
	c := newCollecting(t)
	c.garbage()
	c.run("one")
	c.create(registryPod("registry-stuck", ""))
	c.step()
	c.step()
	c.now = c.now.Add(rolloutDeadline + time.Second)
	c.step()
	c.expect("Restoring", true)
	c.step()
	c.expect("Failed", false)
	if _, found := c.job(); found || c.readOnly() {
		t.Fatal("a Job or a read-only registry after the abort")
	}
}

// A restore that does not roll out must not keep pushes out: no collector runs.
func TestGarbageCollectionUnblocksWhenTheRestoreDoesNotRollOut(t *testing.T) {
	c := newCollecting(t)
	c.toCollecting()
	c.finish(batchv1.JobComplete)
	c.step()
	c.step()
	c.rollingOut()
	c.step()
	c.expect("Restoring", true)
	c.now = c.now.Add(rolloutDeadline + time.Second)
	c.step()
	c.expect("Idle", false)
}

func TestGarbageCollectionSkipsARegistryWithNothingToRemove(t *testing.T) {
	c := newCollecting(t)
	imageIn(c.bucket, "acme/images/app", "v1")
	c.run("one")
	c.step()
	c.expect("Idle", false)
	if message := c.condition().Message; message != "run one found nothing to remove" || c.readOnly() {
		t.Fatalf("message %q", message)
	}
}

func TestGarbageCollectionRunsAtItsSchedule(t *testing.T) {
	c := newCollecting(t)
	c.garbage()
	// Installed after three in the morning: the first run is the next night.
	c.now = collectionStart.Add(time.Hour)
	result := c.step()
	c.expect("Idle", false)
	if result.RequeueAfter > steadyRequeue {
		t.Fatalf("again in %s", result.RequeueAfter)
	}
	c.now = time.Date(2026, 12, 24, 3, 0, 1, 0, time.UTC)
	c.step()
	c.expect("Draining", true)
}

// An empty Setting stands for the default, so never is a word.
func TestTheScheduleNeverDoesNotCollect(t *testing.T) {
	c := newCollecting(t, setting(gcScheduleSetting, "never"))
	c.garbage()
	c.now = collectionStart.Add(72 * time.Hour)
	c.step()
	c.expect("Idle", false)
}

// February has no thirtieth day, so this schedule has no time.
func TestAScheduleThatNeverFiresDoesNotCollect(t *testing.T) {
	c := newCollecting(t, setting(gcScheduleSetting, "0 0 30 2 *"))
	c.garbage()
	c.now = collectionStart.Add(72 * time.Hour)
	c.step()
	c.expect("Idle", false)
	c.run("one")
	c.step()
	c.expect("Draining", true)
}

func (c *collecting) schedule(value string) {
	c.t.Helper()
	wanted := setting(gcScheduleSetting, value)
	live := wanted.DeepCopy()
	err := c.cluster.Get(c.t.Context(), client.ObjectKeyFromObject(wanted), live)
	if apierrors.IsNotFound(err) {
		c.create(wanted)
		return
	}
	if err != nil {
		c.t.Fatal(err)
	}
	live.Spec = wanted.Spec
	if err := c.cluster.Update(c.t.Context(), live); err != nil {
		c.t.Fatal(err)
	}
}

// A new schedule counts from when it is seen, not from the last served time.
func TestAChangedScheduleWaitsForItsNextTime(t *testing.T) {
	c := newCollecting(t)
	c.now = time.Date(2026, 12, 23, 3, 0, 1, 0, time.UTC)
	c.step()
	c.garbage()
	c.schedule("0 5 * * *")
	c.now = time.Date(2026, 12, 23, 14, 0, 0, 0, time.UTC)
	c.step()
	c.expect("Idle", false)
	c.schedule("never")
	c.step()
	c.now = time.Date(2026, 12, 26, 14, 0, 0, 0, time.UTC)
	c.schedule("0 5 * * *")
	c.step()
	c.expect("Idle", false)
	c.now = time.Date(2026, 12, 27, 5, 0, 1, 0, time.UTC)
	c.step()
	c.expect("Draining", true)
}

func (c *collecting) turnOff() {
	c.t.Helper()
	var live platformv1.Addon
	if err := c.cluster.Get(c.t.Context(), client.ObjectKey{Name: addons.Registry}, &live); err != nil {
		c.t.Fatal(err)
	}
	live.Spec.Enabled = false
	if err := c.cluster.Update(c.t.Context(), &live); err != nil {
		c.t.Fatal(err)
	}
}

func TestTurningTheAddonOffStopsARunWithoutAFailure(t *testing.T) {
	c := newCollecting(t)
	c.garbage()
	c.run("one")
	c.step()
	c.expect("Draining", true)
	c.turnOff()
	c.step()
	c.step()
	c.expect("Idle", false)
	if got := c.condition(); got.Status != metav1.ConditionTrue || got.Message != "run one: the add-on was turned off" {
		t.Fatalf("condition %s %q", got.Status, got.Message)
	}
}

// No new run can clear a failure while the add-on is off.
func TestAnAddonTurnedOffReportsNoFailedRun(t *testing.T) {
	c := newCollecting(t)
	c.toCollecting()
	c.finish(batchv1.JobFailed)
	c.step()
	c.step()
	c.step()
	c.rolledOut()
	c.step()
	c.expect("Failed", false)
	c.turnOff()
	c.step()
	c.expect("Idle", false)
	if got := c.condition(); got.Status != metav1.ConditionTrue || !strings.Contains(got.Message, "BackoffLimitExceeded") {
		t.Fatalf("condition %s %q", got.Status, got.Message)
	}
}

func TestAnAddonTurnedOffWaitsForTheCollectorBeforeItGoes(t *testing.T) {
	c := newCollecting(t)
	c.toCollecting()
	c.turnOff()
	c.step()
	if _, found := c.deployment(); !found {
		t.Fatal("the workloads went while the collector runs")
	}
	c.finish(batchv1.JobComplete)
	c.step()
	c.step()
	c.step()
	if _, found := c.deployment(); found {
		t.Fatal("the workloads stay")
	}
	c.expect("Idle", false)
}

func TestKeyRotationWaitsForTheGarbageCollection(t *testing.T) {
	c := newCollecting(t)
	c.toCollecting()
	var before corev1.Secret
	key := client.ObjectKey{Namespace: Namespace, Name: KeysSecret}
	if err := c.cluster.Get(t.Context(), key, &before); err != nil {
		t.Fatal(err)
	}
	var live platformv1.Addon
	if err := c.cluster.Get(t.Context(), client.ObjectKey{Name: addons.Registry}, &live); err != nil {
		t.Fatal(err)
	}
	live.Annotations[AnnotationRotate] = "now"
	if err := c.cluster.Update(t.Context(), &live); err != nil {
		t.Fatal(err)
	}
	c.rolledOut()
	c.step()
	var after corev1.Secret
	if err := c.cluster.Get(t.Context(), key, &after); err != nil || after.Annotations[AnnotationRotate] != "" || string(after.Data[KeyCurrent]) != string(before.Data[KeyCurrent]) {
		t.Fatalf("rotated during the collection: %v", err)
	}
}

func TestGarbageCollectionAndThePurgeNeverRunTogether(t *testing.T) {
	c := newCollecting(t)
	c.garbage()
	c.run("one")
	c.step()
	// A purge runs.
	c.lock.RLock()
	c.step()
	c.expect("Draining", true)
	if _, found := c.job(); found {
		t.Fatal("the collector started beside a purge")
	}
	c.lock.RUnlock()
	c.step()
	c.expect("Collecting", true)
}

func TestDeletionWaitsForTheGarbageCollection(t *testing.T) {
	state := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: Namespace, Name: StateConfigMap},
		Data: map[string]string{collectionKey: `{"phase":"Collecting","run":"one"}`}}
	u := newUsage(t, append(platformOn(), state, deleting("images", "acme/images", true))...)
	u.reconciler.Exclusive = &sync.RWMutex{}
	imageIn(u.bucket, "acme/images/app", "v1")
	u.reconciler.Now = func() time.Time { return deletedAt.Add(tokenDrain) }
	result := u.reconcile("images")
	live, found := u.live("images")
	if !found || readyReason(live.Status) != reasonCollecting || result.RequeueAfter != pendingRequeue || len(u.bucket.Keys(treeKey("acme/images"))) == 0 {
		t.Fatalf("found %t, status %+v, again in %s", found, live.Status, result.RequeueAfter)
	}
	if err := u.cluster.Get(t.Context(), client.ObjectKeyFromObject(state), state); err != nil {
		t.Fatal(err)
	}
	state.Data = nil
	if err := u.cluster.Update(t.Context(), state); err != nil {
		t.Fatal(err)
	}
	u.reconcile("images")
	if _, found := u.live("images"); found || len(u.bucket.Keys(treeKey("acme/images"))) != 0 {
		t.Fatalf("still there: %q", u.bucket.Keys(treeKey("acme/images")))
	}
}
