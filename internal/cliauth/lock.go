package cliauth

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

const lockRetry = 100 * time.Millisecond

// LockCache serializes the commands that read and renew one token cache. A
// refresh token works once: two processes that spend the same one sign the
// user out. It calls waiting once when another command holds the lock.
func LockCache(ctx context.Context, path string, waiting func()) (func(), error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	file, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	for first := true; ; first = false {
		locked, err := tryLock(file)
		if err != nil {
			file.Close()
			return nil, err
		}
		if locked {
			return func() { _ = file.Close() }, nil
		}
		if first {
			waiting()
		}
		select {
		case <-ctx.Done():
			file.Close()
			return nil, fmt.Errorf("lock %s: %w", path+".lock", ctx.Err())
		case <-time.After(lockRetry):
		}
	}
}
