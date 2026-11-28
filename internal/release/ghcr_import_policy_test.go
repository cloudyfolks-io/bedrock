package release

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/name"
)

const (
	ghcrFixtureDigest    = "1111111111111111111111111111111111111111111111111111111111111111"
	ghcrFixtureBlob      = "https://ghcr.io/v2/cloudyfolks-io/bedrock/blobs/sha256:" + ghcrFixtureDigest
	ghcrFixtureChallenge = `Bearer realm="https://ghcr.io/token",service="ghcr.io",scope="repository:cloudyfolks-io/bedrock:pull"`
	ghcrFixtureOpaque    = "fixture-opaque-value"
	ghcrFixtureLocation  = "https://pkg-containers.githubusercontent.com/ghcrblobs08/blobs/sha256:" +
		ghcrFixtureDigest + "?opaque=" + ghcrFixtureOpaque
)

type unreadGHCROpaqueBody struct{ t *testing.T }

func (r unreadGHCROpaqueBody) Read([]byte) (int, error) {
	r.t.Fatal("structural inspection read an untrusted body")
	return 0, io.EOF
}

func TestInspectBedrockGHCRResponsesWithoutFollowingThem(t *testing.T) {
	for _, test := range []struct {
		name    string
		status  int
		headers http.Header
		want    error
	}{
		{"observed pull challenge", 401, http.Header{"Www-Authenticate": {ghcrFixtureChallenge}}, errGHCRPullObserved},
		{"wrong token endpoint", 401, http.Header{"Www-Authenticate": {
			strings.Replace(ghcrFixtureChallenge, "ghcr.io/token", "ghcr.io.invalid/token?secret="+ghcrFixtureOpaque, 1),
		}}, nil},
		{"extra token parameters", 401, http.Header{"Www-Authenticate": {
			ghcrFixtureChallenge + `,service="ghcr.io"`,
		}}, nil},
		{"wrong service", 401, http.Header{"Www-Authenticate": {
			strings.Replace(ghcrFixtureChallenge, `service="ghcr.io"`, `service="other.invalid"`, 1),
		}}, nil},
		{"wrong scope repository", 401, http.Header{"Www-Authenticate": {
			strings.Replace(ghcrFixtureChallenge, `cloudyfolks-io/bedrock:pull`, `cloudyfolks-io/other:pull`, 1),
		}}, nil},
		{"unobserved pull and push scope", 401, http.Header{"Www-Authenticate": {
			strings.Replace(ghcrFixtureChallenge, `:pull"`, `:pull,push"`, 1),
		}}, nil},
		{"multiple challenges", 401, http.Header{"Www-Authenticate": {ghcrFixtureChallenge, ghcrFixtureChallenge}}, nil},
		{"observed digest-bound CDN shape", 307, http.Header{"Location": {ghcrFixtureLocation}}, errGHCRBlobCDNObserved},
		{"guessed CDN path", 307, http.Header{"Location": {
			"https://pkg-containers.githubusercontent.com/test-fixture?opaque=" + ghcrFixtureOpaque,
		}}, nil},
		{"wrong redirect status", 302, http.Header{"Location": {ghcrFixtureLocation}}, nil},
		{"CDN host suffix", 307, http.Header{"Location": {
			strings.Replace(ghcrFixtureLocation, ".com/", ".com.invalid/", 1),
		}}, nil},
		{"CDN insecure scheme", 307, http.Header{"Location": {
			strings.Replace(ghcrFixtureLocation, "https:", "http:", 1),
		}}, nil},
		{"CDN explicit port", 307, http.Header{"Location": {
			strings.Replace(ghcrFixtureLocation, ".com/", ".com:443/", 1),
		}}, nil},
		{"CDN user information", 307, http.Header{"Location": {
			strings.Replace(ghcrFixtureLocation, "https://", "https://"+ghcrFixtureOpaque+"@", 1),
		}}, nil},
		{"multiple redirect locations", 307, http.Header{"Location": {ghcrFixtureLocation, ghcrFixtureLocation}}, nil},
		{"redirect location exceeds bound", 307, http.Header{"Location": {
			ghcrFixtureLocation + strings.Repeat("x", 4096),
		}}, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, ghcrFixtureBlob, nil)
			resp := &http.Response{StatusCode: test.status, Header: test.headers, Body: io.NopCloser(unreadGHCROpaqueBody{t})}
			got := inspectBedrockGHCRReadResponse(req, resp)
			if got == nil || (test.want != nil && !errors.Is(got, test.want)) ||
				(test.want == nil && (errors.Is(got, errGHCRPullObserved) || errors.Is(got, errGHCRBlobCDNObserved))) ||
				strings.Contains(got.Error(), ghcrFixtureOpaque) || strings.Contains(got.Error(), "://") {
				t.Fatalf("unexpected or unredacted response classification: %v", got)
			}
		})
	}
}

func TestInspectBedrockGHCRConfinesEvidenceToAnonymousDigestGET(t *testing.T) {
	for _, test := range []struct {
		name string
		edit func(*http.Request)
	}{
		{"wrong registry", func(req *http.Request) { req.URL.Host = "ghcr.io.invalid" }},
		{"Host override", func(req *http.Request) { req.Host = "other.invalid" }},
		{"wrong repository", func(req *http.Request) { req.URL.Path = strings.Replace(req.URL.Path, "/bedrock/", "/other/", 1) }},
		{"manifest CDN redirect", func(req *http.Request) { req.URL.Path = strings.Replace(req.URL.Path, "/blobs/", "/manifests/", 1) }},
		{"token GET", func(req *http.Request) { req.URL.Path = "/token" }},
		{"write PUT", func(req *http.Request) { req.Method = http.MethodPut }},
		{"upload POST", func(req *http.Request) { req.Method = http.MethodPost }},
		{"request query", func(req *http.Request) { req.URL.RawQuery = "opaque=" + ghcrFixtureOpaque }},
		{"GET body", func(req *http.Request) { req.Body = io.NopCloser(unreadGHCROpaqueBody{t}) }},
		{"authorization header", func(req *http.Request) { req.Header["authorization"] = []string{ghcrFixtureOpaque} }},
	} {
		t.Run(test.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, ghcrFixtureBlob, nil)
			test.edit(req)
			resp := &http.Response{StatusCode: 307, Header: http.Header{"Location": {ghcrFixtureLocation}}}
			got := inspectBedrockGHCRReadResponse(req, resp)
			if got == nil || errors.Is(got, errGHCRBlobCDNObserved) || strings.Contains(got.Error(), ghcrFixtureOpaque) {
				t.Fatalf("unsupported request was accepted or echoed: %v", got)
			}
		})
	}
}

func TestImportVerifiedOCIHoldsGHCRBeforeTransport(t *testing.T) {
	for _, repo := range []string{"ghcr.io/cloudyfolks-io/bedrock", "ghcr.io:443/cloudyfolks-io/bedrock", "ghcr.io/other/repo"} {
		target, err := name.NewDigest(repo+"@sha256:"+strings.Repeat("1", 64), name.StrictValidation)
		if err != nil {
			t.Fatal(err)
		}
		wire := newImportFixtureWire(t)
		err = ImportVerifiedOCI(t.Context(), filepath.Join(t.TempDir(), "unread-layout"), target, wire)
		if !errors.Is(err, errGHCRImportHeld) || wire.requests != 0 {
			t.Fatalf("GHCR import did not stop before transport: %v", err)
		}
	}
}
