package registry

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	registryv1 "github.com/cloudyfolks-io/bedrock/api/registry/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/objectstorage/s3"
	"github.com/cloudyfolks-io/bedrock/internal/registry/inventory"
	"github.com/cloudyfolks-io/bedrock/internal/registry/inventory/inventorytest"
)

var deletedAt = time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)

func imageIn(bucket *inventorytest.Bucket, repository string, tags ...string) string {
	digest := bucket.Image(repository, bucket.Blob(repository, "config of "+repository), bucket.Blob(repository, "layer of "+repository))
	for _, tag := range tags {
		bucket.Tag(repository, tag, digest)
	}
	return digest
}

type usage struct {
	t          *testing.T
	cluster    client.Client
	bucket     *inventorytest.Bucket
	reconciler *RegistryReconciler
}

func newUsage(t *testing.T, objects ...client.Object) *usage {
	t.Helper()
	bucket := inventorytest.New(t)
	cluster := fakeCluster(t, nil, objects...)
	return &usage{t: t, cluster: cluster, bucket: bucket, reconciler: &RegistryReconciler{
		Client: cluster, S3: &s3.Client{}, Endpoint: bucket.URL, Now: func() time.Time { return deletedAt },
	}}
}

func platformOn() []client.Object {
	return []client.Object{namespace("acme", "ns-a"), storeSecret(), addon(true), setting(hostSetting, "registry.example.com")}
}

func (u *usage) reconcile(name string) ctrl.Result {
	u.t.Helper()
	result, err := u.reconciler.Reconcile(u.t.Context(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "acme", Name: name}})
	if err != nil {
		u.t.Fatal(err)
	}
	return result
}

func (u *usage) live(name string) (registryv1.Registry, bool) {
	u.t.Helper()
	var live registryv1.Registry
	err := u.cluster.Get(u.t.Context(), client.ObjectKey{Namespace: "acme", Name: name}, &live)
	if apierrors.IsNotFound(err) {
		return live, false
	}
	if err != nil {
		u.t.Fatal(err)
	}
	return live, true
}

func readyReason(status registryv1.RegistryStatus) string {
	ready := meta.FindStatusCondition(status.Conditions, commonv1.ConditionReady)
	if ready == nil {
		return ""
	}
	return ready.Reason
}

func value(number *int64) int64 {
	if number == nil {
		return -1
	}
	return *number
}

func TestRegistryStatusShowsWhatItsPathHolds(t *testing.T) {
	u := newUsage(t, append(platformOn(), &registryv1.Registry{ObjectMeta: metav1.ObjectMeta{Namespace: "acme", Name: "images", UID: "reg-a", Generation: 1},
		Spec: registryv1.RegistryProjectSpec{ForceDestroy: true}})...)
	u.reconcile("images")
	live, _ := u.live("images")
	if value(live.Status.UsedBytes) != 0 || value(live.Status.RepositoryCount) != 0 || value(live.Status.TagCount) != 0 || live.Status.LastScanTime == nil {
		t.Fatalf("status of an empty registry: %+v", live.Status)
	}
	if !slices.Contains(live.Finalizers, finalizer) {
		t.Fatalf("finalizers %q", live.Finalizers)
	}
	if !commonv1.IsConditionTrue(live.Status.Conditions, ConditionSpecSupported) {
		t.Fatalf("forceDestroy applies: %+v", live.Status.Conditions)
	}

	var tags []string
	for i := range 12 {
		tags = append(tags, fmt.Sprintf("v%02d", i))
	}
	app := imageIn(u.bucket, "acme/images/app", tags...)
	imageIn(u.bucket, "acme/images/base")
	imageIn(u.bucket, "acme/other/app", "v1")
	u.reconcile("images")
	live, _ = u.live("images")
	status := live.Status
	config, layer := inventorytest.Digest("config of acme/images/app"), inventorytest.Digest("layer of acme/images/app")
	image := u.bucket.Size(app) + u.bucket.Size(config) + u.bucket.Size(layer)
	if value(status.RepositoryCount) != 2 || value(status.TagCount) != 12 || value(status.UntaggedCount) != 1 || value(status.UsedBytes) <= image || status.Truncated {
		t.Fatalf("status %+v", status)
	}
	if len(status.Repositories) != 2 || status.Repositories[0].Name != "app" || status.Repositories[0].TagCount != 12 || status.Repositories[1].Name != "base" || status.Repositories[1].TagCount != 0 {
		t.Fatalf("repositories %+v", status.Repositories)
	}
	shown := status.Repositories[0].Tags
	if len(shown) != 10 || shown[0].Name != "v11" || shown[9].Name != "v02" || shown[0].Digest != app || shown[0].SizeBytes != image || shown[0].PushedAt.IsZero() {
		t.Fatalf("tags %+v", shown)
	}
}

func TestRegistryStatusListsFiftyRepositoriesAndCountsAll(t *testing.T) {
	u := newUsage(t, append(platformOn(), registry("acme", "images", "reg-a"))...)
	for i := range 51 {
		imageIn(u.bucket, fmt.Sprintf("acme/images/app%02d", i), "v1")
	}
	u.reconcile("images")
	live, _ := u.live("images")
	status := live.Status
	if !status.Truncated || len(status.Repositories) != 50 || status.Repositories[49].Name != "app49" || value(status.RepositoryCount) != 51 || value(status.TagCount) != 51 {
		t.Fatalf("status %+v", status)
	}
}

func TestRegistryKeepsItsNumbersWhenTheyCannotBeRead(t *testing.T) {
	u := newUsage(t, append(platformOn(), registry("acme", "images", "reg-a"))...)
	imageIn(u.bucket, "acme/images/app", "v1")
	u.reconcile("images")
	before, _ := u.live("images")

	u.bucket.SetDown(true)
	result := u.reconcile("images")
	live, _ := u.live("images")
	if readyReason(live.Status) != reasonScanFailed || live.Status.Path != "acme/images" || value(live.Status.UsedBytes) != value(before.Status.UsedBytes) ||
		value(live.Status.TagCount) != 1 || len(live.Status.Repositories) != 1 || result.RequeueAfter > time.Minute {
		t.Fatalf("status with the store down: %+v, again in %s", live.Status, result.RequeueAfter)
	}
	u.bucket.SetDown(false)
	if err := u.cluster.Delete(t.Context(), setting(hostSetting, "")); err != nil {
		t.Fatal(err)
	}
	u.reconcile("images")
	live, _ = u.live("images")
	if readyReason(live.Status) != reasonNotAvailable || value(live.Status.UsedBytes) != value(before.Status.UsedBytes) || len(live.Status.Repositories) != 1 {
		t.Fatalf("status with the add-on off: %+v", live.Status)
	}
}

// deleting is a Registry that somebody deleted, with the path that it owns.
func deleting(name, path string, force bool) *registryv1.Registry {
	return &registryv1.Registry{
		ObjectMeta: metav1.ObjectMeta{Namespace: "acme", Name: name, UID: types.UID("reg-" + name), Generation: 2,
			DeletionTimestamp: &metav1.Time{Time: deletedAt}, Finalizers: []string{finalizer}},
		Spec:   registryv1.RegistryProjectSpec{ForceDestroy: force},
		Status: registryv1.RegistryStatus{Path: path},
	}
}

// foreign is what the bucket holds that is not of the Registry acme/images.
func foreign(bucket *inventorytest.Bucket) []string {
	imageIn(bucket, "acme/images-old/app", "v1")
	imageIn(bucket, "acme/other/app", "v1")
	imageIn(bucket, "globex/images/app", "v1")
	imageIn(bucket, "seed/library/nginx", "v1")
	bucket.Put("cache/docker/registry/v2/repositories/acme/images/app/_layers/sha256/00/link", "cached")
	return bucket.Keys("")
}

func TestDeletionWaitsForTheTokensAndRemovesOnlyItsOwnImages(t *testing.T) {
	u := newUsage(t, append(platformOn(), deleting("images", "acme/images", true))...)
	kept := foreign(u.bucket)
	imageIn(u.bucket, "acme/images/app", "v1")
	blobs := u.bucket.Keys(inventory.Root + "blobs/")

	result := u.reconcile("images")
	live, found := u.live("images")
	if !found || readyReason(live.Status) != reasonDeleting || live.Status.Path != "acme/images" || result.RequeueAfter != tokenDrain {
		t.Fatalf("status %+v, again in %s", live.Status, result.RequeueAfter)
	}
	if len(u.bucket.Keys(treeKey("acme/images"))) == 0 {
		t.Fatal("deleted while a token can still write")
	}
	if tokenDrain <= 2*time.Minute {
		t.Fatalf("the registry accepts a token for two minutes, and the wait is %s", tokenDrain)
	}
	u.reconciler.Now = func() time.Time { return deletedAt.Add(tokenDrain) }
	u.reconcile("images")
	if _, found := u.live("images"); found {
		t.Fatal("the finalizer stayed")
	}
	if left := u.bucket.Keys(treeKey("acme/images")); len(left) != 0 {
		t.Fatalf("left %q", left)
	}
	// Blobs are shared: garbage collection frees them.
	for _, key := range append(kept, blobs...) {
		if !slices.Contains(u.bucket.Keys(""), key) {
			t.Errorf("deleted %s", key)
		}
	}
}

func treeKey(path string) string { return inventory.Repositories + path + "/" }

func TestDeletionOfARegistryWithImagesWaitsForForceDestroy(t *testing.T) {
	u := newUsage(t, append(platformOn(), deleting("images", "acme/images", false))...)
	imageIn(u.bucket, "acme/images/app", "v1")
	u.reconciler.Now = func() time.Time { return deletedAt.Add(time.Hour) }
	result := u.reconcile("images")
	live, found := u.live("images")
	if !found || readyReason(live.Status) != reasonNotEmpty || live.Status.Path != "acme/images" || result.RequeueAfter <= 0 || result.RequeueAfter > time.Minute {
		t.Fatalf("status %+v, again in %s", live.Status, result.RequeueAfter)
	}
	if len(u.bucket.Keys(treeKey("acme/images"))) == 0 {
		t.Fatal("the images are gone")
	}
	live.Spec.ForceDestroy = true
	if err := u.cluster.Update(t.Context(), &live); err != nil {
		t.Fatal(err)
	}
	u.reconcile("images")
	if _, found := u.live("images"); found || len(u.bucket.Keys(treeKey("acme/images"))) != 0 {
		t.Fatalf("still there: %q", u.bucket.Keys(treeKey("acme/images")))
	}
}

func TestDeletionPurgesWithoutForceDestroy(t *testing.T) {
	leaving := namespace("acme", "ns-a")
	leaving.DeletionTimestamp, leaving.Finalizers = &metav1.Time{Time: deletedAt}, []string{"kubernetes"}
	for name, test := range map[string]struct {
		objects []client.Object
		fill    func(*inventorytest.Bucket)
	}{
		"a registry without an image": {platformOn(), func(b *inventorytest.Bucket) { b.Blob("acme/images/app", "left of an upload") }},
		"a namespace that is deleted": {[]client.Object{leaving, storeSecret(), addon(true), setting(hostSetting, "registry.example.com")},
			func(b *inventorytest.Bucket) { imageIn(b, "acme/images/app", "v1") }},
		"an add-on that is off": {[]client.Object{namespace("acme", "ns-a"), storeSecret(), addon(false)},
			func(b *inventorytest.Bucket) { b.Blob("acme/images/app", "left") }},
	} {
		u := newUsage(t, append(test.objects, deleting("images", "acme/images", false))...)
		test.fill(u.bucket)
		u.reconciler.Now = func() time.Time { return deletedAt.Add(tokenDrain) }
		u.reconcile("images")
		if _, found := u.live("images"); found || len(u.bucket.Keys(treeKey("acme/images"))) != 0 {
			t.Errorf("%s: found %t, left %q", name, found, u.bucket.Keys(treeKey("acme/images")))
		}
	}
}

func TestDeletionWaitsWhileTheStoreIsDown(t *testing.T) {
	for _, force := range []bool{false, true} {
		u := newUsage(t, append(platformOn(), deleting("images", "acme/images", force))...)
		imageIn(u.bucket, "acme/images/app", "v1")
		u.bucket.SetDown(true)
		u.reconciler.Now = func() time.Time { return deletedAt.Add(time.Hour) }
		result := u.reconcile("images")
		live, found := u.live("images")
		if !found || readyReason(live.Status) != reasonStorePending || live.Status.Path != "acme/images" || result.RequeueAfter <= 0 {
			t.Fatalf("force %t: found %t, status %+v", force, found, live.Status)
		}
	}
}

func TestDeletionWithoutStoreKeysHasNothingToRemove(t *testing.T) {
	u := newUsage(t, namespace("acme", "ns-a"), addon(false), deleting("images", "acme/images", false))
	u.reconcile("images")
	if _, found := u.live("images"); found || len(u.bucket.Calls()) != 0 {
		t.Fatalf("found %t, calls %q", found, u.bucket.Calls())
	}
}

func TestDeletionOfARegistryThatOwnsNoPathRemovesNothing(t *testing.T) {
	for _, path := range []string{"", "acme/other", "acme", "acme/images/", "seed/images"} {
		u := newUsage(t, append(platformOn(), deleting("images", path, true))...)
		imageIn(u.bucket, "acme/images/app", "v1")
		kept := append(foreign(u.bucket), u.bucket.Keys(treeKey("acme/images"))...)
		u.reconciler.Now = func() time.Time { return deletedAt.Add(time.Hour) }
		u.reconcile("images")
		if _, found := u.live("images"); found {
			t.Errorf("path %q: the finalizer stayed", path)
		}
		for _, key := range kept {
			if !slices.Contains(u.bucket.Keys(""), key) {
				t.Errorf("path %q: deleted %s", path, key)
			}
		}
	}
}

func TestTreeOfARegistryHoldsNothingOfAnother(t *testing.T) {
	object := func(ns, name, path string) *registryv1.Registry {
		return &registryv1.Registry{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name}, Status: registryv1.RegistryStatus{Path: path}}
	}
	for _, bad := range []*registryv1.Registry{
		object("acme", "images", ""), object("acme", "images", "acme/other"), object("", "images", "/images"), object("acme", "", "acme/"),
		object("", "", "/"), object("acme", "..", "acme/.."), object("..", "images", "../images"), object("acme", "a/b", "acme/a/b"),
		object("acme/images", "app", "acme/images/app"), object("acme", "_layers", "acme/_layers"),
		object("seed", "library", "seed/library"), object("mirrors", "hub", "mirrors/hub"),
	} {
		if tree, ok := treeOf(bad); ok {
			t.Errorf("%q/%q with path %q has the tree %q", bad.Namespace, bad.Name, bad.Status.Path, tree)
		}
	}
	var trees []string
	for _, pair := range [][2]string{{"acme", "images"}, {"acme", "imag"}, {"acme", "images-old"}, {"acme-images", "old"}, {"acme", "images.old"}, {"a", "b"}} {
		tree, ok := treeOf(object(pair[0], pair[1], pair[0]+"/"+pair[1]))
		if !ok || tree != inventory.Repositories+pair[0]+"/"+pair[1]+"/" {
			t.Fatalf("%v: %q %t", pair, tree, ok)
		}
		trees = append(trees, tree)
	}
	for i, one := range trees {
		for j, other := range trees {
			if i != j && strings.HasPrefix(one, other) {
				t.Errorf("%q holds %q", other, one)
			}
		}
	}
}

func TestASuspendedProjectKeepsItsImages(t *testing.T) {
	suspended := namespace("acme", "ns-a")
	suspended.Labels = map[string]string{commonv1.LabelSuspended: "true"}
	u := newUsage(t, suspended, storeSecret(), addon(true), setting(hostSetting, "registry.example.com"), registry("acme", "images", "reg-a"))
	imageIn(u.bucket, "acme/images/app", "v1")
	kept := u.bucket.Keys("")
	u.reconcile("images")
	if !slices.Equal(u.bucket.Keys(""), kept) {
		t.Fatalf("keys %q", u.bucket.Keys(""))
	}
	var stored corev1.Namespace
	if err := u.cluster.Get(t.Context(), client.ObjectKey{Name: "acme"}, &stored); err != nil {
		t.Fatal(err)
	}
}

func TestAScanThatDoesNotEndGivesItsWorkerBack(t *testing.T) {
	u := newUsage(t, append(platformOn(), registry("acme", "images", "reg-a"))...)
	stuck := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The claim of the path is answered, the scan of it is not.
		if r.URL.Query().Get("prefix") == treeKey("acme/images") && u.reconciler.ScanTimeout > 0 {
			select {
			case <-r.Context().Done():
			case <-time.After(20 * time.Second):
			}
		}
		u.bucket.ServeHTTP(w, r)
	}))
	t.Cleanup(stuck.Close)
	u.reconciler.Endpoint = stuck.URL
	u.reconcile("images")
	u.reconciler.ScanTimeout = 100 * time.Millisecond

	started := time.Now()
	result := u.reconcile("images")
	live, _ := u.live("images")
	if took := time.Since(started); took > 10*time.Second || readyReason(live.Status) != reasonScanFailed || result.RequeueAfter != retryRequeue {
		t.Fatalf("after %s: %+v, again in %s", took, live.Status, result.RequeueAfter)
	}
}

func TestOnlyAMovedMarkListsTheRegistries(t *testing.T) {
	var lists []client.ListOptions
	cluster := interceptor.NewClient(fakeCluster(t, nil, registry("acme", "images", "reg-a"), registry("acme", "other", "reg-b")).(client.WithWatch), interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			var applied client.ListOptions
			applied.ApplyOptions(opts)
			lists = append(lists, applied)
			return c.List(ctx, list, opts...)
		},
	})
	handle := (&RegistryReconciler{Client: cluster}).written()
	queue := &recordedQueue{}
	update := func(before, after map[string]string) {
		handle.UpdateFunc(t.Context(), event.UpdateEvent{ObjectOld: &corev1.ConfigMap{Data: before}, ObjectNew: &corev1.ConfigMap{Data: after}}, queue)
	}
	update(map[string]string{"reg-a": "1"}, map[string]string{"reg-a": "1"})
	update(map[string]string{"reg-a": "1", "gone": "1"}, map[string]string{"reg-a": "1"})
	if len(lists) != 0 || len(queue.added) != 0 {
		t.Fatalf("%d lists, queued %v", len(lists), queue.added)
	}
	update(map[string]string{"reg-a": "1"}, map[string]string{"reg-a": "1", "reg-b": "1"})
	if len(lists) != 1 || lists[0].UnsafeDisableDeepCopy == nil || !*lists[0].UnsafeDisableDeepCopy {
		t.Fatalf("lists %+v", lists)
	}
	if len(queue.added) != 1 || queue.added[0].Name != "other" {
		t.Fatalf("queued %v", queue.added)
	}
	// A collection that ended freed storage of any of them.
	queue.added = nil
	update(map[string]string{collectionKey: `{}`}, map[string]string{collectionKey: `{"collected":"2026-12-24T03:00:00Z"}`})
	if len(queue.added) != 2 {
		t.Fatalf("queued after a collection %v", queue.added)
	}
}

type recordedQueue struct {
	workqueue.TypedRateLimitingInterface[reconcile.Request]
	added []reconcile.Request
}

func (q *recordedQueue) AddAfter(request reconcile.Request, _ time.Duration) {
	q.added = append(q.added, request)
}
