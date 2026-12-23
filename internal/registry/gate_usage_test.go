package registry

import (
	"context"
	"crypto/ed25519"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ktypes "k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/cloudyfolks-io/bedrock/internal/registry/token"
)

type owners struct {
	mu      sync.Mutex
	uids    map[string]ktypes.UID
	written []ktypes.UID
	fail    error
}

func (o *owners) owner(_ context.Context, path string) (ktypes.UID, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.uids[path], o.fail
}

func (o *owners) mark(_ context.Context, uid ktypes.UID) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.written = append(o.written, uid)
	return nil
}

func (o *owners) set(path string, uid ktypes.UID) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.uids[path] = uid
}

func (o *owners) marks() []ktypes.UID {
	o.mu.Lock()
	defer o.mu.Unlock()
	marks := o.written
	o.written = nil
	return marks
}

func usageGate(t *testing.T, o *owners, upstream http.HandlerFunc) (string, string) {
	t.Helper()
	public, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	jwks, err := token.JWKS(public)
	if err != nil {
		t.Fatal(err)
	}
	backend := httptest.NewServer(upstream)
	t.Cleanup(backend.Close)
	target, err := url.Parse(backend.URL)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(NewGate(GateConfig{
		Upstream: target, JWKSFile: writeFileIn(t, t.TempDir(), JWKSFile, string(jwks)), Realm: "https://registry.example.com/token",
		Tokens: http.NotFoundHandler(), Owner: o.owner, Written: o.mark, Recheck: 10 * time.Millisecond,
	}))
	t.Cleanup(server.Close)
	return server.URL, "Bearer " + signedToken(t, private, "acme/images/app", "acme/gone/app", "seed/app")
}

func TestGateTakesWritesOnlyForAPathThatARegistryOwnsAndMarksThem(t *testing.T) {
	o := &owners{uids: map[string]ktypes.UID{"acme/images": "reg-a"}}
	reached := 0
	gate, bearer := usageGate(t, o, func(w http.ResponseWriter, r *http.Request) {
		reached++
		switch {
		case strings.HasSuffix(r.URL.Path, "/refused"):
			w.WriteHeader(http.StatusForbidden)
		case r.Method == http.MethodPut || r.URL.Query().Has("mount"):
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/uploads/"):
			// Distribution answers a cancelled upload so.
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusAccepted)
		}
	})
	call := func(method, path, authorization string) int {
		t.Helper()
		reached = 0
		req, err := http.NewRequestWithContext(t.Context(), method, gate+path, strings.NewReader("data"))
		if err != nil {
			t.Fatal(err)
		}
		if authorization != "" {
			req.Header.Set("Authorization", authorization)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		return resp.StatusCode
	}
	digest := "sha256:" + strings.Repeat("a", 64)
	for _, write := range []struct {
		method, path string
		marked       bool
	}{
		{http.MethodPut, "/v2/acme/images/app/manifests/v1", true},
		{http.MethodPut, "/v2/acme/images/app/blobs/uploads/0b6c?digest=" + digest, true},
		{http.MethodPost, "/v2/acme/images/app/blobs/uploads/?mount=" + digest + "&from=acme/images/base", true},
		{http.MethodDelete, "/v2/acme/images/app/manifests/" + digest, true},
		{http.MethodPost, "/v2/acme/images/app/blobs/uploads/", false},
		{http.MethodPatch, "/v2/acme/images/app/blobs/uploads/0b6c", false},
		{http.MethodDelete, "/v2/acme/images/app/blobs/uploads/0b6c", false},
		{http.MethodPut, "/v2/acme/images/app/manifests/refused", false},
		{http.MethodPut, "/v2/seed/app/manifests/v1", false},
	} {
		if status := call(write.method, write.path, bearer); reached != 1 {
			t.Fatalf("%s %s: HTTP %d", write.method, write.path, status)
		}
		want := []ktypes.UID(nil)
		if write.marked {
			want = []ktypes.UID{"reg-a"}
		}
		if got := o.marks(); !slices.Equal(got, want) {
			t.Errorf("%s %s: marks %q", write.method, write.path, got)
		}
	}

	// A token names a path. Its Registry can be gone, or not have it yet.
	if status := call(http.MethodPut, "/v2/acme/gone/app/manifests/v1", bearer); status != http.StatusForbidden || reached != 0 {
		t.Errorf("a path without a Registry: HTTP %d, %d requests", status, reached)
	}
	// Without a token the registry answers with its challenge.
	if call(http.MethodPut, "/v2/acme/gone/app/manifests/v1", ""); reached != 1 {
		t.Error("a write without a token did not reach the registry")
	}
	// Whether a path has a Registry is not told to a token that may not write there.
	for _, probe := range []struct{ method, path string }{
		{http.MethodPut, "/v2/acme/images/other/manifests/v1"},
		{http.MethodPut, "/v2/acme/unknown/app/manifests/v1"},
		{http.MethodPost, "/v2/globex/images/app/blobs/uploads/"},
		{http.MethodDelete, "/v2/acme/unknown/app/manifests/" + digest},
	} {
		if status := call(probe.method, probe.path, bearer); status != http.StatusUnauthorized || reached != 0 {
			t.Errorf("%s %s without access: HTTP %d, %d requests", probe.method, probe.path, status, reached)
		}
	}
	o.fail = errors.New("no cache")
	if status := call(http.MethodPut, "/v2/acme/images/app/manifests/v1", bearer); status != http.StatusServiceUnavailable || reached != 0 {
		t.Errorf("a failed lookup: HTTP %d, %d requests", status, reached)
	}
}

func TestGateCutsAnUploadWhenItsRegistryGoes(t *testing.T) {
	o := &owners{uids: map[string]ktypes.UID{"acme/images": "reg-a"}}
	started, ended := make(chan struct{}), make(chan error, 1)
	gate, bearer := usageGate(t, o, func(w http.ResponseWriter, r *http.Request) {
		first := make([]byte, 1)
		if _, err := r.Body.Read(first); err != nil {
			ended <- err
			return
		}
		close(started)
		_, err := io.Copy(io.Discard, r.Body)
		ended <- err
		w.WriteHeader(http.StatusCreated)
	})
	body, writer := io.Pipe()
	t.Cleanup(func() { _ = writer.Close() })
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPut, gate+"/v2/acme/images/app/blobs/uploads/0b6c", body)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", bearer)
	status := make(chan int, 1)
	go func() {
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			status <- 0
			return
		}
		defer resp.Body.Close()
		status <- resp.StatusCode
	}()
	if _, err := writer.Write([]byte("first part")); err != nil {
		t.Fatal(err)
	}
	<-started
	// A new Registry of the same name is not the one that the token is for.
	o.set("acme/images", "reg-b")
	select {
	case err := <-ended:
		if err == nil {
			t.Fatal("the registry got the upload as complete")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the upload goes on")
	}
	_ = writer.Close()
	if got := <-status; got == http.StatusCreated {
		t.Fatalf("HTTP %d", got)
	}
	if marks := o.marks(); len(marks) != 0 {
		t.Fatalf("marks %q", marks)
	}
}

func TestDirectoryNamesTheOwnerOfAPathAndAWriteIsMarked(t *testing.T) {
	old := deleting("images", "acme/images", false)
	old.Namespace, old.Status.Path = "globex", "globex/images"
	state := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: Namespace, Name: StateConfigMap}}
	cluster := fakeCluster(t, nil, registry("acme", "images", "reg-a"), old, state)
	directory := &Directory{Reader: cluster}
	for path, want := range map[string]ktypes.UID{"acme/images": "reg-a", "globex/images": "", "acme/none": "", "seed": "", "": ""} {
		if got, err := directory.Owner(t.Context(), path); err != nil || got != want {
			t.Errorf("%q: %q %v", path, got, err)
		}
	}
	mark := MarkWritten(cluster)
	read := func() map[string]string {
		t.Helper()
		var live corev1.ConfigMap
		if err := cluster.Get(t.Context(), client.ObjectKeyFromObject(state), &live); err != nil {
			t.Fatal(err)
		}
		return live.Data
	}
	if err := mark(t.Context(), "reg-a"); err != nil {
		t.Fatal(err)
	}
	first := read()["reg-a"]
	if err := mark(t.Context(), "reg-a"); err != nil {
		t.Fatal(err)
	}
	if second := read()["reg-a"]; first == "" || second == first {
		t.Fatalf("marks %q and %q", first, second)
	}
}
