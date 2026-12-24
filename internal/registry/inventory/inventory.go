// Package inventory reads from the bucket what a part of the hosted registry
// holds, and keeps there what running writes will add. It follows the storage
// layout of Distribution, which is no public API: the integration test of the
// registry guards it.
package inventory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/cloudyfolks-io/bedrock/internal/objectstorage/s3"
)

const (
	// Root is where the hosted Distribution keeps its data in the bucket,
	// under the root directory of its configuration. The cache has another.
	Root         = "hosted/docker/registry/v2/"
	Repositories = Root + "repositories/"

	// Distribution takes no larger manifest.
	maxManifest = 4 << 20
)

// A digest goes into the key of an object, and a manifest is written by a
// client, so nothing else passes.
var digestForm = regexp.MustCompile(`^[a-z0-9]+:[a-f0-9]{32,128}$`)

// Bucket is the bucket of the registry and the way to it.
type Bucket struct {
	S3               *s3.Client
	Endpoint, Region string
	Name             string
	Credentials      s3.Credentials
}

// Tag is a tag and the image that it names.
type Tag struct {
	Name     string
	Digest   string
	PushedAt time.Time
	// SizeBytes is the size of the manifest and of everything that it names.
	SizeBytes int64
}

// Repository is a repository that holds a manifest.
type Repository struct {
	// Name is relative to the scanned prefix.
	Name string
	Tags []Tag
	// Untagged are the manifests that no tag names, directly or in an index.
	Untagged []string
}

// Inventory is what a prefix of the repositories holds.
type Inventory struct {
	Repositories []Repository
	// Blobs has the real size of each digest that counts, the manifests
	// included.
	Blobs map[string]int64
}

// UsedBytes counts each blob once.
func (i Inventory) UsedBytes() int64 {
	var total int64
	for _, size := range i.Blobs {
		total += size
	}
	return total
}

// Scanner reads inventories. It keeps what cannot change: a digest has one
// size and one content, and a link has one digest until it is written again.
type Scanner struct {
	mu    sync.Mutex
	sizes map[string]int64
	named map[string][]string
	// manifests has what the retention rules read of each manifest.
	manifests map[string]Manifest
	// tags has the tag links that were read, per prefix and key.
	tags map[string]map[string]tagLink
}

type tagLink struct {
	modified time.Time
	digest   string
}

// keep drops what was read of tag links that the listing of the prefix no
// longer has, or has with another time.
func (s *Scanner) keep(prefix string, found map[string]*links) {
	s.mu.Lock()
	defer s.mu.Unlock()
	kept := map[string]tagLink{}
	for _, held := range found {
		for _, object := range held.tags {
			if link, ok := s.tags[prefix][object.Key]; ok && link.modified.Equal(object.Modified) {
				kept[object.Key] = link
			}
		}
	}
	if s.tags == nil {
		s.tags = map[string]map[string]tagLink{}
	}
	s.tags[prefix] = kept
}

// Forget drops the tag links of a prefix that is not scanned again.
func (s *Scanner) Forget(prefix string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.tags, prefix)
}

// tagged is the digest that a tag link holds. It is kept at once, so that a
// scan that runs out of time does not start over the next time.
func (s *Scanner) tagged(ctx context.Context, b Bucket, prefix string, object s3.Object) (string, error) {
	s.mu.Lock()
	link, known := s.tags[prefix][object.Key]
	s.mu.Unlock()
	if known {
		return link.digest, nil
	}
	body, err := b.get(ctx, object.Key)
	if err != nil || body == nil {
		return "", err
	}
	link = tagLink{modified: object.Modified, digest: strings.TrimSpace(string(body))}
	// A store can give whole seconds, so a tag that was just written can move
	// without a new time.
	if time.Since(link.modified) < time.Minute {
		return link.digest, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tags[prefix] != nil {
		s.tags[prefix][object.Key] = link
	}
	return link.digest, nil
}

type links struct {
	layers, revisions map[string]bool
	// written is when the newest link of each digest was written.
	written map[string]time.Time
	// tags has the object of the current link of each tag.
	tags map[string]s3.Object
}

func (b Bucket) each(ctx context.Context, prefix string, visit func(s3.Object) bool) error {
	token := ""
	for {
		page, err := b.S3.ListObjectsV2(ctx, b.Endpoint, b.Region, b.Credentials, b.Name, prefix, token)
		if err != nil {
			return err
		}
		for _, object := range page.Objects {
			if !visit(object) {
				return nil
			}
		}
		if !page.Truncated || page.NextToken == "" {
			return nil
		}
		token = page.NextToken
	}
}

// get returns nil for an object that is gone.
func (b Bucket) get(ctx context.Context, key string) ([]byte, error) {
	body, err := b.S3.GetObject(ctx, b.Endpoint, b.Region, b.Credentials, b.Name, key, maxManifest)
	if s3.IsCode(err, s3.NoSuchKey) {
		return nil, nil
	}
	return body, err
}

// parse reads "<repository>/_layers/..." and "<repository>/_manifests/...".
// A part of a repository name never starts with an underscore.
func parse(relative string) (repository, kind, value string) {
	at := strings.Index(relative, "/_")
	if at <= 0 {
		return "", "", ""
	}
	parts := strings.Split(relative[at+1:], "/")
	switch {
	case len(parts) == 4 && parts[0] == "_layers" && parts[3] == "link":
		return relative[:at], "layer", parts[1] + ":" + parts[2]
	case len(parts) == 5 && parts[0] == "_manifests" && parts[1] == "revisions" && parts[4] == "link":
		return relative[:at], "revision", parts[2] + ":" + parts[3]
	case len(parts) == 5 && parts[0] == "_manifests" && parts[1] == "tags" && parts[3] == "current" && parts[4] == "link":
		return relative[:at], "tag", parts[2]
	}
	return "", "", ""
}

func inRepositories(prefix string) error {
	if rest, ok := strings.CutPrefix(prefix, Repositories); !ok || len(rest) < 2 || !strings.HasSuffix(rest, "/") {
		return fmt.Errorf("%q is no part of the repositories", prefix)
	}
	return nil
}

// HoldsImages says whether a repository under the prefix has a manifest.
func (b Bucket) HoldsImages(ctx context.Context, prefix string) (bool, error) {
	if err := inRepositories(prefix); err != nil {
		return false, err
	}
	found := false
	err := b.each(ctx, prefix, func(object s3.Object) bool {
		_, kind, _ := parse(strings.TrimPrefix(object.Key, prefix))
		found = kind == "revision"
		return !found
	})
	return found, err
}

// Uploads counts the upload sessions under the prefix that are not finished.
// Distribution writes startedat when one starts and removes the folder when it
// ends.
func (b Bucket) Uploads(ctx context.Context, prefix string) (int, error) {
	if err := inRepositories(prefix); err != nil {
		return 0, err
	}
	sessions := 0
	err := b.each(ctx, prefix, func(object s3.Object) bool {
		parts := strings.Split(strings.TrimPrefix(object.Key, prefix), "/")
		if len(parts) >= 4 && parts[len(parts)-3] == "_uploads" && parts[len(parts)-1] == "startedat" {
			sessions++
		}
		return true
	})
	return sessions, err
}

func blobKey(digest string) string {
	algorithm, encoded, _ := strings.Cut(digest, ":")
	return Root + "blobs/" + algorithm + "/" + encoded[:2] + "/" + encoded + "/data"
}

// size is zero for a blob that is gone, which is not kept: it can come again.
func (s *Scanner) size(ctx context.Context, b Bucket, digest string) (int64, error) {
	s.mu.Lock()
	size, known := s.sizes[digest]
	s.mu.Unlock()
	if known {
		return size, nil
	}
	key := blobKey(digest)
	found := false
	if err := b.each(ctx, key, func(object s3.Object) bool {
		size, found = object.Size, object.Key == key
		return !found
	}); err != nil {
		return 0, err
	}
	if !found {
		return 0, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sizes == nil {
		s.sizes = map[string]int64{}
	}
	s.sizes[digest] = size
	return size, nil
}

// Named are the digests that a manifest names. The sizes that it claims are
// not read.
func Named(body []byte) ([]string, error) {
	type descriptor struct {
		Digest string `json:"digest"`
	}
	var manifest struct {
		Config    descriptor   `json:"config"`
		Layers    []descriptor `json:"layers"`
		Manifests []descriptor `json:"manifests"`
	}
	// What the registry took and is no JSON of this shape names nothing.
	var broken *json.SyntaxError
	var mistyped *json.UnmarshalTypeError
	if err := json.Unmarshal(body, &manifest); err != nil && !errors.As(err, &broken) && !errors.As(err, &mistyped) {
		return nil, err
	}
	var named []string
	for _, found := range slices.Concat([]descriptor{manifest.Config}, manifest.Layers, manifest.Manifests) {
		if digestForm.MatchString(found.Digest) {
			named = append(named, found.Digest)
		}
	}
	return named, nil
}

func (s *Scanner) names(ctx context.Context, b Bucket, digest string) ([]string, error) {
	s.mu.Lock()
	named, known := s.named[digest]
	s.mu.Unlock()
	if known {
		return named, nil
	}
	body, err := b.get(ctx, blobKey(digest))
	if err != nil || body == nil {
		return nil, err
	}
	if named, err = Named(body); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.named == nil {
		s.named = map[string][]string{}
	}
	s.named[digest] = named
	return named, nil
}

// linksUnder has the links of each repository under the prefix.
func (b Bucket) linksUnder(ctx context.Context, prefix string) (map[string]*links, error) {
	found := map[string]*links{}
	err := b.each(ctx, prefix, func(object s3.Object) bool {
		repository, kind, value := parse(strings.TrimPrefix(object.Key, prefix))
		if kind == "" || (kind != "tag" && !digestForm.MatchString(value)) {
			return true
		}
		held := found[repository]
		if held == nil {
			held = &links{layers: map[string]bool{}, revisions: map[string]bool{}, written: map[string]time.Time{}, tags: map[string]s3.Object{}}
			found[repository] = held
		}
		if kind != "tag" && object.Modified.After(held.written[value]) {
			held.written[value] = object.Modified
		}
		switch kind {
		case "layer":
			held.layers[value] = true
		case "revision":
			held.revisions[value] = true
		case "tag":
			held.tags[value] = object
		}
		return true
	})
	return found, err
}

// count adds the size of each digest of the links that counts: one that a
// manifest under the prefix names, and one without a manifest that was written
// after the last collection. The collector removed the older ones and leaves
// their links. A digest of also counts when it has a link, however old.
func (s *Scanner) count(ctx context.Context, b Bucket, found map[string]*links, collected time.Time, sizes map[string]int64, also ...string) error {
	named := map[string]bool{}
	if !collected.IsZero() {
		for _, held := range found {
			for digest := range held.revisions {
				next, err := s.names(ctx, b, digest)
				if err != nil {
					return err
				}
				named[digest] = true
				for _, one := range next {
					named[one] = true
				}
			}
		}
	}
	for _, digest := range also {
		named[digest] = true
	}
	for _, held := range found {
		for digest, written := range held.written {
			if !collected.IsZero() && !named[digest] && !written.After(collected) {
				continue
			}
			size, err := s.size(ctx, b, digest)
			if err != nil {
				return err
			}
			sizes[digest] = size
		}
	}
	return nil
}

// Stored is the real size of each digest that counts under the prefix, as
// Inventory.Blobs of a scan, without reading a tag. also are the digests that
// a manifest names which is not stored yet.
func (s *Scanner) Stored(ctx context.Context, b Bucket, prefix string, collected time.Time, also ...string) (map[string]int64, error) {
	if err := inRepositories(prefix); err != nil {
		return nil, err
	}
	found, err := b.linksUnder(ctx, prefix)
	if err != nil {
		return nil, err
	}
	sizes := map[string]int64{}
	return sizes, s.count(ctx, b, found, collected, sizes, also...)
}

// Scan reads what the prefix holds. The prefix is Repositories, at least one
// path component and a slash. collected is when the last garbage collection
// started that succeeded, zero when none has.
func (s *Scanner) Scan(ctx context.Context, b Bucket, prefix string, collected time.Time) (Inventory, error) {
	if err := inRepositories(prefix); err != nil {
		return Inventory{}, err
	}
	found, err := b.linksUnder(ctx, prefix)
	if err != nil {
		return Inventory{}, err
	}
	s.keep(prefix, found)
	inventory := Inventory{Blobs: map[string]int64{}}
	if err := s.count(ctx, b, found, collected, inventory.Blobs); err != nil {
		return Inventory{}, err
	}
	for _, name := range slices.Sorted(maps.Keys(found)) {
		held := found[name]
		if len(held.revisions) == 0 {
			continue
		}
		repository, err := s.repository(ctx, b, prefix, name, held, inventory.Blobs)
		if err != nil {
			return Inventory{}, err
		}
		inventory.Repositories = append(inventory.Repositories, repository)
	}
	return inventory, nil
}

func (s *Scanner) repository(ctx context.Context, b Bucket, prefix, name string, held *links, sizes map[string]int64) (Repository, error) {
	repository := Repository{Name: name}
	tagged := map[string]bool{}
	for _, tag := range slices.Sorted(maps.Keys(held.tags)) {
		object := held.tags[tag]
		digest, err := s.tagged(ctx, b, prefix, object)
		if err != nil {
			return Repository{}, err
		}
		// A tag whose manifest is deleted names no image.
		if !held.revisions[digest] {
			continue
		}
		// What the image holds of this repository, each blob once.
		image := map[string]bool{}
		queue := []string{digest}
		var total int64
		for len(queue) > 0 {
			next := queue[0]
			queue = queue[1:]
			if image[next] || !(held.layers[next] || held.revisions[next]) {
				continue
			}
			image[next] = true
			total += sizes[next]
			if !held.revisions[next] {
				continue
			}
			tagged[next] = true
			named, err := s.names(ctx, b, next)
			if err != nil {
				return Repository{}, err
			}
			queue = append(queue, named...)
		}
		repository.Tags = append(repository.Tags, Tag{Name: tag, Digest: digest, PushedAt: object.Modified, SizeBytes: total})
	}
	for _, digest := range slices.Sorted(maps.Keys(held.revisions)) {
		if !tagged[digest] {
			repository.Untagged = append(repository.Untagged, digest)
		}
	}
	return repository, nil
}
