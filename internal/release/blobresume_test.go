package release

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
)

func TestBlobCacheLockStopsWaitingWhenRequestExpires(t *testing.T) {
	dir := t.TempDir()
	digest := strings.Repeat("a", 64)
	path := filepath.Join(dir, "blobs", "sha256", digest+".lock")
	owner, err := lockFile(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { owner.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://example.invalid/v2/test/blobs/sha256:"+digest, nil)
	if err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() {
		_, err := (blobCache{dir: dir}).RoundTrip(req)
		result <- err
	}()
	select {
	case err := <-result:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("got %v, want context deadline exceeded", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("request waited for the lock after its deadline")
	}
	if err := owner.Close(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel = context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	next, err := lockFile(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if err := next.Close(); err != nil {
		t.Fatal(err)
	}
}

type cdnHit struct {
	hex  string
	rng  string
	auth string
}

type serveBlob func(w http.ResponseWriter, r *http.Request, hex string, blob []byte, hit int)

type breakBodies struct {
	next   http.RoundTripper
	hex    string
	after  int64
	breaks *atomic.Int64
}

func (b breakBodies) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := b.next.RoundTrip(req)
	if err != nil || !strings.HasSuffix(req.URL.Path, b.hex) || resp.StatusCode >= http.StatusMultipleChoices || b.breaks.Add(-1) < 0 {
		return resp, err
	}
	resp.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(io.LimitReader(resp.Body, b.after), iotest.ErrReader(io.ErrUnexpectedEOF)), resp.Body}
	return resp, nil
}

func serveRanges(w http.ResponseWriter, r *http.Request, _ string, blob []byte, _ int) {
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(blob))
}

func startCDN(t *testing.T, serve serveBlob) (string, func(hex string) []cdnHit) {
	t.Helper()
	reg := registry.New()
	var mu sync.Mutex
	var hits []cdnHit
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/cdn")
		hex := path[strings.LastIndex(path, ":")+1:]
		mu.Lock()
		hit := len(slices.DeleteFunc(slices.Clone(hits), func(h cdnHit) bool { return h.hex != hex }))
		hits = append(hits, cdnHit{hex: hex, rng: r.Header.Get("Range"), auth: r.Header.Get("Authorization")})
		mu.Unlock()
		stored := httptest.NewRecorder()
		reg.ServeHTTP(stored, httptest.NewRequest(http.MethodGet, path, nil))
		serve(w, r, hex, stored.Body.Bytes(), hit)
	}))
	t.Cleanup(cdn.Close)
	cdnURL := "http://localhost:" + cdn.URL[strings.LastIndex(cdn.URL, ":")+1:]
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && blobPath.MatchString(r.URL.Path) {
			http.Redirect(w, r, cdnURL+"/cdn"+r.URL.Path, http.StatusTemporaryRedirect)
			return
		}
		reg.ServeHTTP(w, r)
	}))
	t.Cleanup(origin.Close)
	return strings.TrimPrefix(origin.URL, "http://"), func(hex string) []cdnHit {
		mu.Lock()
		defer mu.Unlock()
		return slices.DeleteFunc(slices.Clone(hits), func(h cdnHit) bool { return h.hex != hex })
	}
}

func pushLayer(t *testing.T, host, repository string) (string, string, []byte) {
	t.Helper()
	ref, err := name.ParseReference(host + "/" + repository)
	if err != nil {
		t.Fatal(err)
	}
	img, err := random.Image(4096, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := remote.Write(ref, img); err != nil {
		t.Fatal(err)
	}
	layers, err := img.Layers()
	if err != nil {
		t.Fatal(err)
	}
	digest, err := layers[0].Digest()
	if err != nil {
		t.Fatal(err)
	}
	compressed, err := layers[0].Compressed()
	if err != nil {
		t.Fatal(err)
	}
	want, err := io.ReadAll(compressed)
	if err != nil {
		t.Fatal(err)
	}
	return ref.String(), digest.Hex, want
}

func writePartial(t *testing.T, dir, hex string, content []byte) string {
	t.Helper()
	path := filepath.Join(dir, "blobs", "sha256", hex+".partial")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, content, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func ranges(hits []cdnHit) []string {
	out := make([]string, 0, len(hits))
	for _, hit := range hits {
		out = append(out, hit.rng)
	}
	return out
}

func testCache(dir string, next http.RoundTripper) blobCache {
	return blobCache{dir: dir, next: next, idle: 200 * time.Millisecond, pause: time.Millisecond}
}

func pullLayer(t *testing.T, cache blobCache, ref, hex string) []byte {
	t.Helper()
	dest := filepath.Join(t.TempDir(), "layer.tar")
	if _, err := pullLayout(context.Background(), cache, ref, dest, linuxARM64); err != nil {
		t.Fatal(err)
	}
	files := layoutFiles(t, dest)
	requireBlobsMatchNames(t, files)
	return []byte(files["blobs/sha256/"+hex])
}

func TestBlobCacheResumesABodyThatBreaksAgain(t *testing.T) {
	host, hits := startCDN(t, serveRanges)
	ref, hex, want := pushLayer(t, host, "lib/breaking:1.0")
	var breaks atomic.Int64
	breaks.Store(5)
	got := pullLayer(t, testCache(t.TempDir(), breakBodies{next: http.DefaultTransport, hex: hex, after: 100, breaks: &breaks}), ref, hex)
	if !bytes.Equal(got, want) {
		t.Fatal("the layout holds the wrong layer content")
	}
	wantRanges := []string{"", "bytes=100-", "bytes=200-", "bytes=300-", "bytes=400-", "bytes=500-"}
	if got := ranges(hits(hex)); !slices.Equal(got, wantRanges) {
		t.Fatalf("ranges %q, want %q", got, wantRanges)
	}
}

func TestBlobCacheStartsOverWhenTheServerIgnoresRange(t *testing.T) {
	host, hits := startCDN(t, func(w http.ResponseWriter, _ *http.Request, _ string, blob []byte, _ int) {
		w.Header().Set("Content-Length", strconv.Itoa(len(blob)))
		w.Write(blob)
	})
	ref, hex, want := pushLayer(t, host, "lib/norange:1.0")
	dir := t.TempDir()
	writePartial(t, dir, hex, want[:100])
	got := pullLayer(t, testCache(dir, http.DefaultTransport), ref, hex)
	if !bytes.Equal(got, want) {
		t.Fatal("the layout holds the wrong layer content")
	}
	if got := ranges(hits(hex)); !slices.Equal(got, []string{"bytes=100-"}) {
		t.Fatalf("ranges %q, want one request that resumes at 100 and gets the whole blob", got)
	}
}

func TestBlobCacheResumesAStalledBody(t *testing.T) {
	host, hits := startCDN(t, func(w http.ResponseWriter, r *http.Request, hex string, blob []byte, hit int) {
		if hit > 0 || len(blob) < 1000 {
			serveRanges(w, r, hex, blob, hit)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(blob)))
		w.WriteHeader(http.StatusOK)
		w.Write(blob[:100])
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	})
	ref, hex, want := pushLayer(t, host, "lib/stalled:1.0")
	start := time.Now()
	got := pullLayer(t, testCache(t.TempDir(), http.DefaultTransport), ref, hex)
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("the pull took %s, the stalled body was not cut", elapsed)
	}
	if !bytes.Equal(got, want) {
		t.Fatal("the layout holds the wrong layer content")
	}
	if got := ranges(hits(hex)); !slices.Equal(got, []string{"", "bytes=100-"}) {
		t.Fatalf("ranges %q, want a resume at 100", got)
	}
}

func TestBlobCacheReplacesACorruptPartial(t *testing.T) {
	host, hits := startCDN(t, serveRanges)
	ref, hex, want := pushLayer(t, host, "lib/badpartial:1.0")
	dir := t.TempDir()
	partial := writePartial(t, dir, hex, bytes.Repeat([]byte("x"), 100))
	got := pullLayer(t, testCache(dir, http.DefaultTransport), ref, hex)
	if !bytes.Equal(got, want) {
		t.Fatal("the layout holds the wrong layer content")
	}
	if got := ranges(hits(hex)); !slices.Equal(got, []string{"bytes=100-", ""}) {
		t.Fatalf("ranges %q, want a resume at 100 and then a new download", got)
	}
	if _, err := os.Stat(partial); !os.IsNotExist(err) {
		t.Fatal("the corrupt partial is still there")
	}
	cached, err := os.ReadFile(filepath.Join(dir, "blobs", "sha256", hex))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(cached, want) {
		t.Fatal("the cache holds the wrong layer content")
	}
}

func TestBlobCacheGivesUpAfterThreeAttemptsWithoutProgress(t *testing.T) {
	host, hits := startCDN(t, func(w http.ResponseWriter, r *http.Request, hex string, blob []byte, hit int) {
		if len(blob) < 1000 {
			serveRanges(w, r, hex, blob, hit)
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	ref, hex, _ := pushLayer(t, host, "lib/down:1.0")
	_, err := pullLayout(context.Background(), testCache(t.TempDir(), http.DefaultTransport), ref, filepath.Join(t.TempDir(), "down.tar"), linuxARM64)
	if err == nil || !strings.Contains(err.Error(), "sha256:"+hex) || !strings.Contains(err.Error(), "3 attempts") {
		t.Fatalf("error %v, want one that names sha256:%s and 3 attempts", err, hex)
	}
	if got := len(hits(hex)); got != 3 {
		t.Fatalf("%d requests for the blob, want 3", got)
	}
}

func TestBlobCacheHandlesRepeated429OnPinnedPull(t *testing.T) {
	for _, test := range []struct {
		name      string
		throttles int
		attempts  int
		wantError bool
	}{
		{name: "resumes after cooldown", throttles: 4, attempts: 5},
		{name: "stops and keeps partial", throttles: 6, attempts: 6, wantError: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			host, hits := startCDN(t, func(w http.ResponseWriter, r *http.Request, hex string, blob []byte, hit int) {
				if len(blob) >= 1000 && hit < test.throttles {
					w.Header().Set("Retry-After", "0")
					w.WriteHeader(http.StatusTooManyRequests)
					return
				}
				serveRanges(w, r, hex, blob, hit)
			})
			ref, hex, want := pushLayer(t, host, "lib/throttled:1.0")
			tagged, err := name.ParseReference(ref)
			if err != nil {
				t.Fatal(err)
			}
			desc, err := remote.Head(tagged)
			if err != nil {
				t.Fatal(err)
			}
			pinned := ref + "@" + desc.Digest.String()
			cache := testCache(t.TempDir(), http.DefaultTransport)
			cache.pause = 0 // Deterministic production delays are covered by the fake-clock test.
			partial := writePartial(t, cache.dir, hex, want[:100])
			if test.wantError {
				_, err := pullLayout(t.Context(), cache, pinned, filepath.Join(t.TempDir(), "throttled.tar"), linuxARM64)
				if err == nil || !strings.Contains(err.Error(), hex+" failed after 6 attempts: status 429") {
					t.Fatalf("got %v, want the blob digest and terminal 429", err)
				}
				got, err := os.ReadFile(partial)
				if err != nil || !bytes.Equal(got, want[:100]) {
					t.Fatalf("partial content after terminal 429: %d bytes, error %v", len(got), err)
				}
			} else if got := pullLayer(t, cache, pinned, hex); !bytes.Equal(got, want) {
				t.Fatal("the layout holds the wrong layer content")
			}
			wantRanges := slices.Repeat([]string{"bytes=100-"}, test.attempts)
			if got := ranges(hits(hex)); !slices.Equal(got, wantRanges) {
				t.Fatalf("ranges %q, want %q", got, wantRanges)
			}
		})
	}
}

type blobTestTransport func(*http.Request) (*http.Response, error)

func (f blobTestTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestBlobCache429RetryBounds(t *testing.T) {
	for _, test := range []struct {
		name       string
		retryAfter string
		cancel     bool
		deadline   time.Duration
		stallAt    int
		attempts   []int
		elapsed    time.Duration
		wantError  error
		wantText   string
	}{
		{name: "fallback backs off and stops", attempts: []int{0, 5, 30, 60, 90, 120}, elapsed: 120 * time.Second, wantText: "6 attempts: status 429"},
		{name: "Retry-After sets a minimum", retryAfter: "20", attempts: []int{0, 20, 45, 75, 105, 135}, elapsed: 135 * time.Second, wantText: "6 attempts: status 429"},
		{name: "retry window expires", retryAfter: "60", attempts: []int{0, 60, 120}, elapsed: 3 * time.Minute, wantError: context.DeadlineExceeded},
		{name: "retry window cancels an in-flight request", retryAfter: "59", stallAt: 4, attempts: []int{0, 59, 118, 177}, elapsed: 3 * time.Minute, wantError: context.DeadlineExceeded},
		{name: "cooldown exceeds cap", retryAfter: "61", attempts: []int{0}, wantText: "Retry-After exceeds 1m0s"},
		{name: "canceled during cooldown", retryAfter: "20", cancel: true, attempts: []int{0}, elapsed: 2 * time.Second, wantError: context.Canceled},
		{name: "caller deadline during cooldown", retryAfter: "20", deadline: time.Second, attempts: []int{0}, elapsed: time.Second, wantError: context.DeadlineExceeded},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				if test.cancel {
					var cancel context.CancelFunc
					ctx, cancel = context.WithCancel(ctx)
					defer cancel()
					timer := time.AfterFunc(2*time.Second, cancel)
					defer timer.Stop()
				}
				if test.deadline > 0 {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, test.deadline)
					defer cancel()
				}
				var attempts []int
				start := time.Now()
				transport := blobTestTransport(func(req *http.Request) (*http.Response, error) {
					attempts = append(attempts, int(time.Since(start)/time.Second))
					if len(attempts) == test.stallAt {
						<-req.Context().Done()
						return nil, req.Context().Err()
					}
					return &http.Response{
						StatusCode: http.StatusTooManyRequests,
						Header:     http.Header{"Retry-After": {test.retryAfter}},
						Body:       http.NoBody,
					}, nil
				})
				cache := blobCache{dir: dir, next: transport, idle: blobIdleTimeout, pause: blobPauseBase}
				req := blobRequest(t, "example.invalid", "lib/throttled", strings.Repeat("a", 64)).WithContext(ctx)
				_, err := getBlob(cache, req)
				if test.wantError != nil {
					if !errors.Is(err, test.wantError) {
						t.Fatalf("got %v, want %v", err, test.wantError)
					}
				} else if err == nil || !strings.Contains(err.Error(), test.wantText) {
					t.Fatalf("got %v, want %q", err, test.wantText)
				}
				if !slices.Equal(attempts, test.attempts) || time.Since(start) != test.elapsed {
					t.Fatalf("attempts at %v seconds, elapsed %s; want %v after %s", attempts, time.Since(start), test.attempts, test.elapsed)
				}
			})
		})
	}
}

func TestRetryAfterDelay(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	for _, test := range []struct {
		value string
		want  time.Duration
	}{
		{" 30 ", 30 * time.Second},
		{"0", 0},
		{"", 0},
		{"-1", 0},
		{"4294967296000x", 0},
		{"9999999999999999999999", blobRetryAfterCap + time.Second},
		{now.Add(45 * time.Second).Format(http.TimeFormat), 45 * time.Second},
		{now.Add(-time.Minute).Format(http.TimeFormat), 0},
	} {
		if got := retryAfterDelay(test.value, now); got != test.want {
			t.Errorf("Retry-After %q gave %s, want %s", test.value, got, test.want)
		}
	}
}

func TestBlobCacheReturns403And404WithoutRetry(t *testing.T) {
	for _, code := range []int{http.StatusForbidden, http.StatusNotFound} {
		t.Run(strconv.Itoa(code), func(t *testing.T) {
			attempts := 0
			transport := blobTestTransport(func(*http.Request) (*http.Response, error) {
				attempts++
				return &http.Response{
					StatusCode: code,
					Header:     http.Header{"Retry-After": {"60"}},
					Body:       io.NopCloser(strings.NewReader("registry error")),
				}, nil
			})
			cache := testCache(t.TempDir(), transport)
			req := blobRequest(t, "example.invalid", "lib/missing", strings.Repeat("a", 64))
			resp, err := cache.RoundTrip(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			if resp.StatusCode != code || string(body) != "registry error" || err != nil || attempts != 1 {
				t.Fatalf("got status %d, body %q, error %v after %d attempts", resp.StatusCode, body, err, attempts)
			}
		})
	}
}

type cancelOnSecondCheck struct {
	context.Context
	cancel context.CancelFunc
	checks int
}

func (c *cancelOnSecondCheck) Err() error {
	c.checks++
	if c.checks == 2 {
		c.cancel()
	}
	return c.Context.Err()
}

func TestBlobCacheCancellationDuringVerification(t *testing.T) {
	blob := bytes.Repeat([]byte("x"), 96<<10)
	sum := sha256.Sum256(blob)
	digest := hex.EncodeToString(sum[:])
	partial := writePartial(t, t.TempDir(), digest, blob)
	path := strings.TrimSuffix(partial, ".partial")

	t.Run("promotion keeps partial", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		ctx = &cancelOnSecondCheck{Context: ctx, cancel: cancel}
		if err := promote(ctx, partial, path, digest); !errors.Is(err, context.Canceled) {
			t.Fatalf("promote gave %v, want context canceled", err)
		}
		got, err := os.ReadFile(partial)
		if err != nil || !bytes.Equal(got, blob) {
			t.Fatalf("partial content after cancellation: %d bytes, error %v", len(got), err)
		}
	})
	t.Run("cache hit returns cancellation", func(t *testing.T) {
		if err := os.WriteFile(path, blob, 0o644); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		ctx = &cancelOnSecondCheck{Context: ctx, cancel: cancel}
		req := blobRequest(t, "example.invalid", "lib/cached", digest).WithContext(ctx)
		resp, err := cachedResponse(req, path, digest)
		if resp != nil {
			resp.Body.Close()
			t.Fatal("returned a cache hit after cancellation")
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("got %v, want context canceled", err)
		}
	})
}

func TestBlobCacheGivesUpAtTheAttemptLimit(t *testing.T) {
	host, hits := startCDN(t, serveRanges)
	ref, hex, _ := pushLayer(t, host, "lib/slow:1.0")
	var breaks atomic.Int64
	breaks.Store(blobAttempts * 2)
	_, err := pullLayout(context.Background(), testCache(t.TempDir(), breakBodies{next: http.DefaultTransport, hex: hex, after: 1, breaks: &breaks}), ref, filepath.Join(t.TempDir(), "slow.tar"), linuxARM64)
	want := strconv.Itoa(blobAttempts) + " attempts"
	if err == nil || !strings.Contains(err.Error(), "sha256:"+hex) || !strings.Contains(err.Error(), want) {
		t.Fatalf("error %v, want one that names sha256:%s and %s", err, hex, want)
	}
	if got := len(hits(hex)); got != blobAttempts {
		t.Fatalf("%d requests for the blob, want %d", got, blobAttempts)
	}
}

func TestBlobCacheDownloadsABlobOnceForTwoCallers(t *testing.T) {
	host, hits := startCDN(t, func(w http.ResponseWriter, r *http.Request, hex string, blob []byte, hit int) {
		if hit == 0 {
			time.Sleep(100 * time.Millisecond)
		}
		serveRanges(w, r, hex, blob, hit)
	})
	_, hex, want := pushLayer(t, host, "lib/shared:1.0")
	cache := testCache(t.TempDir(), http.DefaultTransport)
	requests := []*http.Request{blobRequest(t, host, "lib/shared", hex), blobRequest(t, host, "lib/shared", hex)}
	bodies := make([][]byte, 2)
	errs := make([]error, 2)
	var wg sync.WaitGroup
	for i := range 2 {
		wg.Go(func() {
			bodies[i], errs[i] = getBlob(cache, requests[i])
		})
	}
	wg.Wait()
	for i := range 2 {
		if errs[i] != nil {
			t.Fatal(errs[i])
		}
		if !bytes.Equal(bodies[i], want) {
			t.Fatalf("caller %d got the wrong blob", i)
		}
	}
	if got := len(hits(hex)); got != 1 {
		t.Fatalf("%d downloads of the blob, want 1", got)
	}
}

func TestBlobCacheSendsRangeButNoAuthorizationToTheCDN(t *testing.T) {
	host, hits := startCDN(t, serveRanges)
	_, hex, want := pushLayer(t, host, "lib/private:1.0")
	dir := t.TempDir()
	writePartial(t, dir, hex, want[:100])
	req := blobRequest(t, host, "lib/private", hex)
	req.Header.Set("Authorization", "Bearer registry-token")
	got, err := getBlob(testCache(dir, http.DefaultTransport), req)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatal("wrong blob")
	}
	if got := hits(hex); !slices.Equal(got, []cdnHit{{hex: hex, rng: "bytes=100-"}}) {
		t.Fatalf("cdn requests %+v, want one Range request without Authorization", got)
	}
}

func blobRequest(t *testing.T, host, repository, hex string) *http.Request {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, "http://"+host+"/v2/"+repository+"/blobs/sha256:"+hex, nil)
	if err != nil {
		t.Fatal(err)
	}
	return req
}

func getBlob(cache blobCache, req *http.Request) ([]byte, error) {
	resp, err := cache.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	return io.ReadAll(resp.Body)
}
