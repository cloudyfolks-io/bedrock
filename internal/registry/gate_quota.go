package registry

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	registryv1 "github.com/cloudyfolks-io/bedrock/api/registry/v1alpha1"
)

const (
	// Distribution takes no larger manifest.
	maxManifest = 4 << 20
	// Counting a large Registry for the first time takes a while.
	countDeadline = time.Minute
)

var errOverQuota = errors.New("the upload does not fit")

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
// answers the request itself when it does not return one. A deletion is never
// held to them.
func (g *gate) admit(w http.ResponseWriter, r *http.Request, namespace string) (*http.Request, bool) {
	if g.config.Cluster == nil || r.Method == http.MethodDelete {
		return r, true
	}
	unchecked := func(err error, what string) (*http.Request, bool) {
		logf.FromContext(r.Context()).WithName("registry-gate").Error(err, what)
		refuse(w, http.StatusServiceUnavailable, "UNAVAILABLE", "the registry cannot check the storage limit now")
		return nil, false
	}
	project, name, _ := strings.Cut(namespace, "/")
	var registry registryv1.Registry
	if err := g.config.Cluster.Get(r.Context(), client.ObjectKey{Namespace: project, Name: name}, &registry); err != nil {
		return unchecked(err, "read the Registry of a write")
	}
	held, err := allowanceOf(r.Context(), g.config.Cluster, &registry)
	if err != nil {
		return unchecked(err, "read the storage limits of a write")
	}
	if !held.limited() {
		return r, true
	}
	if held.refusal != "" {
		deny(w, r, noPush(held.refusal))
		return nil, false
	}
	if manifestPath.MatchString(r.URL.Path) {
		body, err := io.ReadAll(io.LimitReader(r.Body, maxManifest+1))
		if err != nil {
			refuse(w, http.StatusBadRequest, "MANIFEST_INVALID", "the manifest cannot be read")
			return nil, false
		}
		if len(body) > maxManifest {
			refuse(w, http.StatusRequestEntityTooLarge, "MANIFEST_INVALID", "a manifest holds at most 4 MiB")
			return nil, false
		}
		// The layers of this push are stored by now, and the status may not
		// have them yet.
		ctx, cancel := context.WithTimeout(r.Context(), countDeadline)
		defer cancel()
		stored, err := g.config.Stored(ctx, namespace)
		if err != nil {
			return unchecked(err, "count what the registry stores")
		}
		var used int64
		for _, size := range stored {
			used += size
		}
		sum := sha256.Sum256(body)
		if _, ok := stored["sha256:"+hex.EncodeToString(sum[:])]; !ok {
			used += int64(len(body))
		}
		if b, over := held.exceeded(used); over {
			deny(w, r, b.overWith(used))
			return nil, false
		}
		r = r.Clone(r.Context())
		r.Body, r.ContentLength, r.TransferEncoding = io.NopCloser(bytes.NewReader(body)), int64(len(body)), nil
		return r, true
	}
	// An upload is held to what the status says, so that one more chunk does
	// not list the bucket. The manifest of the image is counted again.
	if b, ok := held.reached(held.used); ok {
		deny(w, r, b.full(held.used))
		return nil, false
	}
	b, room := held.tightest()
	offset := uploadOffset(r.URL.Query().Get("_state"))
	if offset > room || r.ContentLength > room-offset {
		deny(w, r, b.tooLarge(held.used))
		return nil, false
	}
	body := &capped{ReadCloser: r.Body, left: room - offset, message: b.tooLarge(held.used)}
	r = r.WithContext(context.WithValue(r.Context(), cappedKey{}, body))
	r.Body = body
	return r, true
}

