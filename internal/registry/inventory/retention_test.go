package inventory_test

import (
	"testing"
	"time"

	"github.com/cloudyfolks-io/bedrock/internal/registry/inventory"
	"github.com/cloudyfolks-io/bedrock/internal/registry/inventory/inventorytest"
)

// The retention rules delete a manifest that no tag names, so a tag that moved
// within the second in which it was read must not keep its old digest.
func TestATagThatMovesWithinTheSameTimeIsReadAgain(t *testing.T) {
	bucket := inventorytest.New(t)
	const repository = "acme/images/app"
	config := bucket.Blob(repository, "config")
	first := bucket.Image(repository, config, bucket.Blob(repository, "first"))
	second := bucket.Image(repository, config, bucket.Blob(repository, "second"))
	bucket.Advance(time.Since(bucket.Now()) - time.Minute)
	bucket.Tag(repository, "latest", first)
	scanner := &inventory.Scanner{}
	scan(t, scanner, bucket)

	bucket.Advance(-time.Minute)
	bucket.Tag(repository, "latest", second)
	contents, err := scanner.Contents(t.Context(), location(bucket), tree, "app")
	if err != nil {
		t.Fatal(err)
	}
	if got := contents["app"].Tags["latest"].Digest; got != second {
		t.Fatalf("the tag names %s, want %s", got, second)
	}
	if tags := scan(t, scanner, bucket).Repositories[0].Tags; len(tags) != 1 || tags[0].Digest != second {
		t.Fatalf("tags %+v", tags)
	}
}
