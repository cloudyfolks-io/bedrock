// Package inventorytest serves the bucket of a registry from memory, with the
// layout that Distribution writes.
package inventorytest

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cloudyfolks-io/bedrock/internal/objectstorage/s3"
	"github.com/cloudyfolks-io/bedrock/internal/registry/inventory"
)

// Name is the name of the bucket.
const Name = "bedrock-registry"

type object struct {
	body     string
	modified time.Time
}

// Bucket is an S3 bucket in memory.
type Bucket struct {
	URL string

	mu      sync.Mutex
	objects map[string]object
	clock   time.Time
	down    bool
	calls   []string
	uploads []s3.Upload
}

// New serves an empty bucket until the test ends.
func New(t testing.TB) *Bucket {
	b := &Bucket{objects: map[string]object{}, clock: time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC)}
	server := httptest.NewServer(b)
	t.Cleanup(server.Close)
	b.URL = server.URL
	return b
}

// Put writes an object. Each write is one minute after the one before.
func (b *Bucket) Put(key, body string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.clock = b.clock.Add(time.Minute)
	b.objects[key] = object{body: body, modified: b.clock}
}

// Now is the time of the last write.
func (b *Bucket) Now() time.Time {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.clock
}

// Advance moves the time of the writes on.
func (b *Bucket) Advance(by time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.clock = b.clock.Add(by)
}

// Delete removes an object.
func (b *Bucket) Delete(key string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.objects, key)
}

// Body is the content of an object.
func (b *Bucket) Body(key string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.objects[key].body
}

// Keys are the keys under a prefix, sorted.
func (b *Bucket) Keys(prefix string) []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.keys(prefix)
}

func (b *Bucket) keys(prefix string) []string {
	var keys []string
	for key := range b.objects {
		if strings.HasPrefix(key, prefix) {
			keys = append(keys, key)
		}
	}
	slices.Sort(keys)
	return keys
}

// Start begins a multipart upload that stays unfinished.
func (b *Bucket) Start(key, id string, initiated time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.uploads = append(b.uploads, s3.Upload{Key: key, ID: id, Initiated: initiated})
}

// Unfinished are the IDs of the unfinished multipart uploads.
func (b *Bucket) Unfinished() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	var ids []string
	for _, upload := range b.uploads {
		ids = append(ids, upload.ID)
	}
	return ids
}

// SetDown makes every request fail, or work again.
func (b *Bucket) SetDown(down bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.down = down
}

// Calls are the requests so far, as "METHOD path?query".
func (b *Bucket) Calls() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.calls)
}

// Digest is the digest of a content.
func Digest(content string) string {
	sum := sha256.Sum256([]byte(content))
	return "sha256:" + hex.EncodeToString(sum[:])
}

func split(digest string) (string, string) {
	algorithm, encoded, _ := strings.Cut(digest, ":")
	return algorithm, encoded
}

// BlobKey is the key of the content of a blob.
func BlobKey(digest string) string {
	algorithm, encoded := split(digest)
	return inventory.Root + "blobs/" + algorithm + "/" + encoded[:2] + "/" + encoded + "/data"
}

func repositoryKey(repository string) string {
	return inventory.Repositories + repository + "/"
}

// Blob stores a blob and links it to a repository, as an upload does.
func (b *Bucket) Blob(repository, content string) string {
	digest := Digest(content)
	algorithm, encoded := split(digest)
	b.Put(BlobKey(digest), content)
	b.Put(repositoryKey(repository)+"_layers/"+algorithm+"/"+encoded+"/link", digest)
	return digest
}

func (b *Bucket) manifest(repository string, body any) string {
	raw, err := json.Marshal(body)
	if err != nil {
		panic(err)
	}
	digest := Digest(string(raw))
	algorithm, encoded := split(digest)
	b.Put(BlobKey(digest), string(raw))
	b.Put(repositoryKey(repository)+"_manifests/revisions/"+algorithm+"/"+encoded+"/link", digest)
	return digest
}

type descriptor struct {
	Digest string `json:"digest"`
	Size   int64  `json:"size"`
}

// Image stores an image manifest. It claims a size of one byte for each blob,
// which no reader may trust.
func (b *Bucket) Image(repository, config string, layers ...string) string {
	body := map[string]any{"schemaVersion": 2, "config": descriptor{Digest: config, Size: 1}}
	described := []descriptor{}
	for _, layer := range layers {
		described = append(described, descriptor{Digest: layer, Size: 1})
	}
	body["layers"] = described
	return b.manifest(repository, body)
}

// Index stores an image index.
func (b *Bucket) Index(repository string, manifests ...string) string {
	described := []descriptor{}
	for _, manifest := range manifests {
		described = append(described, descriptor{Digest: manifest, Size: 1})
	}
	return b.manifest(repository, map[string]any{"schemaVersion": 2, "manifests": described})
}

// Tag points a tag at a manifest.
func (b *Bucket) Tag(repository, tag, digest string) {
	b.Put(repositoryKey(repository)+"_manifests/tags/"+tag+"/current/link", digest)
}

// Size is the size of the content of a blob.
func (b *Bucket) Size(digest string) int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return int64(len(b.objects[BlobKey(digest)].body))
}

func (b *Bucket) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.calls = append(b.calls, r.Method+" "+r.URL.RequestURI())
	fail := func(status int, code string) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, "<Error><Code>"+code+"</Code></Error>")
	}
	if b.down {
		fail(http.StatusServiceUnavailable, "SlowDown")
		return
	}
	bucket, key, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	if bucket != Name {
		fail(http.StatusNotFound, "NoSuchBucket")
		return
	}
	query := r.URL.Query()
	switch {
	case r.Method == http.MethodPut && key != "":
		body, err := io.ReadAll(r.Body)
		if err != nil {
			fail(http.StatusBadRequest, "IncompleteBody")
			return
		}
		b.clock = b.clock.Add(time.Second)
		b.objects[key] = object{body: string(body), modified: b.clock}
	case r.Method == http.MethodGet && query.Has("uploads"):
		_, _ = io.WriteString(w, "<ListMultipartUploadsResult>")
		for _, upload := range b.uploads {
			if strings.HasPrefix(upload.Key, query.Get("prefix")) {
				_, _ = io.WriteString(w, "<Upload><Key>"+upload.Key+"</Key><UploadId>"+upload.ID+"</UploadId><Initiated>"+upload.Initiated.Format(time.RFC3339)+"</Initiated></Upload>")
			}
		}
		_, _ = io.WriteString(w, "</ListMultipartUploadsResult>")
	case r.Method == http.MethodDelete && query.Has("uploadId"):
		b.uploads = slices.DeleteFunc(b.uploads, func(upload s3.Upload) bool { return upload.Key == key && upload.ID == query.Get("uploadId") })
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodGet && key != "":
		stored, ok := b.objects[key]
		if !ok {
			fail(http.StatusNotFound, "NoSuchKey")
			return
		}
		_, _ = io.WriteString(w, stored.body)
	case r.Method == http.MethodGet:
		keys := b.keys(query.Get("prefix"))
		start, _ := strconv.Atoi(query.Get("continuation-token"))
		start = min(start, len(keys))
		end := len(keys)
		if size, err := strconv.Atoi(query.Get("max-keys")); err == nil && size > 0 {
			end = min(end, start+size)
		}
		_, _ = io.WriteString(w, "<ListBucketResult>")
		if end < len(keys) {
			_, _ = io.WriteString(w, "<IsTruncated>true</IsTruncated><NextContinuationToken>"+strconv.Itoa(end)+"</NextContinuationToken>")
		}
		for _, key := range keys[start:end] {
			stored := b.objects[key]
			_, _ = io.WriteString(w, "<Contents><Key>")
			_ = xml.EscapeText(w, []byte(key))
			_, _ = io.WriteString(w, "</Key><Size>"+strconv.Itoa(len(stored.body))+"</Size><LastModified>"+stored.modified.Format(time.RFC3339)+"</LastModified></Contents>")
		}
		_, _ = io.WriteString(w, "</ListBucketResult>")
	case r.Method == http.MethodPost && query.Has("delete"):
		var request struct {
			Keys []string `xml:"Object>Key"`
		}
		if err := xml.NewDecoder(r.Body).Decode(&request); err != nil {
			fail(http.StatusBadRequest, "MalformedXML")
			return
		}
		for _, key := range request.Keys {
			delete(b.objects, key)
		}
		_, _ = io.WriteString(w, "<DeleteResult></DeleteResult>")
	default:
		fail(http.StatusNotImplemented, "NotImplemented")
	}
}
