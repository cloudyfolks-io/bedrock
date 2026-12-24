package inventory_test

import (
	"testing"

	"github.com/cloudyfolks-io/bedrock/internal/objectstorage/s3"
	"github.com/cloudyfolks-io/bedrock/internal/registry/inventory"
	"github.com/cloudyfolks-io/bedrock/internal/registry/inventory/inventorytest"
)

func TestUnreferencedCountsOnlyBlobsThatNoManifestNames(t *testing.T) {
	bucket := inventorytest.New(t)
	b := inventory.Bucket{S3: &s3.Client{}, Endpoint: bucket.URL, Region: "us-east-1", Name: inventorytest.Name}
	var scanner inventory.Scanner

	// A seeded image index without a tag, and a tagged image of a project.
	config := bucket.Blob("seed/library/app", "config")
	layer := bucket.Blob("seed/library/app", "layer")
	child := bucket.Image("seed/library/app", config, layer)
	bucket.Index("seed/library/app", child)
	other := bucket.Image("acme/images/app", bucket.Blob("acme/images/app", "other config"), layer)
	bucket.Tag("acme/images/app", "v1", other)

	count, bytes, err := scanner.Unreferenced(t.Context(), b)
	if err != nil || count != 0 || bytes != 0 {
		t.Fatalf("%d blobs of %d bytes: %v", count, bytes, err)
	}
	// An upload without a manifest is linked, and a purged repository leaves
	// blobs without any link.
	bucket.Blob("acme/images/app", "upload")
	bucket.Put(inventorytest.BlobKey(inventorytest.Digest("purged")), "purged")
	count, bytes, err = scanner.Unreferenced(t.Context(), b)
	if err != nil || count != 2 || bytes != int64(len("upload")+len("purged")) {
		t.Fatalf("%d blobs of %d bytes: %v", count, bytes, err)
	}
	stored, err := b.Blobs(t.Context())
	if err != nil || len(stored) != 8 || stored[layer] != int64(len("layer")) {
		t.Fatalf("%d blobs: %v", len(stored), err)
	}
}
