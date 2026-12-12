package release

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
)

type importObject struct {
	desc   v1.Descriptor
	raw    []byte
	offset int64
}

var importRepositoryComponent = regexp.MustCompile(`^[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*$`)

// ImportVerifiedOCI copies an admitted local Buildx image graph to a
// digest-only OCI repository reference. It does not import signatures,
// referrers, or signed release bytes. The caller must supply the independently
// approved index digest and repository in target. This function checks image
// content integrity; it does not verify provenance or destination authorization.
// Current coverage uses an isolated registry transport; there is no CLI,
// service, or promotion caller.
func ImportVerifiedOCI(ctx context.Context, source string, target name.Digest, wire http.RoundTripper) error {
	repo := target.Context()
	host := (&url.URL{Host: repo.RegistryStr()}).Hostname()
	if strings.EqualFold(strings.TrimSuffix(host, "."), bedrockGHCRHost) {
		return errGHCRImportHeld
	}
	expected, err := v1.NewHash(target.DigestStr())
	if err != nil || expected.Algorithm != "sha256" || wire == nil {
		return fmt.Errorf("OCI import requires a SHA-256 destination and an explicit transport")
	}
	if repo.RegistryStr() == "" {
		return fmt.Errorf("OCI import requires an explicit destination registry")
	}
	repository := repo.RepositoryStr()
	// name.Repository permits dot and empty components that proxies can normalize.
	for component := range strings.SplitSeq(repository, "/") {
		if !importRepositoryComponent.MatchString(component) {
			return fmt.Errorf("OCI import requires a canonical destination repository path")
		}
	}
	objects, snapshot, err := snapshotImport(source, expected)
	if err != nil {
		return err
	}
	defer snapshot.Close()
	_, err = pushImport(ctx, repo, objects, snapshot, wire)
	return err
}

// pushImport uploads what the destination lacks, blobs first and the root
// manifest last, and reads every object back. It returns the upload count.
func pushImport(ctx context.Context, repo name.Repository, objects []importObject, snapshot io.ReaderAt, wire http.RoundTripper) (int, error) {
	registry := importRegistry{
		origin: url.URL{Scheme: repo.Scheme(), Host: repo.RegistryStr()},
		path:   "/v2/" + repo.RepositoryStr(),
		wire:   wire,
	}
	var missing []importObject
	for _, object := range objects {
		found, err := registry.readBack(ctx, object)
		if err != nil {
			return 0, fmt.Errorf("check OCI destination %s: %w", object.desc.Digest, err)
		}
		if !found {
			missing = append(missing, object)
		}
	}
	for done, object := range missing {
		if err := registry.upload(ctx, object, snapshot); err != nil {
			return done, fmt.Errorf("upload OCI object %s: %w", object.desc.Digest, err)
		}
		found, err := registry.readBack(ctx, object)
		if err != nil {
			return done, fmt.Errorf("verify uploaded OCI object %s: %w", object.desc.Digest, err)
		}
		if !found {
			return done, fmt.Errorf("uploaded OCI object %s is missing", object.desc.Digest)
		}
	}
	return len(missing), nil
}

type importRegistry struct {
	origin url.URL
	path   string
	wire   http.RoundTripper
}

func (r importRegistry) endpoint(path string) url.URL {
	target := r.origin
	target.Path = path
	return target
}

func (r importRegistry) request(ctx context.Context, method string, target url.URL, body io.Reader, size int64, media string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, target.String(), body)
	if err != nil {
		return nil, fmt.Errorf("could not construct registry request")
	}
	req.ContentLength = size
	req.Header.Set("Accept-Encoding", "identity")
	if method == http.MethodGet {
		req.Header.Set("Accept", media)
	} else if media != "" {
		req.Header.Set("Content-Type", media)
	}
	// Call the transport directly: do not follow redirects or negotiate auth.
	resp, err := r.wire.RoundTrip(req)
	if err != nil {
		if resp != nil && resp.Body != nil {
			resp.Body.Close()
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// Transport errors can include the upload URL's opaque query.
		return nil, fmt.Errorf("registry transport request failed")
	}
	if resp == nil || resp.Body == nil {
		return nil, fmt.Errorf("invalid registry response")
	}
	if encoding := resp.Header.Get("Content-Encoding"); encoding != "" && encoding != "identity" {
		resp.Body.Close()
		return nil, fmt.Errorf("unexpected registry content encoding")
	}
	return resp, nil
}

func registryStatus(resp *http.Response) error {
	if resp.StatusCode == http.StatusUnauthorized {
		return fmt.Errorf("registry requires an approved authenticated transport (HTTP 401)")
	}
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return fmt.Errorf("registry redirect refused (HTTP %d)", resp.StatusCode)
	}
	return fmt.Errorf("unsupported registry response (HTTP %d)", resp.StatusCode)
}

func (r importRegistry) readBack(ctx context.Context, object importObject) (bool, error) {
	resource, media := "blobs", "application/octet-stream"
	if object.raw != nil {
		resource, media = "manifests", string(object.desc.MediaType)
	}
	target := r.endpoint(r.path + "/" + resource + "/" + object.desc.Digest.String())
	resp, err := r.request(ctx, http.MethodGet, target, nil, 0, media)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return false, nil
	}
	if resp.StatusCode != http.StatusOK {
		return false, registryStatus(resp)
	}
	if digest := resp.Header.Get("Docker-Content-Digest"); digest != "" && digest != object.desc.Digest.String() {
		return false, fmt.Errorf("OCI read-back digest header mismatch")
	}
	if object.raw != nil {
		raw, err := io.ReadAll(io.LimitReader(resp.Body, object.desc.Size+1))
		if err != nil || resp.Header.Get("Content-Type") != media || !bytes.Equal(raw, object.raw) {
			return false, fmt.Errorf("OCI manifest read-back media type or bytes mismatch")
		}
	} else {
		if err := checkImportBlob(resp.Body, object.desc); err != nil {
			return false, err
		}
	}
	return true, nil
}

func checkImportBlob(body io.Reader, expected v1.Descriptor) error {
	digest, size, err := v1.SHA256(io.LimitReader(body, expected.Size+1))
	if err != nil || size != expected.Size || digest != expected.Digest {
		return fmt.Errorf("OCI blob read-back size or digest mismatch")
	}
	return nil
}

func (r importRegistry) upload(ctx context.Context, object importObject, snapshot io.ReaderAt) error {
	digest := object.desc.Digest.String()
	target := r.endpoint(r.path + "/manifests/" + digest)
	var body io.Reader = bytes.NewReader(object.raw)
	media := string(object.desc.MediaType)
	if object.raw == nil {
		var err error
		target, err = r.startBlob(ctx, digest)
		if err != nil {
			return err
		}
		body = io.NewSectionReader(snapshot, object.offset, object.desc.Size)
		media = "application/octet-stream"
	}
	resp, err := r.request(ctx, http.MethodPut, target, body, object.desc.Size, media)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		return registryStatus(resp)
	}
	if claimed := resp.Header.Get("Docker-Content-Digest"); claimed != "" && claimed != digest {
		return fmt.Errorf("OCI upload digest header mismatch")
	}
	return nil
}

func (r importRegistry) startBlob(ctx context.Context, digest string) (url.URL, error) {
	prefix := r.path + "/blobs/uploads/"
	resp, err := r.request(ctx, http.MethodPost, r.endpoint(prefix), nil, 0, "")
	if err != nil {
		return url.URL{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		return url.URL{}, registryStatus(resp)
	}
	locations := resp.Header.Values("Location")
	if len(locations) != 1 || len(locations[0]) > 4096 || strings.Contains(locations[0], "#") {
		return url.URL{}, fmt.Errorf("invalid registry upload location")
	}
	location, err := url.Parse(locations[0])
	if err != nil || location.User != nil || location.Opaque != "" || location.RawPath != "" ||
		(location.Scheme == "" && location.Host != "") ||
		(location.Scheme != "" && (location.Scheme != r.origin.Scheme || location.Host != r.origin.Host)) {
		return url.URL{}, fmt.Errorf("invalid registry upload location")
	}
	session, ok := strings.CutPrefix(location.Path, prefix)
	if !ok || session == "" || session == "." || session == ".." || strings.IndexFunc(session, func(c rune) bool {
		return !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' ||
			strings.ContainsRune("._~-", c))
	}) >= 0 {
		return url.URL{}, fmt.Errorf("invalid registry upload session")
	}
	query, err := url.ParseQuery(location.RawQuery)
	if err != nil || (location.RawQuery != "" && (len(query) != 1 || len(query["_state"]) != 1 ||
		query["_state"][0] == "" || !strings.HasPrefix(location.RawQuery, "_state=") || strings.Contains(location.RawQuery, "&"))) {
		return url.URL{}, fmt.Errorf("invalid registry upload query")
	}
	target := r.endpoint(location.Path)
	if location.RawQuery != "" {
		target.RawQuery = location.RawQuery + "&"
	}
	target.RawQuery += "digest=" + url.QueryEscape(digest)
	return target, nil
}
