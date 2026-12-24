package host

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const ubuntuLVMLocal = "# This is a local configuration file template.\nlocal {\n\t# system_id = \"host1\"\n}\n"

func readLVMLocal(t *testing.T, root string) string {
	t.Helper()
	content, err := os.ReadFile(filepath.Join(root, "etc", "lvm", "lvmlocal.conf"))
	if err != nil {
		t.Fatal(err)
	}
	return string(content)
}

func TestLVMFilterRejectsRBDAndNBDAndKeepsTheLocalSection(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, filepath.Join(root, "etc", "lvm", "lvm.conf"), "devices {\n\t# global_filter = [ \"a|.*|\" ]\n\tdir = \"/dev\"\n}\n")
	writeTestFile(t, filepath.Join(root, "etc", "lvm", "lvmlocal.conf"), ubuntuLVMLocal)
	for range 2 {
		skipped, err := EnsureLVMFilter(root)
		if err != nil || skipped != "" {
			t.Fatalf("EnsureLVMFilter = %q, %v", skipped, err)
		}
	}
	want := ubuntuLVMLocal + lvmFilterBlock
	if got := readLVMLocal(t, root); got != want {
		t.Fatalf("lvmlocal.conf\n%s\nwant\n%s", got, want)
	}
	if !strings.Contains(want, `global_filter = [ "r|^/dev/rbd|", "r|^/dev/nbd|", "r|^/dev/mapper/luks-rbd-|" ]`) {
		t.Fatal("the filter must reject RBD, NBD and LUKS devices")
	}
}

func TestLVMFilterReplacesAnOlderBlock(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, filepath.Join(root, "etc", "lvm", "lvm.conf"), "")
	writeTestFile(t, filepath.Join(root, "etc", "lvm", "lvmlocal.conf"), ubuntuLVMLocal+lvmFilterBegin+"devices {\n\tglobal_filter = [ \"r|^/dev/rbd|\" ]\n}\n"+lvmFilterEnd)
	if skipped, err := EnsureLVMFilter(root); err != nil || skipped != "" {
		t.Fatalf("EnsureLVMFilter = %q, %v", skipped, err)
	}
	if got := readLVMLocal(t, root); got != ubuntuLVMLocal+lvmFilterBlock {
		t.Fatalf("lvmlocal.conf\n%s", got)
	}
}

func TestLVMFilterLeavesAFilterOfTheOperatorAlone(t *testing.T) {
	for name, files := range map[string]map[string]string{
		"global_filter in lvm.conf":      {"lvm.conf": "devices {\n\tglobal_filter = [ \"r|^/dev/sdz|\" ]\n}\n", "lvmlocal.conf": ubuntuLVMLocal},
		"global_filter in lvmlocal.conf": {"lvm.conf": "", "lvmlocal.conf": "devices {\n\tglobal_filter = [ \"a|.*|\" ]\n}\n"},
		"devices on one line":            {"lvm.conf": "", "lvmlocal.conf": "devices { filter = [ \"a|.*|\" ] }\n"},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			for file, content := range files {
				writeTestFile(t, filepath.Join(root, "etc", "lvm", file), content)
			}
			skipped, err := EnsureLVMFilter(root)
			if err != nil || !strings.Contains(skipped, "/dev/rbd") {
				t.Fatalf("EnsureLVMFilter = %q, %v", skipped, err)
			}
			if got := readLVMLocal(t, root); got != files["lvmlocal.conf"] {
				t.Fatalf("lvmlocal.conf changed to %q", got)
			}
		})
	}
}

func TestLVMFilterMergesIntoTheDevicesSectionOfTheOperator(t *testing.T) {
	for name, local := range map[string]string{
		"brace on the line": "# site settings\ndevices {\n\tfilter = [ \"a|.*|\" ]\n}\nlocal {\n}\n",
		"brace below":       "devices\n{\n\tscan = [ \"/dev\" ]\n}\n",
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			writeTestFile(t, filepath.Join(root, "etc", "lvm", "lvm.conf"), "")
			writeTestFile(t, filepath.Join(root, "etc", "lvm", "lvmlocal.conf"), local)
			for range 2 {
				if skipped, err := EnsureLVMFilter(root); err != nil || skipped != "" {
					t.Fatalf("EnsureLVMFilter = %q, %v", skipped, err)
				}
			}
			got := readLVMLocal(t, root)
			sections := 0
			for _, line := range strings.Split(got, "\n") {
				if strings.HasPrefix(line, "devices") {
					sections++
				}
			}
			if sections != 1 || strings.Count(got, "global_filter") != 1 {
				t.Fatalf("one devices section with one filter, got\n%s", got)
			}
			open := strings.Index(got, "{")
			filter := strings.Index(got, "global_filter")
			closing := strings.Index(got, "}")
			if !(open < filter && filter < closing) {
				t.Fatalf("the filter must be inside the devices section\n%s", got)
			}
			if string(withoutLVMFilterBlock([]byte(got))) != local {
				t.Fatalf("removing the marked lines must give the file of the operator back\n%s", got)
			}
		})
	}
}

func TestLVMFilterSkipsAHostWithoutLVM(t *testing.T) {
	root := t.TempDir()
	skipped, err := EnsureLVMFilter(root)
	if err != nil || skipped != "lvm2 is not installed" {
		t.Fatalf("EnsureLVMFilter = %q, %v", skipped, err)
	}
	if _, err := os.Stat(filepath.Join(root, "etc", "lvm")); !os.IsNotExist(err) {
		t.Fatalf("created /etc/lvm: %v", err)
	}
}
