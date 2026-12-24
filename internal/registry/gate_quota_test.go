package registry

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"

	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ktypes "k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
	registryv1 "github.com/cloudyfolks-io/bedrock/api/registry/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/registry/inventory/inventorytest"
	"github.com/cloudyfolks-io/bedrock/internal/registry/token"
)

const mib = 1 << 20

func stored(registry *registryv1.Registry, used int64) *registryv1.Registry {
	registry.Status.UsedBytes = &used
	return registry
}

func project(tenant, name, limit string) *iamv1.Project {
	made := &iamv1.Project{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: iamv1.ProjectSpec{TenantRef: tenant}}
	if limit != "" {
		parsed := resource.MustParse(limit)
		made.Spec.Quota.RegistryStorage = &parsed
	}
	return made
}

// quotaGate is a gate before the Registries acme-web/images, which status says
// stores used bytes, and acme-web/other.
type quotaGate struct {
	t      *testing.T
	url    string
	bearer string

	mu      sync.Mutex
	reached []string
	bodies  []string
	held    map[string]int64
	fail    error
	// counting runs while the gate counts; nil means nothing.
	counting func()
}

func newQuotaGate(t *testing.T, objects ...client.Object) *quotaGate {
	t.Helper()
	public, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	jwks, err := token.JWKS(public)
	if err != nil {
		t.Fatal(err)
	}
	g := &quotaGate{t: t, held: map[string]int64{}}
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return
		}
		g.mu.Lock()
		defer g.mu.Unlock()
		g.reached = append(g.reached, r.Method+" "+r.URL.Path)
		g.bodies = append(g.bodies, string(body))
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(backend.Close)
	target, err := url.Parse(backend.URL)
	if err != nil {
		t.Fatal(err)
	}
	cluster := fakeCluster(t, nil, objects...)
	server := httptest.NewServer(NewGate(GateConfig{
		Upstream: target, JWKSFile: writeFileIn(t, t.TempDir(), JWKSFile, string(jwks)), Realm: "https://registry.example.com/token",
		Tokens:  http.NotFoundHandler(),
		Owner:   func(context.Context, string) (ktypes.UID, error) { return "reg-a", nil },
		Written: func(context.Context, ktypes.UID) error { return nil },
		Cluster: cluster,
		Stored: func(_ context.Context, namespace string, _ ...string) (map[string]int64, error) {
			if g.counting != nil {
				g.counting()
			}
			g.mu.Lock()
			defer g.mu.Unlock()
			if namespace != "acme-web/images" {
				return nil, errors.New("counted " + namespace)
			}
			return g.held, g.fail
		},
		Uploads: func(context.Context, string) (int, error) { return 0, nil },
		Reserve: func(context.Context, string, map[string]int64) ([]map[string]int64, func(), error) {
			return nil, func() {}, nil
		},
	}))
	t.Cleanup(server.Close)
	g.url = server.URL
	g.bearer = "Bearer " + signedToken(t, private, "acme-web/images/app", "seed/app")
	return g
}

// send sends a write; a negative length sends the body in chunks, as docker
// does.
func (g *quotaGate) send(method, path, body string, length int) (int, string) {
	g.t.Helper()
	var reader io.Reader = strings.NewReader(body)
	if length < 0 {
		reader = io.MultiReader(reader)
	}
	req, err := http.NewRequestWithContext(g.t.Context(), method, g.url+path, reader)
	if err != nil {
		g.t.Fatal(err)
	}
	req.Header.Set("Authorization", g.bearer)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		g.t.Fatal(err)
	}
	defer resp.Body.Close()
	answer, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(answer)
}

func (g *quotaGate) forwarded() ([]string, []string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	reached, bodies := g.reached, g.bodies
	g.reached, g.bodies = nil, nil
	return reached, bodies
}

func (g *quotaGate) refused(method, path, body string, length int, message string) {
	g.t.Helper()
	status, answer := g.send(method, path, body, length)
	if status != http.StatusForbidden || !strings.Contains(answer, `"code":"DENIED"`) || !strings.Contains(answer, message) {
		g.t.Errorf("%s %s: HTTP %d %s, want %q", method, path, status, answer, message)
	}
	if reached, bodies := g.forwarded(); len(bodies) > 0 {
		g.t.Errorf("%s %s reached the registry: %q", method, path, reached)
	}
}

func (g *quotaGate) passed(method, path, body string, length int) {
	g.t.Helper()
	status, answer := g.send(method, path, body, length)
	reached, bodies := g.forwarded()
	if status != http.StatusAccepted || len(reached) != 1 || bodies[0] != body {
		g.t.Errorf("%s %s: HTTP %d %s, registry got %q", method, path, status, answer, reached)
	}
}

const (
	appUploads   = "/v2/acme-web/images/app/blobs/uploads/"
	appSession   = appUploads + "0b6c9d0e"
	appManifests = "/v2/acme-web/images/app/manifests/v1"
)

// state is the upload state that Distribution puts into the URL.
func state(offset int) string {
	signature := strings.Repeat("s", 32)
	return "?_state=" + base64URL(signature+`{"Name":"acme-web/images/app","UUID":"0b6c9d0e","Offset":`+strconv.Itoa(offset)+`}`)
}

func webProject(limit string, used int64) []client.Object {
	return []client.Object{project("acme", "web", limit), stored(registry("acme-web", "images", "reg-a"), used)}
}

func TestGateStartsNoUploadWhenALimitIsReached(t *testing.T) {
	full := newQuotaGate(t, webProject("10Mi", 10*mib)...)
	full.refused(http.MethodPost, appUploads, "", 0, "the storage limit of the project (registryStorage) is reached: 10.0 MiB of 10.0 MiB are used")
	newQuotaGate(t, webProject("10Mi", 10*mib-1)...).passed(http.MethodPost, appUploads, "", 0)

	gib := int64(1)
	own := stored(registry("acme-web", "images", "reg-a"), 1<<30+mib*100)
	own.Spec.QuotaGB = &gib
	newQuotaGate(t, project("acme", "web", ""), own).refused(http.MethodPost, appUploads, "", 0,
		"the storage limit of the Registry (quotaGB) is reached: 1.1 GiB of 1.0 GiB are used")

	// What the other registries of the project store counts against it.
	shared := newQuotaGate(t, append(webProject("10Mi", 4*mib), stored(registry("acme-web", "other", "reg-b"), 6*mib))...)
	shared.refused(http.MethodPost, appUploads, "", 0, "10.0 MiB of 10.0 MiB are used")
	// A project without a limit has none.
	newQuotaGate(t, webProject("", 1<<40)...).passed(http.MethodPost, appUploads, "", 0)
}

func TestGateRefusesAProjectThatItsTenantAllowsNoPush(t *testing.T) {
	ceiling := resource.MustParse("1Gi")
	tenant := &iamv1.Tenant{ObjectMeta: metav1.ObjectMeta{Name: "acme"}, Spec: iamv1.TenantSpec{Quota: iamv1.TenantQuota{RegistryStorage: &ceiling}}}
	g := newQuotaGate(t, append(webProject("", 0), tenant)...)
	g.refused(http.MethodPost, appUploads, "", 0, "the project takes no push: the project must set registryStorage because tenant acme limits it")
	g.refused(http.MethodPut, appManifests, "{}", 2, "the project takes no push")
	newQuotaGate(t, append(webProject("1Gi", 0), tenant)...).passed(http.MethodPost, appUploads, "", 0)
}

func TestGateHoldsAnUploadToWhatIsLeft(t *testing.T) {
	g := newQuotaGate(t, webProject("100", 40)...)
	for _, length := range []int{60, -1} {
		g.passed(http.MethodPatch, appSession+state(0), strings.Repeat("a", 60), length)
		status, answer := g.send(http.MethodPatch, appSession+state(0), strings.Repeat("a", 61), length)
		if status != http.StatusForbidden || !strings.Contains(answer, "the upload does not fit the storage limit of the project (registryStorage): 40 B of 100 B are used") {
			t.Errorf("61 bytes with length %d: HTTP %d %s", length, status, answer)
		}
		// The registry may have got the start of a body without a length. It
		// never gets all of it.
		if _, bodies := g.forwarded(); len(bodies) > 0 {
			t.Errorf("the registry got a whole body: %q", bodies)
		}
		// The chunks of one session add up.
		g.passed(http.MethodPatch, appSession+state(50), strings.Repeat("a", 10), length)
		status, _ = g.send(http.MethodPatch, appSession+state(50), strings.Repeat("a", 11), length)
		if status != http.StatusForbidden {
			t.Errorf("11 bytes after 50: HTTP %d", status)
		}
		g.forwarded()
	}
	g.refused(http.MethodPut, appSession+state(61)+"&digest=sha256:00", "", 0, "the upload does not fit")
	g.passed(http.MethodPut, appSession+state(60)+"&digest=sha256:00", "", 0)
	// The state is input of a client. The registry refuses one that it did not
	// sign, so the gate only must not break on it.
	for _, query := range []string{"", "?_state=", "?_state=%%%", "?_state=eA==", "?_state=" + base64URL(strings.Repeat("s", 32)+`{"Offset":-9000}`),
		"?_state=" + base64URL(strings.Repeat("s", 32)+`{"Offset":9223372036854775807}`)} {
		status, answer := g.send(http.MethodPatch, appSession+query, strings.Repeat("a", 61), 61)
		if status != http.StatusForbidden && status != http.StatusBadRequest {
			t.Errorf("state %q: HTTP %d %s", query, status, answer)
		}
	}
	g.forwarded()
}

func TestGateCountsAgainBeforeItTakesAManifest(t *testing.T) {
	// The status is behind: the layers of this push are not in it.
	g := newQuotaGate(t, append(webProject("100", 10), stored(registry("acme-web", "other", "reg-b"), 20))...)
	body := `{"schemaVersion":2}`
	left := 80 - len(body)
	g.held = map[string]int64{inventorytest.Digest("a layer"): int64(left)}
	g.passed(http.MethodPut, appManifests, body, len(body))
	g.passed(http.MethodPut, appManifests, body, -1)
	g.held = map[string]int64{inventorytest.Digest("a layer"): int64(left) + 1}
	g.refused(http.MethodPut, appManifests, body, len(body), "the image does not fit the storage limit of the project (registryStorage): 101 B of 100 B would be used")
	// A manifest that is stored adds nothing: a second tag of an image passes.
	g.held = map[string]int64{inventorytest.Digest(body): 80}
	g.passed(http.MethodPut, appManifests, body, len(body))
	g.held = map[string]int64{inventorytest.Digest(body): 81}
	g.refused(http.MethodPut, appManifests, body, len(body), "101 B of 100 B would be used")

	g.fail = errors.New("the store is down")
	if status, _ := g.send(http.MethodPut, appManifests, body, len(body)); status != http.StatusServiceUnavailable {
		t.Errorf("a count that fails: HTTP %d", status)
	}
	if reached, _ := g.forwarded(); len(reached) > 0 {
		t.Errorf("reached %q", reached)
	}
	large := bytes.Repeat([]byte("a"), 4<<20+1)
	if status, _ := g.send(http.MethodPut, appManifests, string(large), len(large)); status != http.StatusRequestEntityTooLarge {
		t.Errorf("a manifest over 4 MiB: HTTP %d", status)
	}
}

func TestGateNeverRefusesADeletionOrASeed(t *testing.T) {
	g := newQuotaGate(t, webProject("0", 10*mib)...)
	g.fail = errors.New("no count for this")
	for _, path := range []string{appSession, "/v2/acme-web/images/app/manifests/sha256:" + strings.Repeat("a", 64)} {
		g.passed(http.MethodDelete, path, "", 0)
	}
	g.passed(http.MethodPost, "/v2/seed/app/blobs/uploads/", "", 0)
	g.passed(http.MethodPut, "/v2/seed/app/manifests/v1", "{}", 2)
}

func base64URL(content string) string { return base64.URLEncoding.EncodeToString([]byte(content)) }
