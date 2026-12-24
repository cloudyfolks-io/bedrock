package registry

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	registryv1 "github.com/cloudyfolks-io/bedrock/api/registry/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/registry/inventory"
)

const (
	// Distribution takes no larger manifest.
	maxManifest = 4 << 20
	// Counting a large Registry for the first time takes a while.
	countDeadline = time.Minute
	// Each holds its manifest, so this bounds the memory of the gate.
	manifestsAtOnce            = 8
	manifestsAtOncePerRegistry = 2
	// docker sends five layers at a time. What all of these may hold is
	// bounded by this many times the limit.
	maxUploads = 100
)

var errOverQuota = errors.New("the upload does not fit")

var tooManyUploads = fmt.Sprintf("the Registry has %d unfinished uploads; finish or cancel them, or wait a day until the registry removes them", maxUploads)

// A manifest is small: a client that sends it more slowly holds a slot.
var manifestDeadline = 30 * time.Second

type cappedKey struct{}

// capped is the body of an upload that may hold only so many bytes. One that
// holds more never reaches the registry whole.
type capped struct {
	io.ReadCloser
	left    int64
	over    atomic.Bool
	message string
}

func (c *capped) Read(p []byte) (int, error) {
	n, err := c.ReadCloser.Read(p)
	if int64(n) > c.left {
		c.over.Store(true)
		// A client that cannot send the rest does not read the answer.
		_, _ = io.Copy(io.Discard, c.ReadCloser)
		return 0, errOverQuota
	}
	c.left -= int64(n)
	return n, err
}

func deny(w http.ResponseWriter, r *http.Request, message string) {
	if !strings.EqualFold(r.Header.Get("Expect"), "100-continue") {
		_, _ = io.Copy(io.Discard, r.Body)
	}
	refuse(w, http.StatusForbidden, "DENIED", message)
}

// admit holds a write that stores something to the limits of its Registry. It
// answers the request itself when it does not let it pass. done is called when
// the registry has answered. A deletion is never held to the limits.
func (g *gate) admit(w http.ResponseWriter, r *http.Request, namespace string) (*http.Request, func(), bool) {
	nothing := func() {}
	if g.config.Cluster == nil || r.Method == http.MethodDelete {
		return r, nothing, true
	}
	project, name, _ := strings.Cut(namespace, "/")
	var registry registryv1.Registry
	if err := g.config.Cluster.Get(r.Context(), client.ObjectKey{Namespace: project, Name: name}, &registry); err != nil {
		unchecked(w, r, err, "read the Registry of a write")
		return nil, nil, false
	}
	held, err := allowanceOf(r.Context(), g.config.Cluster, &registry)
	if err != nil {
		unchecked(w, r, err, "read the storage limits of a write")
		return nil, nil, false
	}
	if !held.limited() {
		return r, nothing, true
	}
	if held.refusal != "" {
		deny(w, r, noPush(held.refusal))
		return nil, nil, false
	}
	if manifestPath.MatchString(r.URL.Path) {
		return g.admitManifest(w, r, namespace, held)
	}
	// An upload starts and runs by what the status says, so that one more chunk
	// does not list the bucket. What ends it is counted again.
	if b, ok := held.reached(held.used); ok {
		deny(w, r, b.full(held.used))
		return nil, nil, false
	}
	if r.Method == http.MethodPost {
		return g.admitSession(w, r, namespace)
	}
	b, room := held.tightest()
	offset := uploadOffset(r.URL.Query().Get("_state"))
	if offset > room || r.ContentLength > room-offset {
		deny(w, r, b.tooLarge(held.used))
		return nil, nil, false
	}
	done := nothing
	if r.Method == http.MethodPut {
		// A body without a length can take all the room that is left.
		size := room
		if r.ContentLength >= 0 {
			size = offset + r.ContentLength
		}
		before, after, release, err := g.count(r.Context(), namespace, map[string]int64{r.URL.Query().Get("digest"): size})
		if err != nil {
			unchecked(w, r, err, "count what the registry stores")
			return nil, nil, false
		}
		if b, over := held.exceeded(after); over {
			release()
			deny(w, r, b.tooLarge(before))
			return nil, nil, false
		}
		done = release
	}
	body := &capped{ReadCloser: r.Body, left: room - offset, message: b.tooLarge(held.used)}
	r = r.WithContext(context.WithValue(r.Context(), cappedKey{}, body))
	r.Body = body
	return r, done, true
}

// admitSession holds down the uploads of a Registry that are not finished: what
// they hold counts against no limit until they end.
func (g *gate) admitSession(w http.ResponseWriter, r *http.Request, namespace string) (*http.Request, func(), bool) {
	ctx, cancel := context.WithTimeout(r.Context(), countDeadline)
	defer cancel()
	starting, release, err := g.config.Reserve(ctx, namespace+"/uploads", nil)
	if err != nil {
		unchecked(w, r, err, "reserve an upload")
		return nil, nil, false
	}
	open, err := g.config.Uploads(ctx, namespace)
	if err != nil {
		release()
		unchecked(w, r, err, "count the unfinished uploads")
		return nil, nil, false
	}
	if open+len(starting) >= maxUploads {
		release()
		deny(w, r, tooManyUploads)
		return nil, nil, false
	}
	return r, release, true
}

// admitManifest holds the manifest in memory while it counts, so only a few run
// at once.
func (g *gate) admitManifest(w http.ResponseWriter, r *http.Request, namespace string, held allowance) (*http.Request, func(), bool) {
	free, ok := g.manifests.take(r.Context(), namespace)
	if !ok {
		if !strings.EqualFold(r.Header.Get("Expect"), "100-continue") {
			_, _ = io.Copy(io.Discard, r.Body)
		}
		refuse(w, http.StatusTooManyRequests, "TOOMANYREQUESTS", "too many manifests are pushed at once; try again")
		return nil, nil, false
	}
	admitted := false
	defer func() {
		if !admitted {
			free()
		}
	}()
	control := http.NewResponseController(w)
	_ = control.SetReadDeadline(time.Now().Add(manifestDeadline))
	body, err := io.ReadAll(io.LimitReader(r.Body, maxManifest+1))
	if err != nil {
		// The deadline stays: the server would wait for the rest of the body.
		refuse(w, http.StatusBadRequest, "MANIFEST_INVALID", "the manifest cannot be read")
		return nil, nil, false
	}
	_ = control.SetReadDeadline(time.Time{})
	if len(body) > maxManifest {
		refuse(w, http.StatusRequestEntityTooLarge, "MANIFEST_INVALID", "a manifest holds at most 4 MiB")
		return nil, nil, false
	}
	named, err := inventory.Named(body)
	if err != nil {
		refuse(w, http.StatusBadRequest, "MANIFEST_INVALID", "the manifest cannot be read")
		return nil, nil, false
	}
	// A layer that it names counts again from now on, also one that a garbage
	// collection ago nothing named.
	adds := map[string]int64{}
	for _, digest := range named {
		adds[digest] = 0
	}
	sum := sha256.Sum256(body)
	adds["sha256:"+hex.EncodeToString(sum[:])] = int64(len(body))
	_, after, release, err := g.count(r.Context(), namespace, adds)
	if err != nil {
		unchecked(w, r, err, "count what the registry stores")
		return nil, nil, false
	}
	if b, over := held.exceeded(after); over {
		release()
		deny(w, r, b.overWith(after))
		return nil, nil, false
	}
	admitted = true
	r = r.Clone(r.Context())
	r.Body, r.ContentLength, r.TransferEncoding = io.NopCloser(bytes.NewReader(body)), int64(len(body)), nil
	return r, func() { release(); free() }, true
}

// count is what the Registry stores when the other writes that run are done,
// before and after the one that adds. It reserves that until release is called.
func (g *gate) count(ctx context.Context, namespace string, adds map[string]int64) (before, after int64, release func(), err error) {
	ctx, cancel := context.WithTimeout(ctx, countDeadline)
	defer cancel()
	others, release, err := g.config.Reserve(ctx, namespace+"/blobs", adds)
	if err != nil {
		return 0, 0, nil, err
	}
	// The sizes of what is on its way, and the digests of what a manifest only
	// names.
	coming := map[string]int64{}
	var named []string
	for _, other := range others {
		for digest, size := range other {
			coming[digest] = max(coming[digest], size)
		}
	}
	for digest, size := range coming {
		if size == 0 {
			named = append(named, digest)
		}
	}
	for digest, size := range adds {
		if size == 0 {
			named = append(named, digest)
		}
	}
	stored, err := g.config.Stored(ctx, namespace, named...)
	if err != nil {
		release()
		return 0, 0, nil, err
	}
	for _, size := range stored {
		before += size
	}
	for digest, size := range coming {
		if _, ok := stored[digest]; !ok {
			before += size
		}
	}
	after = before
	for digest, size := range adds {
		if _, ok := stored[digest]; !ok {
			after += max(size-coming[digest], 0)
		}
	}
	return before, after, release, nil
}

func unchecked(w http.ResponseWriter, r *http.Request, err error, what string) {
	logf.FromContext(r.Context()).WithName("registry-gate").Error(err, what)
	refuse(w, http.StatusServiceUnavailable, "UNAVAILABLE", "the registry cannot check the storage limit now")
}

// slots lets a few hold one at a time, and each namespace fewer, so that one
// cannot shut out the others.
type slots struct {
	total chan struct{}
	each  sync.Map
}

func (s *slots) take(ctx context.Context, namespace string) (func(), bool) {
	ctx, cancel := context.WithTimeout(ctx, countDeadline)
	defer cancel()
	held, _ := s.each.LoadOrStore(namespace, make(chan struct{}, manifestsAtOncePerRegistry))
	own := held.(chan struct{})
	select {
	case own <- struct{}{}:
	case <-ctx.Done():
		return nil, false
	}
	select {
	case s.total <- struct{}{}:
	case <-ctx.Done():
		<-own
		return nil, false
	}
	return func() { <-s.total; <-own }, true
}
