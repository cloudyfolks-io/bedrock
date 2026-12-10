package host

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

const (
	lvmFilterBegin = "# BEGIN bedrock: LVM ignores the Ceph RBD and NBD devices of the guests\n"
	lvmFilterEnd   = "# END bedrock\n"
	lvmFilterBlock = lvmFilterBegin + "devices {\n\tglobal_filter = [ \"r|^/dev/rbd|\", \"r|^/dev/nbd|\" ]\n}\n" + lvmFilterEnd
)

// EnsureLVMFilter keeps the LVM tools of the host off the RBD and NBD devices
// that the CSI driver maps for guest volumes. Without the filter the host
// scans and auto-activates the LVM volumes of the guests, and lvm2-monitor
// hangs the shutdown when it reads an RBD device whose cluster is unreachable.
// It returns a reason when it leaves the host alone.
func EnsureLVMFilter(root string) (string, error) {
	dir := filepath.Join(root, "etc", "lvm")
	main, err := os.ReadFile(filepath.Join(dir, "lvm.conf"))
	if errors.Is(err, fs.ErrNotExist) {
		return "lvm2 is not installed", nil
	}
	if err != nil {
		return "", err
	}
	if lvmSets(main, "global_filter") {
		return "lvm.conf sets devices/global_filter: add \"r|^/dev/rbd|\" and \"r|^/dev/nbd|\" to it", nil
	}
	path := filepath.Join(dir, "lvmlocal.conf")
	current, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	rest := withoutLVMFilterBlock(current)
	if lvmSets(rest, "devices") {
		return "lvmlocal.conf has a devices section: add global_filter = [ \"r|^/dev/rbd|\", \"r|^/dev/nbd|\" ] to it", nil
	}
	if len(rest) > 0 && !bytes.HasSuffix(rest, []byte("\n")) {
		rest = append(rest, '\n')
	}
	_, err = ReplaceFile(path, string(rest)+lvmFilterBlock, 0o644)
	return "", err
}

func withoutLVMFilterBlock(content []byte) []byte {
	begin := bytes.Index(content, []byte(lvmFilterBegin))
	if begin < 0 {
		return bytes.Clone(content)
	}
	end := bytes.Index(content[begin:], []byte(lvmFilterEnd))
	if end < 0 {
		return bytes.Clone(content[:begin])
	}
	return append(bytes.Clone(content[:begin]), content[begin+end+len(lvmFilterEnd):]...)
}

// lvmSets reports whether an uncommented line of an LVM config file starts
// with the key, as a setting (key =) or as a section (key {).
func lvmSets(content []byte, key string) bool {
	for _, line := range strings.Split(string(content), "\n") {
		line, _, _ = strings.Cut(line, "#")
		rest, ok := strings.CutPrefix(strings.TrimSpace(line), key)
		if !ok {
			continue
		}
		rest = strings.TrimSpace(rest)
		if strings.HasPrefix(rest, "=") || strings.HasPrefix(rest, "{") || (rest == "" && key == "devices") {
			return true
		}
	}
	return false
}
