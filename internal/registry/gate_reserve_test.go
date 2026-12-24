package registry

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ktypes "k8s.io/apimachinery/pkg/types"

	"github.com/cloudyfolks-io/bedrock/internal/objectstorage/s3"
	"github.com/cloudyfolks-io/bedrock/internal/registry/inventory"
	"github.com/cloudyfolks-io/bedrock/internal/registry/inventory/inventorytest"
	"github.com/cloudyfolks-io/bedrock/internal/registry/token"
)

const appRepository = "acme-web/images/app"

// replicas are two gates that share a bucket, before a registry that writes
// there as Distribution does.
type replicas struct {
	t      *testing.T
	bucket *inventorytest.Bucket
	urls   []string
	bearer string
	// blobs has the content of each upload session that only a PUT ends.
	blobs map[string]string
}

func newReplicas(t *testing.T, limit string, collected func(*inventorytest.Bucket) time.Time) *replicas {
	t.Helper()
	public, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	jwks, err := token.JWKS(public)
	if err != nil {
		t.Fatal(err)
	}
	g := &replicas{t: t, bucket: inventorytest.New(t), blobs: map[string]string{}}
	state := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: Namespace, Name: StateConfigMap}}
	if collected != nil {
		at := collected(g.bucket)
		state.Data = map[string]string{collectionKey: `{"collected":"` + at.Format(time.RFC3339) + `"}`}
	}
	var sessions atomic.Int64
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return
		}
		// Long enough for the writes that run at once to be checked.
		time.Sleep(20 * time.Millisecond)
		switch {
		case r.Method == http.MethodPost:
			g.session("new-" + strconv.FormatInt(sessions.Add(1), 10))
		case manifestPath.MatchString(r.URL.Path):
			digest := inventorytest.Digest(string(body))
			g.bucket.Put(inventorytest.BlobKey(digest), string(body))
			g.bucket.Put(inventory.Repositories+appRepository+"/_manifests/revisions/"+strings.Replace(digest, ":", "/", 1)+"/link", digest)
		case r.Method == http.MethodPut:
			content := string(body)
			if content == "" {
				content = g.blobs[r.URL.Query().Get("digest")]
			}
			g.bucket.Blob(appRepository, content)
		}
		w.WriteHeader(http.StatusCreated)
	}))
	t.Cleanup(backend.Close)
	target, err := url.Parse(backend.URL)
	if err != nil {
		t.Fatal(err)
	}
	cluster := fakeCluster(t, nil, append(webProject(limit, 0), storeSecret(), state)...)
	for range 2 {
		server := httptest.NewServer(NewGate(CountIn(GateConfig{
			Upstream: target, JWKSFile: writeFileIn(t, t.TempDir(), JWKSFile, string(jwks)), Realm: "https://registry.example.com/token",
			Tokens:  http.NotFoundHandler(),
			Owner:   func(context.Context, string) (ktypes.UID, error) { return "reg-a", nil },
			Written: func(context.Context, ktypes.UID) error { return nil },
		}, cluster, &s3.Client{}, g.bucket.URL, inventorytest.Name)))
		t.Cleanup(server.Close)
		g.urls = append(g.urls, server.URL)
	}
	g.bearer = "Bearer " + signedToken(t, private, appRepository)
	return g
}

func (g *replicas) session(uuid string) {
	g.bucket.Put(inventory.Repositories+appRepository+"/_uploads/"+uuid+"/startedat", "2026-12-23T00:00:00Z")
}

func (g *replicas) send(replica int, method, path, body string) (int, string) {
	req, err := http.NewRequestWithContext(g.t.Context(), method, g.urls[replica%2]+path, strings.NewReader(body))
	if err != nil {
		g.t.Error(err)
		return 0, ""
	}
	req.Header.Set("Authorization", g.bearer)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		g.t.Error(err)
		return 0, ""
	}
	defer resp.Body.Close()
	answer, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(answer)
}

// together sends the writes at once, over both replicas, and counts the ones
// that pass.
func (g *replicas) together(count int, write func(i int) (string, string, string)) int {
	var passed atomic.Int64
	var all sync.WaitGroup
	for i := range count {
		all.Go(func() {
			method, path, body := write(i)
			switch status, answer := g.send(i, method, path, body); status {
			case http.StatusCreated:
				passed.Add(1)
			case http.StatusForbidden:
			default:
				g.t.Errorf("%s %s: HTTP %d %s", method, path, status, answer)
			}
		})
	}
	all.Wait()
	if left := g.bucket.Keys("bedrock/reservations/"); len(left) != 0 {
		g.t.Errorf("reservations that stay: %q", left)
	}
	return int(passed.Load())
}

func (g *replicas) stored() int64 {
	var total int64
	for _, key := range g.bucket.Keys(inventory.Root + "blobs/") {
		parts := strings.Split(key, "/")
		total += g.bucket.Size("sha256:" + parts[len(parts)-2])
	}
	return total
}

func layer(i int) string { return strings.Repeat(string(rune('A'+i)), 60) }

func TestGateHoldsTheUploadsThatEndTogether(t *testing.T) {
	// The status of the Registry stays at zero: no operator reads it.
	monolithic := func(i int) (string, string, string) {
		return http.MethodPut, appSession + state(0) + "&digest=" + inventorytest.Digest(layer(i)), layer(i)
	}
	// What was sent in chunks before.
	chunked := func(i int) (string, string, string) {
		return http.MethodPut, appSession + state(60) + "&digest=" + inventorytest.Digest(layer(i)), ""
	}
	for name, write := range map[string]func(int) (string, string, string){"with the data": monolithic, "after the data": chunked} {
		t.Run(name, func(t *testing.T) {
			g := newReplicas(t, "100", nil)
			for i := range 20 {
				g.blobs[inventorytest.Digest(layer(i))] = layer(i)
			}
			if passed := g.together(20, write); passed > 1 || g.stored() > 100 {
				t.Fatalf("%d uploads ended, %d bytes of 100", passed, g.stored())
			}
			// One after another, one of them fits.
			for i := range 20 {
				method, path, body := write(i)
				g.send(i, method, path, body)
			}
			if g.stored() != 60 {
				t.Fatalf("%d bytes stored", g.stored())
			}
		})
	}
}

func imageOf(digests ...string) string {
	layers := []string{}
	for _, digest := range digests {
		layers = append(layers, `{"digest":"`+digest+`"}`)
	}
	return `{"schemaVersion":2,"layers":[` + strings.Join(layers, ",") + `]}`
}

func TestGateCountsTheOldLayersThatAManifestNames(t *testing.T) {
	old := []string{inventorytest.Digest(layer(0)), inventorytest.Digest(layer(1))}
	first, second := imageOf(old[0]), imageOf(old[1])
	// The layers are older than the last collection, which left them: no
	// manifest names them.
	collected := func(bucket *inventorytest.Bucket) time.Time {
		bucket.Blob(appRepository, layer(0))
		bucket.Blob(appRepository, layer(1))
		return bucket.Now()
	}
	limit := len(first) + 59
	g := newReplicas(t, strconv.Itoa(limit), collected)
	status, answer := g.send(0, http.MethodPut, appManifests, first)
	want := "the image does not fit the storage limit of the project (registryStorage): " + sizeOf(int64(limit)+1) + " of " + sizeOf(int64(limit)) + " would be used"
	if status != http.StatusForbidden || !strings.Contains(answer, want) {
		t.Fatalf("HTTP %d %s, want %q", status, answer, want)
	}
	// Room for one of them, asked for by two at once.
	g = newReplicas(t, strconv.Itoa(2*len(first)+100), collected)
	passed := g.together(2, func(i int) (string, string, string) {
		return http.MethodPut, appManifests, []string{first, second}[i]
	})
	if passed > 1 {
		t.Fatal("both manifests were taken")
	}
	// Alone, a manifest that fits is taken.
	g = newReplicas(t, strconv.Itoa(limit+1), collected)
	if status, answer := g.send(0, http.MethodPut, appManifests, first); status != http.StatusCreated {
		t.Fatalf("HTTP %d %s", status, answer)
	}
}

func TestGateHoldsDownTheUnfinishedUploads(t *testing.T) {
	g := newReplicas(t, "100", nil)
	for i := range maxUploads - 1 {
		g.session("open-" + strconv.Itoa(i))
	}
	post := func(int) (string, string, string) { return http.MethodPost, appUploads, "" }
	if passed := g.together(10, post); passed > 1 {
		t.Fatalf("%d uploads started with room for one", passed)
	}
	g.send(0, http.MethodPost, appUploads, "")
	status, answer := g.send(1, http.MethodPost, appUploads, "")
	if status != http.StatusForbidden || !strings.Contains(answer, "the Registry has 100 unfinished uploads") {
		t.Fatalf("HTTP %d %s", status, answer)
	}
	if open := g.bucket.Keys(inventory.Repositories + appRepository + "/_uploads/"); len(open) != maxUploads {
		t.Fatalf("%d sessions", len(open))
	}
}

func TestGateDropsTheReservationOfAGateThatDied(t *testing.T) {
	g := newReplicas(t, "100", nil)
	left := "bedrock/reservations/acme-web/images/blobs/dead"
	g.bucket.Put(left, `{"`+inventorytest.Digest("lost")+`":90}`)
	upload := appSession + state(0) + "&digest=" + inventorytest.Digest(layer(0))
	if status, answer := g.send(0, http.MethodPut, upload, layer(0)); status != http.StatusForbidden {
		t.Fatalf("while it is new: HTTP %d %s", status, answer)
	}
	// Each write of the bucket is a minute later.
	for i := range 6 {
		g.bucket.Put("cache/"+strconv.Itoa(i), "")
	}
	if status, answer := g.send(0, http.MethodPut, upload, layer(0)); status != http.StatusCreated {
		t.Fatalf("after its lifetime: HTTP %d %s", status, answer)
	}
	if keys := g.bucket.Keys("bedrock/reservations/"); len(keys) != 0 {
		t.Fatalf("reservations %q", keys)
	}
}

func TestGateCountsAFewManifestsAtOnce(t *testing.T) {
	g := newQuotaGate(t, webProject("1Gi", 0)...)
	var counting, most atomic.Int64
	release := make(chan struct{})
	g.counting = func() {
		now := counting.Add(1)
		for {
			seen := most.Load()
			if now <= seen || most.CompareAndSwap(seen, now) {
				break
			}
		}
		<-release
		counting.Add(-1)
	}
	var all sync.WaitGroup
	for range 20 {
		all.Go(func() {
			if status, answer := g.send(http.MethodPut, appManifests, "{}", 2); status != http.StatusAccepted {
				t.Errorf("HTTP %d %s", status, answer)
			}
		})
	}
	time.Sleep(500 * time.Millisecond)
	close(release)
	all.Wait()
	if most.Load() != manifestsAtOncePerRegistry {
		t.Fatalf("%d manifests of one Registry were counted at once", most.Load())
	}
}

func TestManifestSlotsLeaveRoomForOtherRegistries(t *testing.T) {
	held := slots{total: make(chan struct{}, manifestsAtOnce)}
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	var free []func()
	take := func(namespace string, want bool) {
		t.Helper()
		ctx := t.Context()
		if !want {
			ctx = gone
		}
		release, ok := held.take(ctx, namespace)
		if ok != want {
			t.Fatalf("a slot for %s: %t", namespace, ok)
		}
		if ok {
			free = append(free, release)
		}
	}
	for _, namespace := range []string{"a", "a", "b", "b", "c", "c", "d", "d"} {
		take(namespace, true)
	}
	take("a", false)
	take("e", false)
	free[0]()
	take("e", true)
}

func TestGateDropsAManifestThatDoesNotArrive(t *testing.T) {
	restore := manifestDeadline
	manifestDeadline = 200 * time.Millisecond
	t.Cleanup(func() { manifestDeadline = restore })
	g := newQuotaGate(t, webProject("1Gi", 0)...)
	address := strings.TrimPrefix(g.url, "http://")
	connection, err := net.Dial("tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	if err := connection.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	request := "PUT " + appManifests + " HTTP/1.1\r\nHost: " + address + "\r\nAuthorization: " + g.bearer + "\r\nContent-Length: 100\r\n\r\n{"
	if _, err := io.WriteString(connection, request); err != nil {
		t.Fatal(err)
	}
	status, err := bufio.NewReader(connection).ReadString('\n')
	if err != nil || !strings.Contains(status, "400") {
		t.Fatalf("%q %v", status, err)
	}
	if reached, _ := g.forwarded(); !slices.Equal(reached, nil) {
		t.Fatalf("reached %q", reached)
	}
}
