package release

import (
	"errors"
	"net/http"
	"net/url"
	"strings"
)

const (
	bedrockGHCRHost = "ghcr.io"
	bedrockGHCRRepo = "cloudyfolks-io/bedrock"
	bedrockGHCRCDN  = "pkg-containers.githubusercontent.com"
)

var (
	errGHCRImportHeld      = errors.New("GHCR import is disabled pending trusted writer and endpoint evidence")
	errGHCRPullObserved    = errors.New("known GHCR pull challenge; writer authorization is unverified")
	errGHCRBlobCDNObserved = errors.New("known GHCR blob CDN host; signed path is unverified and redirect was not followed")
)

// inspectBedrockGHCRReadResponse classifies evidence from an anonymous Bedrock
// digest GET. It never reads a body, returns a URL, or authorizes a next request.
func inspectBedrockGHCRReadResponse(req *http.Request, resp *http.Response) error {
	if req == nil || req.URL == nil || req.Method != http.MethodGet ||
		req.URL.Scheme != "https" || req.URL.Host != bedrockGHCRHost ||
		(req.Host != "" && req.Host != bedrockGHCRHost) ||
		req.URL.User != nil || req.URL.Opaque != "" || req.URL.RawPath != "" ||
		req.URL.RawQuery != "" || req.URL.ForceQuery || req.URL.Fragment != "" ||
		(req.Body != nil && req.Body != http.NoBody) || req.GetBody != nil ||
		req.ContentLength != 0 || len(req.TransferEncoding) != 0 {
		return errors.New("invalid anonymous GHCR read request")
	}
	for header := range req.Header {
		switch strings.ToLower(header) {
		case "accept", "accept-encoding", "user-agent":
		default:
			return errors.New("invalid anonymous GHCR read request")
		}
	}
	path, ok := strings.CutPrefix(req.URL.Path, "/v2/"+bedrockGHCRRepo+"/")
	resource, digest, hasDigest := strings.Cut(path, "/sha256:")
	if !ok || !hasDigest || !validImageDigest(digest) || (resource != "blobs" && resource != "manifests") {
		return errors.New("invalid Bedrock GHCR digest read path")
	}
	if resp != nil {
		switch resp.StatusCode {
		case http.StatusUnauthorized:
			if knownBedrockPullChallenge(resp.Header.Values("WWW-Authenticate")) {
				return errGHCRPullObserved
			}
			return errors.New("unrecognized GHCR Bearer challenge")
		case http.StatusTemporaryRedirect:
			if resource == "blobs" && knownBedrockBlobCDNHost(resp.Header.Values("Location")) {
				return errGHCRBlobCDNObserved
			}
			return errors.New("unrecognized GHCR redirect")
		}
	}
	return errors.New("unrecognized GHCR read response")
}

func knownBedrockPullChallenge(headers []string) bool {
	if len(headers) != 1 || len(headers[0]) > 1024 {
		return false
	}
	scheme, params, ok := strings.Cut(strings.TrimSpace(headers[0]), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return false
	}
	want := map[string]string{
		"realm":   `"https://ghcr.io/token"`,
		"service": `"ghcr.io"`,
		"scope":   `"repository:` + bedrockGHCRRepo + `:pull"`,
	}
	for _, part := range strings.Split(params, ",") {
		key, value, ok := strings.Cut(strings.TrimSpace(part), "=")
		key = strings.TrimSpace(key)
		if !ok || want[key] != strings.TrimSpace(value) || want[key] == "" {
			return false
		}
		delete(want, key)
	}
	return len(want) == 0
}

func knownBedrockBlobCDNHost(headers []string) bool {
	if len(headers) != 1 || len(headers[0]) > 4096 || strings.ContainsAny(headers[0], "# \t") {
		return false
	}
	location, err := url.Parse(headers[0])
	if err != nil || location.Scheme != "https" || location.Host != bedrockGHCRCDN ||
		location.User != nil || location.Opaque != "" || !strings.HasPrefix(location.Path, "/") ||
		location.Path == "/" {
		return false
	}
	_, err = url.QueryUnescape(location.RawQuery)
	return err == nil
}
