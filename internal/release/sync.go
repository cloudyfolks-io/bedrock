package release

import (
	"errors"
	"os"
)

// SyncPath flushes a file or a directory to disk.
func SyncPath(path string) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(file.Sync(), file.Close())
}
