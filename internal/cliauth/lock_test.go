package cliauth

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestLockCacheStopsWaitingWithItsContext(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tokens.json")
	unlock, err := LockCache(context.Background(), path, func() { t.Error("nobody holds the lock") })
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	waits := 0
	if _, err := LockCache(ctx, path, func() { waits++ }); !errors.Is(err, context.DeadlineExceeded) || waits != 1 {
		t.Fatalf("err %v, waits %d", err, waits)
	}
	unlock()
	again, err := LockCache(context.Background(), path, func() { t.Error("the lock is free") })
	if err != nil {
		t.Fatal(err)
	}
	again()
}

// The kubectl plugin runs on Windows too.
func TestPackageBuildsForWindows(t *testing.T) {
	build := exec.Command("go", "build", ".")
	build.Env = append(os.Environ(), "GOOS=windows", "GOARCH=amd64", "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
}
