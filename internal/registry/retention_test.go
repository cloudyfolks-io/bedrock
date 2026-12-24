package registry

import (
	"crypto/ed25519"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	registryv1 "github.com/cloudyfolks-io/bedrock/api/registry/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/objectstorage"
	"github.com/cloudyfolks-io/bedrock/internal/objectstorage/s3"
	"github.com/cloudyfolks-io/bedrock/internal/registry/inventory"
	"github.com/cloudyfolks-io/bedrock/internal/registry/inventory/inventorytest"
	"github.com/cloudyfolks-io/bedrock/internal/registry/token"
)

// fakeGate takes the deletions of retention: it checks the token and changes
// the bucket as Distribution does.
type fakeGate struct {
	t      *testing.T
	bucket *inventorytest.Bucket
	jwks   []byte
	calls  []string
	// after runs after a deletion, for a write that arrives meanwhile.
	after func()
}

func (g *fakeGate) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	repository, reference, found := strings.Cut(strings.TrimPrefix(r.URL.Path, "/v2/"), "/manifests/")
	if r.Method != http.MethodDelete || !found {
		g.t.Errorf("%s %s", r.Method, r.URL.Path)
		return
	}
	access, err := token.Verify(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), g.jwks, TokenIssuer, Service, time.Now())
	if err != nil || len(access) != 1 || !slices.Equal(access[repository], []string{"delete"}) {
		g.t.Errorf("token of %s: %v %v", repository, access, err)
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	g.calls = append(g.calls, repository+" "+reference)
	manifests := inventory.Repositories + repository + "/_manifests/"
	removed := false
	if algorithm, encoded, digest := strings.Cut(reference, ":"); digest {
		revision := manifests + "revisions/" + algorithm + "/" + encoded + "/link"
		removed = len(g.bucket.Keys(revision)) == 1
		g.bucket.Delete(revision)
		for _, key := range g.bucket.Keys(manifests + "tags/") {
			if g.bucket.Body(key) == reference {
				g.bucket.Delete(key)
			}
		}
	} else {
		link := manifests + "tags/" + reference + "/current/link"
		removed = len(g.bucket.Keys(link)) == 1
		g.bucket.Delete(link)
	}
	if g.after != nil {
		g.after()
	}
	if !removed {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	w.WriteHeader(http.StatusAccepted)
}

type cleanup struct {
	*usage
	gate *fakeGate
	now  time.Time
}

const app = "acme/images/app"

// newCleanup is a Registry with an old tagged image "old", one without a tag,
// and a new tagged image "new", two days later.
func newCleanup(t *testing.T, rule *registryv1.RegistryRetention) (*cleanup, map[string]string) {
	t.Helper()
	seed := make([]byte, ed25519.SeedSize)
	jwks, err := trustOf(map[string][]byte{KeyCurrent: seed})
	if err != nil {
		t.Fatal(err)
	}
	object := registry("acme", "images", "reg-a")
	object.Generation, object.Spec.Retention = 1, rule
	u := newUsage(t, append(platformOn(), object, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: Namespace, Name: KeysSecret}, Data: map[string][]byte{KeyCurrent: seed},
	})...)
	images := map[string]string{}
	push := func(name string) {
		images[name] = u.bucket.Image(app, u.bucket.Blob(app, "config of "+name), u.bucket.Blob(app, "layer of "+name))
	}
	push("old")
	u.bucket.Tag(app, "old", images["old"])
	push("loose")
	u.bucket.Advance(48 * time.Hour)
	push("new")
	u.bucket.Tag(app, "new", images["new"])
	c := &cleanup{usage: u, gate: &fakeGate{t: t, bucket: u.bucket, jwks: jwks}, now: u.bucket.Now().Add(25 * time.Hour)}
	server := httptest.NewServer(c.gate)
	t.Cleanup(server.Close)
	u.reconciler.Gate = server.URL
	u.reconciler.Now = func() time.Time { return c.now }
	return c, images
}

func (c *cleanup) run() (registryv1.RegistryStatus, *metav1.Condition) {
	c.t.Helper()
	c.reconcile("images")
	live, _ := c.live("images")
	return live.Status, meta.FindStatusCondition(live.Status.Conditions, ConditionRetentionReady)
}

func (c *cleanup) change(edit func(*registryv1.Registry)) {
	c.t.Helper()
	live, _ := c.live("images")
	edit(&live)
	if err := c.cluster.Update(c.t.Context(), &live); err != nil {
		c.t.Fatal(err)
	}
}

func expectCalls(t *testing.T, gate *fakeGate, want ...string) {
	t.Helper()
	if !slices.Equal(gate.calls, want) {
		t.Fatalf("deletions %q, want %q", gate.calls, want)
	}
	gate.calls = nil
}

// bySort are the digests in the order in which the plan removes images that
// nothing refers to.
func bySort(digests ...string) []string {
	slices.Sort(digests)
	return digests
}

func TestRetentionShowsItsPlanADayBeforeItRuns(t *testing.T) {
	c, images := newCleanup(t, &registryv1.RegistryRetention{KeepLastN: number(1)})
	status, condition := c.run()
	digests := bySort(images["old"], images["loose"])
	plan := status.NextRetention
	if plan == nil || plan.Time == nil || !plan.Time.Time.Equal(c.now.Truncate(time.Second).Add(24*time.Hour)) || plan.Tags != 1 || plan.Manifests != 2 ||
		!slices.Equal(plan.Remove, []string{"app:old", "app@" + digests[0], "app@" + digests[1]}) {
		t.Fatalf("plan %+v", plan)
	}
	if condition == nil || condition.Status != metav1.ConditionTrue || status.LastRetention != nil || !commonv1.IsConditionTrue(status.Conditions, ConditionSpecSupported) {
		t.Fatalf("status %+v", status)
	}
	c.now = c.now.Add(23 * time.Hour)
	c.run()
	expectCalls(t, c.gate)

	c.now = c.now.Add(2 * time.Hour)
	status, _ = c.run()
	expectCalls(t, c.gate, app+" old", app+" "+digests[0], app+" "+digests[1])
	last := status.LastRetention
	if last == nil || last.RemovedTags != 1 || last.RemovedManifests != 2 || last.Incomplete ||
		!slices.Equal(last.Removed, []string{"app:old", "app@" + digests[0], "app@" + digests[1]}) {
		t.Fatalf("last cleanup %+v", last)
	}
	if status.NextRetention.Tags != 0 || status.NextRetention.Manifests != 0 || !status.NextRetention.Time.Time.Equal(c.now.Truncate(time.Second).Add(24*time.Hour)) ||
		value(status.TagCount) != 1 || value(status.UntaggedCount) != 0 {
		t.Fatalf("status after the cleanup %+v", status)
	}
}

func TestRetentionRemovesNothingWithoutARule(t *testing.T) {
	for name, rule := range map[string]*registryv1.RegistryRetention{
		"no retention": nil,
		"no rule":      {Schedule: "hourly"},
		"bad pattern":  {KeepLastN: number(1), TagPattern: "["},
	} {
		t.Run(name, func(t *testing.T) {
			c, _ := newCleanup(t, rule)
			c.run()
			c.now = c.now.Add(48 * time.Hour)
			c.run()
			c.change(func(r *registryv1.Registry) { r.Annotations = map[string]string{AnnotationRetention: "1"} })
			status, condition := c.run()
			expectCalls(t, c.gate)
			want := map[string]string{"no retention": "", "no rule": reasonNoRule, "bad pattern": reasonBadPattern}[name]
			switch {
			case want == "" && (condition != nil || status.NextRetention != nil):
				t.Fatalf("status %+v", status)
			case want != "" && (condition == nil || condition.Reason != want || condition.Status != metav1.ConditionFalse):
				t.Fatalf("condition %+v", condition)
			}
		})
	}
}

func TestRetentionRunsOnceForEachRequest(t *testing.T) {
	c, images := newCleanup(t, &registryv1.RegistryRetention{RetainDays: number(2), RetainUntagged: true, Schedule: "off"})
	request := func(value string) {
		c.change(func(r *registryv1.Registry) { r.Annotations = map[string]string{AnnotationRetention: value} })
	}
	status, condition := c.run()
	if status.NextRetention.Time != nil || status.NextRetention.Tags != 1 || condition.Status != metav1.ConditionTrue {
		t.Fatalf("plan %+v, %+v", status.NextRetention, condition)
	}
	request("1")
	status, _ = c.run()
	expectCalls(t, c.gate, app+" old")
	if status.NextRetention.Request != "1" || status.LastRetention.RemovedTags != 1 {
		t.Fatalf("status %+v", status)
	}
	c.bucket.Tag(app, "old", images["old"])
	// A push of long ago.
	c.now = c.now.Add(72 * time.Hour)
	c.run()
	expectCalls(t, c.gate)
	request("2")
	c.run()
	if len(c.gate.calls) != 2 {
		t.Fatalf("deletions %q", c.gate.calls)
	}
}

func TestRetentionSkipsASuspendedProject(t *testing.T) {
	c, _ := newCleanup(t, &registryv1.RegistryRetention{KeepLastN: number(1)})
	c.run()
	suspend := func(value string) {
		var stored corev1.Namespace
		if err := c.cluster.Get(t.Context(), client.ObjectKey{Name: "acme"}, &stored); err != nil {
			t.Fatal(err)
		}
		stored.Labels = map[string]string{commonv1.LabelSuspended: value}
		if err := c.cluster.Update(t.Context(), &stored); err != nil {
			t.Fatal(err)
		}
	}
	suspend("true")
	c.now = c.now.Add(48 * time.Hour)
	c.change(func(r *registryv1.Registry) { r.Annotations = map[string]string{AnnotationRetention: "1"} })
	_, condition := c.run()
	expectCalls(t, c.gate)
	if condition.Reason != reasonSuspended {
		t.Fatalf("condition %+v", condition)
	}
	// A resumed project has its whole day again, and the request is gone.
	suspend("false")
	status, _ := c.run()
	expectCalls(t, c.gate)
	if !status.NextRetention.Time.Time.Equal(c.now.Truncate(time.Second).Add(24 * time.Hour)) {
		t.Fatalf("next cleanup %+v", status.NextRetention)
	}
}

func TestChangedRetentionRulesWaitAgain(t *testing.T) {
	c, _ := newCleanup(t, &registryv1.RegistryRetention{KeepLastN: number(5)})
	c.run()
	c.now = c.now.Add(48 * time.Hour)
	c.change(func(r *registryv1.Registry) { r.Spec.Retention.KeepLastN = number(1) })
	status, _ := c.run()
	expectCalls(t, c.gate)
	if status.NextRetention.Tags != 1 || !status.NextRetention.Time.Time.Equal(c.now.Truncate(time.Second).Add(24*time.Hour)) {
		t.Fatalf("next cleanup %+v", status.NextRetention)
	}
}

// A preview that failed has shown nothing, so the time that passed meanwhile
// starts no cleanup.
func TestRetentionDoesNotRunBeforeItsPlanWasShown(t *testing.T) {
	c, _ := newCleanup(t, &registryv1.RegistryRetention{KeepLastN: number(1)})
	c.reconciler.ScanTimeout = time.Nanosecond
	_, condition := c.run()
	if condition.Reason != reasonFailed {
		t.Fatalf("condition %+v", condition)
	}
	c.now = c.now.Add(25 * time.Hour)
	c.reconciler.ScanTimeout = 0
	status, _ := c.run()
	expectCalls(t, c.gate)
	plan := status.NextRetention
	if plan.Tags != 1 || plan.Manifests != 2 || !plan.Time.Time.Equal(c.now.Truncate(time.Second).Add(24*time.Hour)) {
		t.Fatalf("plan %+v", plan)
	}
	c.reconciler.ScanTimeout = time.Nanosecond
	status, _ = c.run()
	if kept := status.NextRetention; kept.Tags != 1 || kept.Manifests != 2 || !slices.Equal(kept.Remove, plan.Remove) {
		t.Fatalf("plan after a failure %+v", kept)
	}
	c.reconciler.ScanTimeout = 0
	c.now = c.now.Add(25 * time.Hour)
	c.run()
	if len(c.gate.calls) != 3 {
		t.Fatalf("deletions %q", c.gate.calls)
	}
}

// What was shown before a cleanup is gone with it, so the next one waits for a
// preview of its own.
func TestRetentionNeedsANewPlanAfterACleanup(t *testing.T) {
	c, _ := newCleanup(t, &registryv1.RegistryRetention{KeepLastN: number(1), RetainUntagged: true})
	c.run()
	c.now = c.now.Add(25 * time.Hour)
	c.gate.after = func() { c.reconciler.ScanTimeout = time.Nanosecond }
	status, _ := c.run()
	expectCalls(t, c.gate, app+" old")
	if plan := status.NextRetention; plan.Previewed || plan.Tags != 0 || len(plan.Remove) != 0 || status.LastRetention.RemovedTags != 1 {
		t.Fatalf("status %+v, %+v", plan, status.LastRetention)
	}
	c.gate.after, c.reconciler.ScanTimeout = nil, 0
	c.bucket.Tag(app, "older", c.bucket.Image(app, c.bucket.Blob(app, "c"), c.bucket.Blob(app, "l")))
	c.bucket.Advance(time.Hour)
	c.bucket.Tag(app, "newest", c.bucket.Image(app, c.bucket.Blob(app, "c2"), c.bucket.Blob(app, "l2")))
	c.now = c.now.Add(25 * time.Hour)
	status, _ = c.run()
	expectCalls(t, c.gate)
	if plan := status.NextRetention; !plan.Previewed || plan.Tags != 2 {
		t.Fatalf("plan %+v", plan)
	}
}

func TestRetentionKeepsAManifestThatIsTaggedWhileItRuns(t *testing.T) {
	c, images := newCleanup(t, &registryv1.RegistryRetention{RetainDays: number(2), RetainUntagged: false, Schedule: "off"})
	c.run()
	// A tag that did not come through the gate.
	c.gate.after = func() {
		c.gate.after = nil
		c.bucket.Tag(app, "late", images["old"])
	}
	c.now = c.bucket.Now().Add(25 * time.Hour)
	c.change(func(r *registryv1.Registry) { r.Annotations = map[string]string{AnnotationRetention: "1"} })
	c.run()
	if slices.Contains(c.gate.calls, app+" "+images["old"]) || !slices.Contains(c.gate.calls, app+" old") {
		t.Fatalf("deletions %q", c.gate.calls)
	}
}

func TestRetentionWaitsForAPushAndForTheGarbageCollection(t *testing.T) {
	c, _ := newCleanup(t, &registryv1.RegistryRetention{KeepLastN: number(1), Schedule: "off"})
	c.run()
	held := inventory.Bucket{S3: &s3.Client{}, Endpoint: c.bucket.URL, Region: objectstorage.Region, Name: inventorytest.Name}
	_, release, err := held.Guard(t.Context(), pushScope("acme/images"), retentionScope("acme/images"))
	if err != nil {
		t.Fatal(err)
	}
	c.change(func(r *registryv1.Registry) { r.Annotations = map[string]string{AnnotationRetention: "1"} })
	status, condition := c.run()
	expectCalls(t, c.gate)
	if condition.Reason != reasonPushRuns || status.NextRetention.Request == "1" {
		t.Fatalf("condition %+v, plan %+v", condition, status.NextRetention)
	}
	release()

	if err := c.cluster.Create(t.Context(), &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: Namespace, Name: StateConfigMap},
		Data:       map[string]string{collectionKey: `{"phase":"Draining"}`},
	}); err != nil {
		t.Fatal(err)
	}
	_, condition = c.run()
	expectCalls(t, c.gate)
	if condition.Reason != reasonCollecting {
		t.Fatalf("condition %+v", condition)
	}
	if left := c.bucket.Keys("bedrock/reservations/"); len(left) != 0 {
		t.Fatalf("left %v", left)
	}
}

// The record of what is gone is not lost to a change that was made meanwhile.
func TestRetentionRecordsARunOfARegistryThatChangedMeanwhile(t *testing.T) {
	c, _ := newCleanup(t, &registryv1.RegistryRetention{KeepLastN: number(1), RetainUntagged: true, Schedule: "off"})
	c.run()
	c.gate.after = func() {
		c.change(func(r *registryv1.Registry) { r.Labels = map[string]string{"team": "a"} })
	}
	c.change(func(r *registryv1.Registry) { r.Annotations = map[string]string{AnnotationRetention: "1"} })
	status, _ := c.run()
	expectCalls(t, c.gate, app+" old")
	if status.LastRetention == nil || status.LastRetention.RemovedTags != 1 {
		t.Fatalf("status %+v", status)
	}
}
