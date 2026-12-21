package main

import (
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestArchiveMountUsesFDIdentityInsteadOfStatfsType(t *testing.T) {
	const inputs = "/var/tmp/bedrock-inputs"
	const root = "20 1 8:1 / / rw,relatime - ext4 /dev/vda1 rw\n"
	const mounted = "31 20 0:44 / " + inputs + " ro,nosuid,nodev,relatime shared:2 - 9p brinputs ro,trans=virtio,version=9p2000.L\n"
	const fdinfo = "pos:\t0\nflags:\t02104000\nmnt_id:\t31\nino:\t1\n"
	// Linux 9p2000.L can forward EXT4_SUPER_MAGIC from the backing store.
	fs := unix.Statfs_t{Type: unix.EXT4_SUPER_MAGIC, Flags: unix.ST_RDONLY}
	if err := checkArchiveMount(inputs, fs, fdinfo, root+mounted); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name        string
		fdinfo      string
		mountinfo   string
		expectError string
	}{
		{"backing ext4 FD", "mnt_id:\t20\n", mounted, "descriptor differs"},
		{"detached FD", "mnt_id:\t99\n", mounted, "descriptor differs"},
		{"duplicate FD IDs", fdinfo + "mnt_id:\t31\n", mounted, "invalid supplemental archive mount ID"},
		{"no FD ID", "pos:\t0\n", mounted, "invalid supplemental archive mount ID"},
		{"wrong source", fdinfo, strings.Replace(mounted, "9p brinputs", "9p another", 1), "not on the brinputs"},
		{"wrong type", fdinfo, strings.Replace(mounted, "9p brinputs", "ext4 brinputs", 1), "not on the brinputs"},
		{"bound subdirectory", fdinfo, strings.Replace(mounted, " / "+inputs, " /nested "+inputs, 1), "not on the brinputs"},
		{"writable mount", fdinfo, strings.Replace(mounted, "ro,nosuid", "rw,nosuid", 1), "requires ro,nodev,nosuid"},
		{"missing mount options", fdinfo, strings.Replace(mounted, ",nodev", "", 1), "requires ro,nodev,nosuid"},
		{"overmount", fdinfo, mounted + "32 31 8:2 / " + inputs + " ro - ext4 /dev/vdb1 ro\n", "descriptor differs"},
		{"archive overmount", "mnt_id:\t32\n", mounted + "32 31 8:2 / " + inputs +
			"/supplemental-etcd.tar ro - ext4 /dev/vdb1 ro\n", "descriptor differs"},
		{"nested mount", fdinfo, mounted + "32 31 8:2 / " + inputs + "/nested ro - ext4 /dev/vdb1 ro\n", "has a submount"},
		{"same device alias", fdinfo, mounted + "32 20 0:44 / /var/tmp/alias ro - 9p another ro\n", "has an alias"},
		{"same share alias", fdinfo, mounted + "32 20 0:45 / /var/tmp/alias rw - 9p brinputs rw\n", "has an alias"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if err := checkArchiveMount(inputs, fs, tt.fdinfo, root+tt.mountinfo); err == nil ||
				!strings.Contains(err.Error(), tt.expectError) {
				t.Fatalf("expected %q, got %v", tt.expectError, err)
			}
		})
	}
	fs.Flags = 0
	if err := checkArchiveMount(inputs, fs, fdinfo, root+mounted); err == nil {
		t.Fatal("accepted a writable FD despite the read-only mountinfo record")
	}
}
