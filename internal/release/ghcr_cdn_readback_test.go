package release

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/url"
	"strings"
	"testing"
	"time"

	v1 "github.com/google/go-containerregistry/pkg/v1"
)

type cdnFixtureWire func(*http.Request) (*http.Response, error)

func (f cdnFixtureWire) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

const cdnFixtureBody = "verified blob bytes"
const cdnFixtureQuery = "opaque=" + ghcrFixtureOpaque + "%2f%2B&part=2"

func ghcrBlobReadBackFixture(t *testing.T) (*http.Request, *http.Response, v1.Descriptor) {
	t.Helper()
	digest, size, err := v1.SHA256(strings.NewReader(cdnFixtureBody))
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, strings.Replace(ghcrFixtureBlob, ghcrFixtureDigest, digest.Hex, 1), nil)
	location := "https://" + bedrockGHCRCDN + "/ghcrblobs08/blobs/" + digest.String() + "?" + cdnFixtureQuery
	redirect := &http.Response{
		StatusCode: http.StatusTemporaryRedirect,
		Header:     http.Header{"Location": {location}},
		Body:       io.NopCloser(unreadGHCROpaqueBody{t}),
	}
	return req, redirect, v1.Descriptor{Digest: digest, Size: size}
}

func TestVerifyBedrockGHCRBlobCDNUsesOneCleanGET(t *testing.T) {
	t.Setenv("HTTPS_PROXY", "http://unused-proxy.invalid")
	transport := newBedrockBlobCDNTransport()
	if transport.Proxy != nil || transport.TLSClientConfig != nil || !transport.DisableCompression {
		t.Fatal("CDN transport does not use direct TLS without client credentials or decompression")
	}
	if !transport.Protocols.HTTP1() || transport.Protocols.HTTP2() || transport.Protocols.UnencryptedHTTP2() {
		t.Fatal("CDN transport must use only HTTP/1.1")
	}
	req, redirect, expected := ghcrBlobReadBackFixture(t)
	req.Header.Set("Authorization", "Bearer synthetic-registry-value")
	req.Header.Set("Cookie", "registry=synthetic")
	req.Header.Set("Proxy-Authorization", "Basic synthetic")
	req.Header.Set("Referer", "https://ghcr.io/")
	calls := 0
	wire := cdnFixtureWire(func(got *http.Request) (*http.Response, error) {
		calls++
		if got.Method != http.MethodGet || got.URL.String() != redirect.Header.Get("Location") ||
			got.URL.RawQuery != cdnFixtureQuery || got.Body != nil || got.GetBody != nil || got.ContentLength != 0 ||
			len(got.Header) != 2 || got.Header.Get("Accept") != "application/octet-stream" ||
			got.Header.Get("Accept-Encoding") != "identity" {
			t.Fatal("unexpected request or registry state forwarded to CDN")
		}
		return &http.Response{
			StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(cdnFixtureBody)), ContentLength: expected.Size,
		}, nil
	})
	if err := verifyBedrockGHCRBlobCDN(t.Context(), req, redirect, expected, wire); err != nil || calls != 1 {
		t.Fatalf("expected one exact CDN read-back: calls %d, error %v", calls, err)
	}
}

func TestVerifyBedrockGHCRBlobCDNIsolatesTracingButKeepsCancellation(t *testing.T) {
	req, redirect, expected := ghcrBlobReadBackFixture(t)
	deadline := time.Now().Add(5 * time.Second)
	parent, cancel := context.WithDeadline(t.Context(), deadline)
	defer cancel()
	parent = httptrace.WithClientTrace(parent, &httptrace.ClientTrace{WroteHeaders: func() {
		t.Error("caller trace ran for the CDN request")
	}})
	calls := 0
	wire := cdnFixtureWire(func(got *http.Request) (*http.Response, error) {
		calls++
		if httptrace.ContextClientTrace(got.Context()) != nil {
			t.Fatal("caller trace reached the CDN request")
		}
		if gotDeadline, ok := got.Context().Deadline(); !ok || !gotDeadline.Equal(deadline) {
			t.Fatal("CDN request lost the caller deadline")
		}
		cancel()
		select {
		case <-got.Context().Done():
			return nil, got.Context().Err()
		case <-time.After(time.Second):
			t.Fatal("CDN request did not receive caller cancellation")
			return nil, nil
		}
	})
	if err := verifyBedrockGHCRBlobCDN(parent, req, redirect, expected, wire); err == nil || calls != 1 {
		t.Fatalf("expected one canceled CDN read-back: calls %d, error %v", calls, err)
	}
}

func TestVerifyBedrockGHCRBlobCDNRejectsUnboundRedirects(t *testing.T) {
	for _, test := range []struct {
		name string
		edit func(*http.Request, *http.Response, *v1.Descriptor)
	}{
		{"wrong digest in redirect", func(_ *http.Request, r *http.Response, desc *v1.Descriptor) {
			r.Header.Set("Location", strings.Replace(r.Header.Get("Location"), desc.Digest.Hex, ghcrFixtureDigest, 1))
		}},
		{"wrong expected digest", func(_ *http.Request, _ *http.Response, desc *v1.Descriptor) {
			desc.Digest.Hex = ghcrFixtureDigest
		}},
		{"unverified size", func(_ *http.Request, _ *http.Response, desc *v1.Descriptor) { desc.Size = 0 }},
		{"size above budget", func(_ *http.Request, _ *http.Response, desc *v1.Descriptor) {
			desc.Size = importSnapshotLimit + 1
		}},
		{"noncanonical encoded path", func(_ *http.Request, r *http.Response, _ *v1.Descriptor) {
			r.Header.Set("Location", strings.Replace(r.Header.Get("Location"), "/ghcrblobs", "/%67hcrblobs", 1))
		}},
		{"invalid shard width", func(_ *http.Request, r *http.Response, _ *v1.Descriptor) {
			r.Header.Set("Location", strings.Replace(r.Header.Get("Location"), "/ghcrblobs08/", "/ghcrblobs8/", 1))
		}},
		{"missing signed query", func(_ *http.Request, r *http.Response, _ *v1.Descriptor) {
			path, _, _ := strings.Cut(r.Header.Get("Location"), "?")
			r.Header.Set("Location", path)
		}},
		{"manifest GET", func(req *http.Request, _ *http.Response, _ *v1.Descriptor) {
			req.URL.Path = strings.Replace(req.URL.Path, "/blobs/", "/manifests/", 1)
		}},
		{"not 307", func(_ *http.Request, r *http.Response, _ *v1.Descriptor) {
			r.StatusCode = http.StatusPermanentRedirect
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			req, redirect, expected := ghcrBlobReadBackFixture(t)
			test.edit(req, redirect, &expected)
			wire := cdnFixtureWire(func(*http.Request) (*http.Response, error) {
				t.Fatal("unbound redirect reached the CDN transport")
				return nil, nil
			})
			err := verifyBedrockGHCRBlobCDN(t.Context(), req, redirect, expected, wire)
			if err == nil || strings.Contains(err.Error(), ghcrFixtureOpaque) {
				t.Fatalf("redirect was accepted or disclosed: %v", err)
			}
		})
	}
}

func TestVerifyBedrockGHCRBlobCDNRejectsUnsafeReplies(t *testing.T) {
	for _, test := range []struct {
		name, body, encoding string
		status               int
		transportError       bool
	}{
		{name: "second redirect", status: http.StatusTemporaryRedirect},
		{name: "partial response", status: http.StatusPartialContent},
		{name: "encoded response", status: http.StatusOK, encoding: "gzip"},
		{name: "wrong digest with exact size", status: http.StatusOK, body: strings.Repeat("x", len(cdnFixtureBody))},
		{name: "short body", status: http.StatusOK, body: cdnFixtureBody[:len(cdnFixtureBody)-1]},
		{name: "oversized body", status: http.StatusOK, body: cdnFixtureBody + strings.Repeat("x", 1000)},
		{name: "transport error containing signed URL", transportError: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			req, redirect, expected := ghcrBlobReadBackFixture(t)
			reader := strings.NewReader(test.body)
			calls := 0
			wire := cdnFixtureWire(func(got *http.Request) (*http.Response, error) {
				calls++
				if test.transportError {
					return nil, &url.Error{Op: "Get", URL: got.URL.String(), Err: errors.New("fixture error")}
				}
				headers := http.Header{"Location": {got.URL.String()}}
				if test.encoding != "" {
					headers.Set("Content-Encoding", test.encoding)
				}
				return &http.Response{
					StatusCode: test.status, ContentLength: -1,
					Header: headers,
					Body:   io.NopCloser(reader),
				}, nil
			})
			err := verifyBedrockGHCRBlobCDN(t.Context(), req, redirect, expected, wire)
			if err == nil || calls != 1 || strings.Contains(err.Error(), ghcrFixtureOpaque) {
				t.Fatalf("unsafe response was retried, accepted or disclosed: calls %d, error %v", calls, err)
			}
			if read := int64(len(test.body) - reader.Len()); read > expected.Size+1 {
				t.Fatalf("read %d bytes beyond the verified body bound", read)
			}
		})
	}
}
