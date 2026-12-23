package forward

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/cloudyfolks-io/bedrock/internal/audit"
)

// A file is known by the start of its first line, which holds the auditID.
// Rotation renames the file, and the file system gives a new file the inode of
// a removed one, so neither name nor inode says which file it is.
const identityBytes = 4096

var errRotated = errors.New("the audit log rotated while it was read")

type logFile struct {
	path string
	id   string
	size int64
}

type position struct {
	File   string `json:"file"`
	Offset int64  `json:"offset"`
}

type batch struct {
	events []json.RawMessage
	next   position
	// skipped counts the lines that are no JSON, which no receiver takes.
	skipped int
}

// scan returns the log files with a complete start, the oldest first. The
// backups of the API server carry their time in the name.
func scan(dir string) ([]logFile, error) {
	for range 3 {
		names, err := logNames(dir)
		if err != nil {
			return nil, err
		}
		files, err := identify(dir, names)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		after, err := logNames(dir)
		if err != nil {
			return nil, err
		}
		if slices.Equal(names, after) {
			return files, nil
		}
	}
	return nil, errRotated
}

func logNames(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	extension := filepath.Ext(audit.LogFile)
	prefix := strings.TrimSuffix(audit.LogFile, extension) + "-"
	var names []string
	current := false
	for _, entry := range entries {
		switch name := entry.Name(); {
		case name == audit.LogFile:
			current = true
		case strings.HasPrefix(name, prefix) && strings.HasSuffix(name, extension):
			names = append(names, name)
		}
	}
	slices.Sort(names)
	if current {
		names = append(names, audit.LogFile)
	}
	return names, nil
}

func identify(dir string, names []string) ([]logFile, error) {
	var files []logFile
	for _, name := range names {
		file, err := os.Open(filepath.Join(dir, name))
		if err != nil {
			return nil, err
		}
		id, err := identity(file)
		if err != nil {
			file.Close()
			return nil, err
		}
		info, err := file.Stat()
		file.Close()
		if err != nil {
			return nil, err
		}
		if id != "" {
			files = append(files, logFile{path: filepath.Join(dir, name), id: id, size: info.Size()})
		}
	}
	return files, nil
}

// identity is empty while the file has no complete start yet.
func identity(file *os.File) (string, error) {
	start := make([]byte, identityBytes)
	n, err := file.ReadAt(start, 0)
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	start = start[:n]
	if end := bytes.IndexByte(start, '\n'); end >= 0 {
		start = start[:end]
	} else if n < identityBytes {
		return "", nil
	}
	sum := sha256.Sum256(start)
	return hex.EncodeToString(sum[:]), nil
}

// locate returns the file of the position and the offset in it. lost says that
// the file of the position is gone, so reading starts at the oldest file.
func locate(files []logFile, at position) (index int, offset int64, lost bool) {
	if at.File == "" || len(files) == 0 {
		return 0, 0, false
	}
	index = slices.IndexFunc(files, func(file logFile) bool { return file.id == at.File })
	if index < 0 {
		return 0, 0, true
	}
	if at.Offset > files[index].size {
		return index, 0, false
	}
	return index, at.Offset, false
}

func pendingBytes(files []logFile, at position) int64 {
	index, offset, _ := locate(files, at)
	var pending int64
	for i := index; i < len(files); i++ {
		pending += files[i].size
	}
	return pending - offset
}

// read returns the next events after the position. It opens one file at a time
// and closes it before it returns: an open file that the API server removes
// would keep its space on the disk while the receiver is down.
func read(files []logFile, at position, maxEvents, maxBytes int) (batch, error) {
	if len(files) == 0 {
		return batch{next: at}, nil
	}
	index, offset, _ := locate(files, at)
	for {
		out, err := readFile(files[index], offset, maxEvents, maxBytes)
		if err != nil {
			return batch{}, err
		}
		if out.next.Offset > offset || index == len(files)-1 {
			return out, nil
		}
		index, offset = index+1, 0
	}
}

func readFile(file logFile, offset int64, maxEvents, maxBytes int) (batch, error) {
	opened, err := os.Open(file.path)
	if err != nil {
		return batch{}, err
	}
	defer opened.Close()
	id, err := identity(opened)
	if err != nil {
		return batch{}, err
	}
	if id != file.id {
		return batch{}, errRotated
	}
	if _, err := opened.Seek(offset, io.SeekStart); err != nil {
		return batch{}, err
	}
	out := batch{next: position{File: file.id, Offset: offset}}
	lines := bufio.NewReader(opened)
	size := 0
	for len(out.events) < maxEvents && size < maxBytes {
		line, err := lines.ReadBytes('\n')
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return batch{}, fmt.Errorf("read %s: %w", file.path, err)
		}
		if size > 0 && size+len(line) > maxBytes {
			return out, nil
		}
		out.next.Offset += int64(len(line))
		if !json.Valid(line) {
			out.skipped++
			continue
		}
		size += len(line)
		out.events = append(out.events, json.RawMessage(bytes.TrimSpace(line)))
	}
	return out, nil
}
