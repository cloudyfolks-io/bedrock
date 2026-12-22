//go:build !windows

package release

import (
	"errors"
	"os"
	"syscall"
)

const openImportFlags = os.O_RDONLY | syscall.O_NOFOLLOW | syscall.O_NONBLOCK

// tryLock takes the exclusive lock of the file. busy is true when the
// caller may try again.
func tryLock(file *os.File) (busy bool, err error) {
	err = syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	return errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EINTR), err
}
