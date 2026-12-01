package release

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	v1 "github.com/google/go-containerregistry/pkg/v1"
)

var errBedrockBlobCDNLocation = errors.New("invalid digest-bound GHCR blob CDN location")

func bedrockBlobCDNLocation(headers []string, digest string) (*url.URL, error) {
	const origin = "https://" + bedrockGHCRCDN
	if len(headers) != 1 || len(headers[0]) > 4096 || !strings.HasPrefix(headers[0], origin+"/") ||
		strings.ContainsAny(headers[0], "# \t") {
		return nil, errBedrockBlobCDNLocation
	}
	location, err := url.Parse(headers[0])
	if err != nil || location.Scheme != "https" || location.Host != bedrockGHCRCDN ||
		location.User != nil || location.Opaque != "" || location.RawPath != "" || location.RawQuery == "" {
		return nil, errBedrockBlobCDNLocation
	}
	shardPath, ok := strings.CutPrefix(location.Path, "/ghcrblobs")
	if !ok || len(shardPath) < 2 || shardPath[0] < '0' || shardPath[0] > '9' ||
		shardPath[1] < '0' || shardPath[1] > '9' || shardPath[2:] != "/blobs/sha256:"+digest {
		return nil, errBedrockBlobCDNLocation
	}
	if _, err := url.QueryUnescape(location.RawQuery); err != nil {
		return nil, errBedrockBlobCDNLocation
	}
	return location, nil
}

// VerifyBedrockGHCRBlobCDN verifies one CDN reply for an already verified blob
// descriptor and a GHCR redirect supplied by the caller. It does not contact
// GHCR or enable the importer. The caller owns the original redirect body.
func VerifyBedrockGHCRBlobCDN(
	ctx context.Context, original *http.Request, redirect *http.Response, expected v1.Descriptor,
) error {
	wire := newBedrockBlobCDNTransport()
	defer wire.CloseIdleConnections()
	return verifyBedrockGHCRBlobCDN(ctx, original, redirect, expected, wire)
}

func newBedrockBlobCDNTransport() *http.Transport {
	// A fresh transport has no proxy function or client certificate. Do not
	// inherit the default transport, which reads proxy environment variables.
	// HTTP/2 debug logging can disclose the signed request path.
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	return &http.Transport{
		Protocols:              protocols,
		DisableCompression:     true,
		TLSHandshakeTimeout:    10 * time.Second,
		MaxResponseHeaderBytes: 16 * 1024,
	}
}

func verifyBedrockGHCRBlobCDN(
	ctx context.Context, original *http.Request, redirect *http.Response, expected v1.Descriptor, wire http.RoundTripper,
) error {
	resource, digest, err := bedrockGHCRDigestRead(original)
	if err != nil {
		return err
	}
	if resource != "blobs" || expected.Digest.Algorithm != "sha256" ||
		expected.Digest.Hex != digest || expected.Size <= 0 || expected.Size > importSnapshotLimit {
		return errors.New("CDN read-back requires the original verified blob digest and size")
	}
	if redirect == nil || redirect.StatusCode != http.StatusTemporaryRedirect {
		return errors.New("GHCR blob read-back requires one HTTP 307")
	}
	location, err := bedrockBlobCDNLocation(redirect.Header.Values("Location"), digest)
	if err != nil {
		return err
	}
	deadline := time.Now().Add(time.Minute)
	if parentDeadline, ok := ctx.Deadline(); ok && parentDeadline.Before(deadline) {
		deadline = parentDeadline
	}
	// Carry cancellation and time limits without inheriting HTTP trace hooks.
	readContext, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	stop := context.AfterFunc(ctx, cancel)
	defer stop()
	if ctx.Err() != nil {
		return errors.New("CDN read-back was canceled")
	}
	// Construct a fresh request so registry headers, cookies and body cannot
	// cross the origin boundary. Do not use an HTTP client that follows redirects.
	req := (&http.Request{Method: http.MethodGet, URL: location, Header: make(http.Header)}).WithContext(readContext)
	req.Header.Set("Accept", "application/octet-stream")
	req.Header.Set("Accept-Encoding", "identity")
	resp, err := wire.RoundTrip(req)
	if resp != nil && resp.Body != nil {
		defer resp.Body.Close()
	}
	if err != nil {
		return errors.New("CDN read-back transport failed")
	}
	if resp == nil || resp.Body == nil || resp.StatusCode != http.StatusOK {
		return errors.New("CDN read-back requires HTTP 200 without a second redirect")
	}
	encodings := resp.Header.Values("Content-Encoding")
	if resp.Uncompressed || len(encodings) > 1 || (len(encodings) == 1 && encodings[0] != "identity") ||
		len(resp.Header.Values("Content-Range")) != 0 ||
		(resp.ContentLength >= 0 && resp.ContentLength != expected.Size) {
		return errors.New("invalid CDN blob encoding or length")
	}
	return checkImportBlob(resp.Body, expected)
}
