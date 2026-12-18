package release

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	blobIdleTimeout      = 60 * time.Second
	blobPauseBase        = time.Second
	blobPauseCap         = 30 * time.Second
	blobAttempts         = 500
	blobStalls           = 3
	blobRateLimitRetries = 5
	blobRateLimitTimeout = 3 * time.Minute
	blobRetryAfterCap    = time.Minute
)

var (
	blobPath   = regexp.MustCompile(`^/v2/.+/blobs/sha256:([a-f0-9]{64})$`)
	errStalled = errors.New("no bytes received within the idle timeout")
)

type blobCache struct {
	dir   string
	next  http.RoundTripper
	idle  time.Duration
	pause time.Duration
}

type blobRateLimitError struct {
	retryAfter string
}

func (blobRateLimitError) Error() string { return "status 429 Too Many Requests" }

func (c blobCache) RoundTrip(req *http.Request) (*http.Response, error) {
	match := blobPath.FindStringSubmatch(req.URL.Path)
	if req.Method != http.MethodGet || match == nil {
		return c.next.RoundTrip(req)
	}
	path := filepath.Join(c.dir, "blobs", "sha256", match[1])
	lock, err := lockFile(req.Context(), path+".lock")
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	if resp, err := cachedResponse(req, path, match[1]); err == nil {
		return resp, nil
	}
	return c.download(req, path, match[1])
}

func (c blobCache) download(req *http.Request, path, digest string) (*http.Response, error) {
	partial := path + ".partial"
	stalls, rateLimits := 0, 0
	for attempt := 1; ; attempt++ {
		ctx := req.Context()
		if err := blobContextErr(ctx); err != nil {
			return nil, err
		}
		before := fileSize(partial)
		resp, err := c.fetch(req, partial)
		if ctxErr := blobContextErr(ctx); ctxErr != nil {
			if resp != nil {
				resp.Body.Close()
			}
			return nil, ctxErr
		}
		if resp != nil {
			return resp, nil
		}
		if err == nil {
			err = promote(ctx, partial, path, digest)
		}
		if err == nil {
			return cachedResponse(req, path, digest)
		}
		if ctxErr := blobContextErr(ctx); ctxErr != nil {
			return nil, ctxErr
		}
		var pause time.Duration
		if limited, ok := err.(blobRateLimitError); ok {
			rateLimits++
			if rateLimits > blobRateLimitRetries || attempt >= blobAttempts {
				return nil, fmt.Errorf("blob sha256:%s failed after %d attempts: %w", digest, attempt, err)
			}
			pause = max(backoff(c.pause, rateLimits), retryAfterDelay(limited.retryAfter, time.Now()))
			if pause > blobRetryAfterCap {
				return nil, fmt.Errorf("blob sha256:%s: %w; Retry-After exceeds %s", digest, err, blobRetryAfterCap)
			}
			if rateLimits == 1 {
				// Bound the recovery window, including time in flight, from the first 429.
				ctx, cancel := context.WithTimeout(ctx, blobRateLimitTimeout)
				defer cancel()
				req = req.WithContext(ctx)
			}
		} else {
			stalls = nextStalls(stalls, before, fileSize(partial))
			if stalls >= blobStalls || attempt >= blobAttempts {
				return nil, fmt.Errorf("blob sha256:%s failed after %d attempts, %d in a row without progress: %v", digest, attempt, stalls, err)
			}
			pause = backoff(c.pause, stalls)
		}
		if err := sleep(req.Context(), pause); err != nil {
			return nil, err
		}
	}
}

func (c blobCache) fetch(req *http.Request, partial string) (*http.Response, error) {
	offset := fileSize(partial)
	ctx, cancel := context.WithCancelCause(req.Context())
	defer cancel(nil)
	timer := time.AfterFunc(c.idle, func() { cancel(errStalled) })
	defer timer.Stop()
	out := req.Clone(ctx)
	if offset > 0 {
		out.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
	}
	resp, err := (&http.Client{Transport: c.next}).Do(out)
	if err != nil {
		return nil, stallCause(ctx, err)
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusOK:
		return nil, stallCause(ctx, writeFrom(partial, 0, resp.Body, timer, c.idle))
	case resp.StatusCode == http.StatusPartialContent && rangeStart(resp) == offset:
		return nil, stallCause(ctx, writeFrom(partial, offset, resp.Body, timer, c.idle))
	case resp.StatusCode == http.StatusRequestedRangeNotSatisfiable && offset > 0:
		return nil, nil
	case resp.StatusCode == http.StatusPartialContent:
		return nil, errors.Join(fmt.Errorf("Content-Range %q does not start at %d", resp.Header.Get("Content-Range"), offset), os.Remove(partial))
	case resp.StatusCode == http.StatusTooManyRequests:
		return nil, blobRateLimitError{retryAfter: resp.Header.Get("Retry-After")}
	case retryableStatus(resp.StatusCode):
		return nil, fmt.Errorf("status %s", resp.Status)
	default:
		return buffered(resp)
	}
}

func lockFile(ctx context.Context, path string) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	for {
		if err = ctx.Err(); err != nil {
			break
		}
		err = syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			if err = ctx.Err(); err == nil {
				return file, nil
			}
			break
		}
		if err == syscall.EINTR {
			continue
		}
		if err != syscall.EWOULDBLOCK {
			break
		}
		if err = sleep(ctx, 50*time.Millisecond); err != nil {
			break
		}
	}
	file.Close()
	return nil, err
}

func writeFrom(path string, offset int64, body io.Reader, timer *time.Timer, idle time.Duration) error {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	if err := file.Truncate(offset); err != nil {
		file.Close()
		return err
	}
	if _, err := file.Seek(offset, io.SeekStart); err != nil {
		file.Close()
		return err
	}
	return firstError(copyWhileAlive(file, body, timer, idle), file.Close())
}

func copyWhileAlive(dst io.Writer, src io.Reader, timer *time.Timer, idle time.Duration) error {
	buf := make([]byte, 64<<10)
	for {
		n, err := src.Read(buf)
		if n > 0 {
			timer.Reset(idle)
			if _, werr := dst.Write(buf[:n]); werr != nil {
				return werr
			}
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

func stallCause(ctx context.Context, err error) error {
	if err != nil && errors.Is(context.Cause(ctx), errStalled) {
		return errStalled
	}
	return err
}

func rangeStart(resp *http.Response) int64 {
	var start int64
	if _, err := fmt.Sscanf(resp.Header.Get("Content-Range"), "bytes %d-", &start); err != nil {
		return -1
	}
	return start
}

func retryableStatus(code int) bool {
	return code == http.StatusRequestTimeout || code >= http.StatusInternalServerError
}

func retryAfterDelay(value string, now time.Time) time.Duration {
	value = strings.TrimSpace(value)
	// Parse at most 32 bits so converting seconds to Duration cannot overflow.
	seconds, err := strconv.ParseUint(value, 10, 32)
	if err == nil {
		return time.Duration(seconds) * time.Second
	}
	if errors.Is(err, strconv.ErrRange) && strings.Trim(value, "0123456789") == "" {
		return blobRetryAfterCap + time.Second
	}
	if date, err := http.ParseTime(value); err == nil {
		return max(0, date.Sub(now))
	}
	return 0
}

func buffered(resp *http.Response) (*http.Response, error) {
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	copied := *resp
	copied.Body = io.NopCloser(bytes.NewReader(body))
	return &copied, nil
}

func promote(ctx context.Context, partial, path, digest string) error {
	file, err := openVerified(ctx, partial, digest)
	if err != nil {
		if ctxErr := blobContextErr(ctx); ctxErr != nil {
			return ctxErr
		}
		return errors.Join(err, os.Remove(partial))
	}
	if err := file.Close(); err != nil {
		return err
	}
	if err := blobContextErr(ctx); err != nil {
		return err
	}
	return os.Rename(partial, path)
}

func nextStalls(stalls int, before, after int64) int {
	if after > before {
		return 0
	}
	return stalls + 1
}

func backoff(base time.Duration, stalls int) time.Duration {
	pause := base
	for range stalls {
		pause *= 5
	}
	return min(pause, blobPauseCap)
}

func sleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func fileSize(path string) int64 {
	info, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return info.Size()
}

func cachedResponse(req *http.Request, path, digest string) (*http.Response, error) {
	file, err := openVerified(req.Context(), path, digest)
	if err != nil {
		return nil, err
	}
	return fileResponse(req, file)
}

func openVerified(ctx context.Context, path, want string) (*os.File, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	sum := sha256.New()
	_, err = io.Copy(sum, blobContextReader{ctx: ctx, reader: file})
	if err == nil {
		err = blobContextErr(ctx)
	}
	if err != nil {
		file.Close()
		return nil, err
	}
	if hex.EncodeToString(sum.Sum(nil)) != want {
		file.Close()
		return nil, fmt.Errorf("%s does not match sha256:%s", path, want)
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		file.Close()
		return nil, err
	}
	return file, nil
}

type blobContextReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r blobContextReader) Read(p []byte) (int, error) {
	if err := blobContextErr(r.ctx); err != nil {
		return 0, err
	}
	return r.reader.Read(p)
}

func blobContextErr(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if deadline, ok := ctx.Deadline(); ok && !time.Now().Before(deadline) {
		return context.DeadlineExceeded
	}
	return nil
}

func fileResponse(req *http.Request, file *os.File) (*http.Response, error) {
	info, err := file.Stat()
	if err == nil {
		err = blobContextErr(req.Context())
	}
	if err != nil {
		file.Close()
		return nil, err
	}
	return &http.Response{
		Status:        "200 OK",
		StatusCode:    http.StatusOK,
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        http.Header{"Content-Length": {strconv.FormatInt(info.Size(), 10)}, "Content-Type": {"application/octet-stream"}},
		ContentLength: info.Size(),
		Body:          file,
		Request:       req,
	}, nil
}
