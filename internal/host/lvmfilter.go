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
	lvmFilterLine  = "\tglobal_filter = [ \"r|^/dev/rbd|\", \"r|^/dev/nbd|\", \"r|^/dev/mapper/luks-rbd-|\" ]\n"
	lvmFilterBlock = lvmFilterBegin + "devices {\n" + lvmFilterLine + "}\n" + lvmFilterEnd
	// lvmFilterInline goes into a devices section that the operator wrote.
	lvmFilterInline = lvmFilterBegin + lvmFilterLine + lvmFilterEnd
)

// EnsureLVMFilter keeps the LVM tools of the host off the RBD and NBD devices,
// and the LUKS mappings on them, that the CSI driver makes for guest volumes. Without the filter the host
// scans and auto-activates the LVM volumes of the guests, and lvm2-monitor
// hangs the shutdown when it reads an RBD device whose cluster is unreachable.
// The filter goes to lvmlocal.conf: as its own devices section, or into the
// devices section that is already there. It returns a reason when it leaves
// the host alone: no lvm2, or a global_filter that the operator set.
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
		return "lvm.conf sets devices/global_filter: add \"r|^/dev/rbd|\", \"r|^/dev/nbd|\" and \"r|^/dev/mapper/luks-rbd-|\" to it", nil
	}
	path := filepath.Join(dir, "lvmlocal.conf")
	current, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	rest := withoutLVMFilterBlock(current)
	if lvmSets(rest, "global_filter") {
		return "lvmlocal.conf sets devices/global_filter: add \"r|^/dev/rbd|\", \"r|^/dev/nbd|\" and \"r|^/dev/mapper/luks-rbd-|\" to it", nil
	}
	var next string
	if lvmSets(rest, "devices") {
		merged, ok := intoDevicesSection(rest)
		if !ok {
			return "lvmlocal.conf has a devices section on one line: add global_filter = [ \"r|^/dev/rbd|\", \"r|^/dev/nbd|\", \"r|^/dev/mapper/luks-rbd-|\" ] to it", nil
		}
		next = merged
	} else {
		if len(rest) > 0 && !bytes.HasSuffix(rest, []byte("\n")) {
			rest = append(rest, '\n')
		}
		next = string(rest) + lvmFilterBlock
	}
	if next == string(current) {
		return "", nil
	}
	_, err = ReplaceFile(path, next, 0o644)
	return "", err
}

// intoDevicesSection puts the filter right after the line that opens the
// first devices section. LVM reads a repeated section of one file in a way
// that depends on its version, so the filter does not open a second one.
func intoDevicesSection(content []byte) (string, bool) {
	lines := strings.SplitAfter(string(content), "\n")
	for i, line := range lines {
		setting, _, _ := strings.Cut(line, "#")
		rest, ok := strings.CutPrefix(strings.TrimSpace(setting), "devices")
		if !ok {
			continue
		}
		rest = strings.TrimSpace(rest)
		switch {
		case rest == "{":
		case rest == "" && i+1 < len(lines) && strings.TrimSpace(lines[i+1]) == "{":
			i++
		default:
			return "", false
		}
		if !strings.HasSuffix(lines[i], "\n") {
			lines[i] += "\n"
		}
		return strings.Join(lines[:i+1], "") + lvmFilterInline + strings.Join(lines[i+1:], ""), true
	}
	return "", false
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
