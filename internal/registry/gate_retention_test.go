package registry

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	ktypes "k8s.io/apimachinery/pkg/types"

	"github.com/cloudyfolks-io/bedrock/internal/objectstorage"
	"github.com/cloudyfolks-io/bedrock/internal/objectstorage/s3"
	"github.com/cloudyfolks-io/bedrock/internal/registry/inventory"
	"github.com/cloudyfolks-io/bedrock/internal/registry/inventory/inventorytest"
)

// Distribution removes every tag of a manifest that is deleted, so no tag may
// be pushed while retention reads the tags and deletes.
func TestGateHoldsAManifestPushWhileRetentionRemoves(t *testing.T) {
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	trust, err := trustOf(map[string][]byte{KeyCurrent: private.Seed()})
	if err != nil {
		t.Fatalf("%v of %x", err, public)
	}
	var reached atomic.Int64
	arrived, answer := make(chan struct{}, 1), make(chan struct{})
	var slow atomic.Bool
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached.Add(1)
		if slow.Load() {
			arrived <- struct{}{}
			<-answer
		}
		w.WriteHeader(http.StatusCreated)
	}))
	t.Cleanup(upstream.Close)
	target, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	bucket := inventorytest.New(t)
	config := CountIn(GateConfig{
		Upstream: target, JWKSFile: writeFileIn(t, t.TempDir(), JWKSFile, string(trust)), Realm: "https://registry.example.com/token",
		Tokens:  http.NotFoundHandler(),
		Owner:   func(context.Context, string) (ktypes.UID, error) { return "reg-a", nil },
		Written: func(context.Context, ktypes.UID) error { return nil },
	}, fakeCluster(t, nil, storeSecret(), registry("acme", "images", "reg-a")), &s3.Client{}, bucket.URL, inventorytest.Name)
	config.RetentionWait = 2 * time.Second
	gate := httptest.NewServer(NewGate(config))
	t.Cleanup(gate.Close)
	bearer := signedToken(t, private, "acme/images/app")
	push := func() (int, string) {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPut, gate.URL+"/v2/acme/images/app/manifests/v1", strings.NewReader("{}"))
		if err != nil {
			t.Error(err)
			return 0, ""
		}
		req.Header.Set("Authorization", "Bearer "+bearer)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Error(err)
			return 0, ""
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(body)
	}
	held := inventory.Bucket{S3: &s3.Client{}, Endpoint: bucket.URL, Region: objectstorage.Region, Name: inventorytest.Name}
	retention := func() (bool, func()) {
		busy, release, err := held.Guard(t.Context(), "acme/images/retention", "acme/images/manifests")
		if err != nil {
			t.Fatal(err)
		}
		return busy, release
	}

	busy, release := retention()
	if busy {
		t.Fatal("nothing is pushed")
	}
	pushed := make(chan int, 1)
	go func() {
		status, _ := push()
		pushed <- status
	}()
	select {
	case status := <-pushed:
		t.Fatalf("a push while retention removes: HTTP %d", status)
	case <-time.After(500 * time.Millisecond):
	}
	if reached.Load() != 0 {
		t.Fatal("the push reached the registry")
	}
	release()
	if status := <-pushed; status != http.StatusCreated {
		t.Fatalf("the push after retention: HTTP %d", status)
	}

	_, release = retention()
	if status, body := push(); status != http.StatusTooManyRequests || !strings.Contains(body, "retention") || reached.Load() != 1 {
		t.Fatalf("a push that waits too long: HTTP %d %s, registry reached %d times", status, body, reached.Load())
	}
	release()

	// While a push runs, retention sees it.
	slow.Store(true)
	go func() {
		status, _ := push()
		pushed <- status
	}()
	<-arrived
	busy, release = retention()
	release()
	if !busy {
		t.Fatal("retention does not see the push that runs")
	}
	close(answer)
	<-pushed
	if busy, release = retention(); busy {
		t.Fatal("the push that ended still counts")
	}
	release()
}
