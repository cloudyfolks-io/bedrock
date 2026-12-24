package inventory_test

import (
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cloudyfolks-io/bedrock/internal/objectstorage/s3"
	"github.com/cloudyfolks-io/bedrock/internal/registry/inventory"
	"github.com/cloudyfolks-io/bedrock/internal/registry/inventory/inventorytest"
)

const tree = inventory.Repositories + "acme/images/"

func location(bucket *inventorytest.Bucket) inventory.Bucket {
	return inventory.Bucket{S3: &s3.Client{}, Endpoint: bucket.URL, Region: "us-east-1", Name: inventorytest.Name}
}

func sum(bucket *inventorytest.Bucket, digests ...string) int64 {
	var total int64
	for _, digest := range digests {
		total += bucket.Size(digest)
	}
	return total
}

func scan(t *testing.T, scanner *inventory.Scanner, bucket *inventorytest.Bucket) inventory.Inventory {
	t.Helper()
	found, err := scanner.Scan(t.Context(), location(bucket), tree, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	return found
}

func TestScanCountsEachLinkedBlobOnceAtItsRealSize(t *testing.T) {
	bucket := inventorytest.New(t)
	config := bucket.Blob("acme/images/app", "config")
	shared := bucket.Blob("acme/images/app", "shared layer")
	app := bucket.Image("acme/images/app", config, shared)
	bucket.Tag("acme/images/app", "v1", app)
	// The same layer in a second repository, and a push that never got a manifest.
	bucket.Blob("acme/images/team/app", "shared layer")
	other := bucket.Image("acme/images/team/app", bucket.Blob("acme/images/team/app", "config 2"), shared)
	orphan := bucket.Blob("acme/images/app", "no manifest names this")
	bucket.Put(tree+"app/_uploads/0b6c/data", strings.Repeat("u", 100))
	// A neighbour, a seeded image and the cache are not of this Registry.
	bucket.Image("acme/images-old/app", bucket.Blob("acme/images-old/app", "old"), shared)
	bucket.Blob("seed/library/nginx", "seeded")
	bucket.Put("cache/docker/registry/v2/repositories/acme/images/app/_layers/sha256/00/link", "cached")

	found := scan(t, &inventory.Scanner{}, bucket)
	want := sum(bucket, config, shared, app, other, inventorytest.Digest("config 2"), orphan)
	if found.UsedBytes() != want {
		t.Errorf("used %d, want %d", found.UsedBytes(), want)
	}
	var names []string
	for _, repository := range found.Repositories {
		names = append(names, repository.Name)
	}
	if !slices.Equal(names, []string{"app", "team/app"}) {
		t.Fatalf("repositories %q", names)
	}
	tags := found.Repositories[0].Tags
	if len(tags) != 1 || tags[0].Name != "v1" || tags[0].Digest != app || tags[0].SizeBytes != sum(bucket, app, config, shared) || tags[0].PushedAt.IsZero() {
		t.Fatalf("tags %+v", tags)
	}
	if untagged := found.Repositories[1].Untagged; !slices.Equal(untagged, []string{other}) || len(found.Repositories[0].Untagged) != 0 {
		t.Fatalf("untagged %q", untagged)
	}
}

func TestScanCountsTheImagesOfAnIndexAsPartOfItsTag(t *testing.T) {
	bucket := inventorytest.New(t)
	const repository = "acme/images/app"
	config := bucket.Blob(repository, "config")
	amd := bucket.Image(repository, config, bucket.Blob(repository, "amd64"))
	arm := bucket.Image(repository, config, bucket.Blob(repository, "arm64 is longer"))
	index := bucket.Index(repository, amd, arm)
	bucket.Tag(repository, "latest", index)
	bucket.Tag(repository, "v1", index)
	// A manifest names a blob that the repository does not hold.
	foreign := bucket.Blob("globex/images/app", "not of this repository")
	loose := bucket.Image(repository, config, foreign)
	bucket.Tag(repository, "gone", inventorytest.Digest("a manifest that was deleted"))

	found := scan(t, &inventory.Scanner{}, bucket)
	if len(found.Repositories) != 1 {
		t.Fatalf("repositories %+v", found.Repositories)
	}
	app := found.Repositories[0]
	everything := sum(bucket, config, amd, arm, index, inventorytest.Digest("amd64"), inventorytest.Digest("arm64 is longer"))
	if len(app.Tags) != 2 || app.Tags[0].SizeBytes != everything || app.Tags[1].SizeBytes != everything {
		t.Fatalf("tags %+v, want %d bytes each", app.Tags, everything)
	}
	if !slices.Equal(app.Untagged, []string{loose}) {
		t.Fatalf("untagged %q", app.Untagged)
	}
	if found.UsedBytes() != everything+sum(bucket, loose) {
		t.Fatalf("used %d", found.UsedBytes())
	}
}

func TestScanReadsAListingOfManyPagesAndKeepsWhatCannotChange(t *testing.T) {
	bucket := inventorytest.New(t)
	const repository = "acme/images/app"
	var digests []string
	for i := range 1100 {
		digests = append(digests, bucket.Blob(repository, strings.Repeat("x", i+1)))
	}
	image := bucket.Image(repository, digests[0], digests[1:]...)
	bucket.Tag(repository, "v1", image)
	scanner := &inventory.Scanner{}
	want := sum(bucket, digests...) + bucket.Size(image)
	if found := scan(t, scanner, bucket); found.UsedBytes() != want {
		t.Fatalf("used %d, want %d", found.UsedBytes(), want)
	}
	before := len(bucket.Calls())
	if found := scan(t, scanner, bucket); found.UsedBytes() != want {
		t.Fatalf("used %d on the second scan", found.UsedBytes())
	}
	// Only the two pages of the listing: nothing is read again.
	if calls := bucket.Calls()[before:]; len(calls) != 2 || len(gets(calls)) != 0 {
		t.Fatalf("the second scan made %q", calls)
	}
}

// gets are the calls that read an object.
func gets(calls []string) []string {
	return slices.DeleteFunc(slices.Clone(calls), func(call string) bool {
		return !strings.HasPrefix(call, "GET ") || strings.Contains(call, "list-type=")
	})
}

func TestScanReadsOnlyTheTagsThatAreNewOrMoved(t *testing.T) {
	bucket := inventorytest.New(t)
	const repository = "acme/images/app"
	config := bucket.Blob(repository, "config")
	first := bucket.Image(repository, config, bucket.Blob(repository, "first"))
	second := bucket.Image(repository, config, bucket.Blob(repository, "second"))
	bucket.Tag(repository, "a", first)
	bucket.Tag(repository, "b", first)
	scanner := &inventory.Scanner{}
	scan(t, scanner, bucket)

	bucket.Tag(repository, "b", second)
	bucket.Tag(repository, "c", first)
	before := len(bucket.Calls())
	tags := scan(t, scanner, bucket).Repositories[0].Tags
	if len(tags) != 3 || tags[0].Digest != first || tags[1].Digest != second || tags[2].Digest != first {
		t.Fatalf("tags %+v", tags)
	}
	// The new manifest is read too.
	read := slices.DeleteFunc(gets(bucket.Calls()[before:]), func(call string) bool { return !strings.Contains(call, "/tags/") })
	if len(read) != 2 || !strings.Contains(read[0], "/tags/b/") || !strings.Contains(read[1], "/tags/c/") {
		t.Fatalf("read %q", read)
	}

	// A tag that the listing no longer has is not kept.
	link := tree + "app/_manifests/tags/c/current/link"
	bucket.Delete(link)
	scan(t, scanner, bucket)
	bucket.Tag(repository, "c", second)
	if tags := scan(t, scanner, bucket).Repositories[0].Tags; len(tags) != 3 || tags[2].Digest != second {
		t.Fatalf("tags %+v", tags)
	}
}

func TestScanThatFailsKeepsTheTagsThatItRead(t *testing.T) {
	bucket := inventorytest.New(t)
	const repository = "acme/images/app"
	image := bucket.Image(repository, bucket.Blob(repository, "config"))
	bucket.Tag(repository, "a", image)
	bucket.Tag(repository, "b", image)
	var down atomic.Bool
	down.Store(true)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if down.Load() && strings.Contains(r.URL.Path, "/tags/b/") {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		bucket.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	at := location(bucket)
	at.Endpoint = server.URL
	scanner := &inventory.Scanner{}
	if _, err := scanner.Scan(t.Context(), at, tree, time.Time{}); err == nil {
		t.Fatal("the scan passed")
	}
	down.Store(false)
	before := len(bucket.Calls())
	if _, err := scanner.Scan(t.Context(), at, tree, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if read := gets(bucket.Calls()[before:]); len(read) != 1 || !strings.Contains(read[0], "/tags/b/") {
		t.Fatalf("read %q", read)
	}
}

func TestScanFailsWhenTheStoreDoesAndRefusesAPrefixOutsideTheRepositories(t *testing.T) {
	bucket := inventorytest.New(t)
	bucket.Image("acme/images/app", bucket.Blob("acme/images/app", "config"))
	bucket.SetDown(true)
	if _, err := (&inventory.Scanner{}).Scan(t.Context(), location(bucket), tree, time.Time{}); !s3.IsUnavailable(err) {
		t.Fatalf("error %v", err)
	}
	if _, err := location(bucket).HoldsImages(t.Context(), tree); !s3.IsUnavailable(err) {
		t.Fatalf("error %v", err)
	}
	bucket.SetDown(false)
	for _, prefix := range []string{"", "hosted/", inventory.Repositories, inventory.Repositories + "acme/images", "cache/docker/registry/v2/repositories/acme/images/"} {
		if _, err := (&inventory.Scanner{}).Scan(t.Context(), location(bucket), prefix, time.Time{}); err == nil {
			t.Errorf("scanned %q", prefix)
		}
	}
}

func TestHoldsImagesAsksForManifests(t *testing.T) {
	bucket := inventorytest.New(t)
	holds := func() bool {
		t.Helper()
		found, err := location(bucket).HoldsImages(t.Context(), tree)
		if err != nil {
			t.Fatal(err)
		}
		return found
	}
	config := bucket.Blob("acme/images/app", "config")
	bucket.Image("acme/images-old/app", bucket.Blob("acme/images-old/app", "old"))
	if holds() {
		t.Fatal("blobs alone are no image")
	}
	bucket.Image("acme/images/app", config)
	if !holds() {
		t.Fatal("an image was not seen")
	}
}

// The gate counts before it takes a manifest, without reading one.
func TestStoredIsWhatAScanCounts(t *testing.T) {
	bucket := inventorytest.New(t)
	const repository = "acme/images/app"
	config := bucket.Blob(repository, "config")
	app := bucket.Image(repository, config, bucket.Blob(repository, "layer"))
	bucket.Tag(repository, "v1", app)
	bucket.Blob("acme/images/team/app", "layer")
	orphan := bucket.Blob(repository, "no manifest names this")
	bucket.Put(tree+"app/_uploads/0b6c/data", strings.Repeat("u", 100))
	bucket.Image("acme/images-old/app", bucket.Blob("acme/images-old/app", "old"))

	scanner := &inventory.Scanner{}
	stored, err := scanner.Stored(t.Context(), location(bucket), tree, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	found := scan(t, &inventory.Scanner{}, bucket)
	if !maps.Equal(stored, found.Blobs) || stored[orphan] != bucket.Size(orphan) || len(stored) != 4 {
		t.Fatalf("stored %v, a scan finds %v", stored, found.Blobs)
	}
	before := len(bucket.Calls())
	if _, err := scanner.Stored(t.Context(), location(bucket), tree, time.Time{}); err != nil {
		t.Fatal(err)
	}
	// Sizes are kept, so a second count only lists the path.
	if calls := bucket.Calls()[before:]; len(calls) != 1 {
		t.Fatalf("calls %q", calls)
	}
	if _, err := scanner.Stored(t.Context(), location(bucket), inventory.Repositories, time.Time{}); err == nil {
		t.Fatal("counted all repositories")
	}
}

// The collector removes a blob that no manifest names and leaves its links.
func TestAfterACollectionOnlyNewUploadsCountWithoutAManifest(t *testing.T) {
	bucket := inventorytest.New(t)
	const repository = "acme/images/app"
	config := bucket.Blob(repository, "config")
	layer := bucket.Blob(repository, "layer")
	app := bucket.Image(repository, config, layer)
	// Another repository of the Registry names it: this one does not.
	bucket.Blob("acme/images/team/app", "layer")
	removed := bucket.Blob(repository, "of a deleted image")
	// Its content is there again: another Registry holds it.
	again := bucket.Blob(repository, "pushed by another")
	collected := bucket.Now()
	bucket.Delete(inventorytest.BlobKey(removed))
	upload := bucket.Blob(repository, "uploaded since")

	want := map[string]int64{config: bucket.Size(config), layer: bucket.Size(layer), app: bucket.Size(app), upload: bucket.Size(upload)}
	scanner := &inventory.Scanner{}
	before := len(bucket.Calls())
	stored, err := scanner.Stored(t.Context(), location(bucket), tree, collected)
	if err != nil {
		t.Fatal(err)
	}
	for _, call := range bucket.Calls()[before:] {
		for _, gone := range []string{removed, again} {
			if strings.Contains(call, gone[len("sha256:"):]) {
				t.Errorf("asked for a blob that does not count: %s", call)
			}
		}
	}
	found, err := scanner.Scan(t.Context(), location(bucket), tree, collected)
	if err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(stored, want) || !maps.Equal(found.Blobs, want) {
		t.Fatalf("stored %v, a scan finds %v, want %v", stored, found.Blobs, want)
	}
}
