package release

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

// The release code runs on Linux; Windows builds it only for the kubectl
// plugin, which shares a package with it.
const openImportFlags = os.O_RDONLY

func tryLock(file *os.File) (busy bool, err error) {
	err = windows.LockFileEx(windows.Handle(file.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, new(windows.Overlapped))
	return errors.Is(err, windows.ERROR_LOCK_VIOLATION), err
}
