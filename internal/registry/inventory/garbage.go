package inventory

import (
	"context"
	"strings"

	"github.com/cloudyfolks-io/bedrock/internal/objectstorage/s3"
)

// Blobs is the size of every blob that the hosted registry stores, linked or
// not.
func (b Bucket) Blobs(ctx context.Context) (map[string]int64, error) {
	blobs := map[string]int64{}
	err := b.each(ctx, Root+"blobs/", func(object s3.Object) bool {
		// <algorithm>/<first two>/<encoded>/data
		parts := strings.Split(strings.TrimPrefix(object.Key, Root+"blobs/"), "/")
		if len(parts) == 4 && parts[3] == "data" {
			if digest := parts[0] + ":" + parts[2]; digestForm.MatchString(digest) {
				blobs[digest] = object.Size
			}
		}
		return true
	})
	return blobs, err
}

// Unreferenced counts the blobs that no manifest of any repository names.
// Garbage collection removes them. A manifest is referenced by its revision,
// with a tag or without.
func (s *Scanner) Unreferenced(ctx context.Context, b Bucket) (count int, bytes int64, err error) {
	revisions := map[string]bool{}
	if err := b.each(ctx, Repositories, func(object s3.Object) bool {
		if _, kind, value := parse(strings.TrimPrefix(object.Key, Repositories)); kind == "revision" && digestForm.MatchString(value) {
			revisions[value] = true
		}
		return true
	}); err != nil {
		return 0, 0, err
	}
	// Every manifest of an image index has a revision of its own, so one step
	// reaches everything.
	marked := map[string]bool{}
	for digest := range revisions {
		named, err := s.names(ctx, b, digest)
		if err != nil {
			return 0, 0, err
		}
		marked[digest] = true
		for _, next := range named {
			marked[next] = true
		}
	}
	blobs, err := b.Blobs(ctx)
	if err != nil {
		return 0, 0, err
	}
	for digest, size := range blobs {
		if !marked[digest] {
			count++
			bytes += size
		}
	}
	return count, bytes, nil
}

// Prune drops what was read of blobs that are gone.
func (s *Scanner) Prune(stored map[string]int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for digest := range s.sizes {
		if _, ok := stored[digest]; !ok {
			delete(s.sizes, digest)
		}
	}
	for digest := range s.manifests {
		if _, ok := stored[digest]; !ok {
			delete(s.manifests, digest)
		}
	}
	for digest := range s.named {
		if _, ok := stored[digest]; !ok {
			delete(s.named, digest)
		}
	}
}
