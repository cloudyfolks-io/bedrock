package release

import (
	"io"
	"os"
)

// pacedSyncEvery is how much PacedCopy writes between two fsyncs. A bundle is
// several GB; written in one go, its dirty pages pile up and the kernel writes
// them back in a burst that delays the fsyncs of etcd on the same disk long
// enough to miss lease renewals (on the simulated fabric the API VIP moved
// while a 7.7 GB bundle was copied onto a controller).
var pacedSyncEvery int64 = 64 << 20

// pacedSync flushes a file to disk; tests count its calls.
var pacedSync = (*os.File).Sync

// PacedCopy copies r into file and syncs the file every pacedSyncEvery bytes,
// so the writeback of a large file stays small.
func PacedCopy(file *os.File, r io.Reader) (int64, error) {
	return io.Copy(&pacedWriter{file: file}, r)
}

type pacedWriter struct {
	file    *os.File
	pending int64
}

func (w *pacedWriter) Write(p []byte) (int, error) {
	n, err := w.file.Write(p)
	w.pending += int64(n)
	if err == nil && w.pending >= pacedSyncEvery {
		w.pending = 0
		err = pacedSync(w.file)
	}
	return n, err
}
