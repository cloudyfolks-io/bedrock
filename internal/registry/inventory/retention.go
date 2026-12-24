package inventory

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/cloudyfolks-io/bedrock/internal/objectstorage/s3"
)

// TagLink is the current link of a tag.
type TagLink struct {
	Digest string
	// Written is when the tag was pushed last.
	Written time.Time
}

// Manifest is what the retention rules need of a stored manifest.
type Manifest struct {
	// Written is when the manifest was pushed last.
	Written time.Time
	// Children are the manifests that an image index names.
	Children []string
	// Subject is the manifest that this one refers to.
	Subject string
	// Unread says that the manifest cannot be read, so what it names is not
	// known.
	Unread bool
}

// Contents are the tags and the manifests of one repository.
type Contents struct {
	Tags      map[string]TagLink
	Manifests map[string]Manifest
}

// Contents reads the repositories under the prefix, by their names relative to
// it. With only set, it reads that one repository.
func (s *Scanner) Contents(ctx context.Context, b Bucket, prefix, only string) (map[string]Contents, error) {
	found, err := b.manifestLinks(ctx, prefix, only)
	if err != nil {
		return nil, err
	}
	contents := map[string]Contents{}
	for name, held := range found {
		repository := Contents{Tags: map[string]TagLink{}, Manifests: map[string]Manifest{}}
		for tag, object := range held.tags {
			digest, err := s.current(ctx, b, prefix, object)
			if err != nil {
				return nil, err
			}
			if digest != "" {
				repository.Tags[tag] = TagLink{Digest: digest, Written: object.Modified}
			}
		}
		for digest := range held.revisions {
			manifest, err := s.manifest(ctx, b, digest)
			if err != nil {
				return nil, err
			}
			manifest.Written = held.written[digest]
			repository.Manifests[digest] = manifest
		}
		contents[name] = repository
	}
	return contents, nil
}

// TagTimes is when each tag of a repository was pushed, without reading the
// tags.
func (b Bucket) TagTimes(ctx context.Context, prefix, repository string) (map[string]time.Time, error) {
	found, err := b.manifestLinks(ctx, prefix, repository)
	if err != nil {
		return nil, err
	}
	times := map[string]time.Time{}
	if held := found[repository]; held != nil {
		for tag, object := range held.tags {
			times[tag] = object.Modified
		}
	}
	return times, nil
}

func (b Bucket) manifestLinks(ctx context.Context, prefix, only string) (map[string]*links, error) {
	if err := inRepositories(prefix); err != nil {
		return nil, err
	}
	listed := prefix
	if only != "" {
		listed += only + "/_manifests/"
	}
	found := map[string]*links{}
	err := b.each(ctx, listed, func(object s3.Object) bool {
		repository, kind, value := parse(strings.TrimPrefix(object.Key, prefix))
		if (kind != "tag" && kind != "revision") || (kind == "revision" && !digestForm.MatchString(value)) {
			return true
		}
		held := found[repository]
		if held == nil {
			held = &links{revisions: map[string]bool{}, written: map[string]time.Time{}, tags: map[string]s3.Object{}}
			found[repository] = held
		}
		if kind == "tag" {
			held.tags[value] = object
			return true
		}
		held.revisions[value], held.written[value] = true, object.Modified
		return true
	})
	return found, err
}

// current is tagged for a caller that did not list the whole prefix: what was
// read of a link that was written again since is dropped.
func (s *Scanner) current(ctx context.Context, b Bucket, prefix string, object s3.Object) (string, error) {
	s.mu.Lock()
	if s.tags == nil {
		s.tags = map[string]map[string]tagLink{}
	}
	if s.tags[prefix] == nil {
		s.tags[prefix] = map[string]tagLink{}
	}
	if link, ok := s.tags[prefix][object.Key]; ok && !link.modified.Equal(object.Modified) {
		delete(s.tags[prefix], object.Key)
	}
	s.mu.Unlock()
	digest, err := s.tagged(ctx, b, prefix, object)
	if err != nil || !digestForm.MatchString(digest) {
		return "", err
	}
	return digest, nil
}

func (s *Scanner) manifest(ctx context.Context, b Bucket, digest string) (Manifest, error) {
	s.mu.Lock()
	manifest, known := s.manifests[digest]
	s.mu.Unlock()
	if known {
		return manifest, nil
	}
	body, err := b.get(ctx, blobKey(digest))
	if err != nil {
		return Manifest{}, err
	}
	type descriptor struct {
		Digest string `json:"digest"`
	}
	var stored struct {
		Manifests []descriptor `json:"manifests"`
		Subject   *descriptor  `json:"subject"`
	}
	if body == nil || json.Unmarshal(body, &stored) != nil {
		return Manifest{Unread: true}, nil
	}
	for _, child := range stored.Manifests {
		manifest.Children = append(manifest.Children, child.Digest)
	}
	if stored.Subject != nil {
		manifest.Subject = stored.Subject.Digest
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.manifests == nil {
		s.manifests = map[string]Manifest{}
	}
	s.manifests[digest] = manifest
	return manifest, nil
}
