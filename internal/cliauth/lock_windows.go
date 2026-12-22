package cliauth

import (
	"os"

	"golang.org/x/sys/windows"
)

// The lock ends when the file is closed.
func lockExclusive(file *os.File) error {
	return windows.LockFileEx(windows.Handle(file.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK, 0, 1, 0, new(windows.Overlapped))
}
