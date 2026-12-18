package host

import (
	"context"
	"fmt"
	"strconv"
	"strings"
)

// WipeDisk removes every trace of an old OSD from a disk, so that a new
// cluster takes it: the partition table and the signatures (sgdisk,
// wipefs), the blocks where the device can discard them, and the first MiB
// at each offset where BlueStore keeps a copy of its label (0, 1, 10, 100
// and 1000 GiB). wipefs and sgdisk leave those copies, and Rook then takes
// the disk for an OSD of another cluster or the new OSD fails to start. It
// refuses a disk that has a mounted file system or partition.
func WipeDisk(ctx context.Context, e Exec, path string) ([]string, error) {
	if err := CheckWipeable(ctx, e, path); err != nil {
		return nil, err
	}
	out, err := e.Run(ctx, "blockdev", "--getsize64", path)
	if err != nil {
		return nil, fmt.Errorf("size of %s: %w", path, err)
	}
	size, err := strconv.ParseInt(strings.TrimSpace(out), 10, 64)
	if err != nil {
		return nil, fmt.Errorf("size of %s: %w", path, err)
	}
	var done []string
	for _, command := range [][]string{{"wipefs", "-a", path}, {"sgdisk", "--zap-all", path}} {
		if _, err := e.Run(ctx, command[0], command[1:]...); err != nil {
			return done, fmt.Errorf("%s: %w", strings.Join(command, " "), err)
		}
		done = append(done, strings.Join(command, " "))
	}
	// Not every device can discard; the zeroing below is what counts.
	if _, err := e.Run(ctx, "blkdiscard", "-f", path); err == nil {
		done = append(done, "blkdiscard -f "+path)
	}
	for _, gib := range append([]int64{0}, blueStoreLabelCopies...) {
		offset := gib << 30
		if offset+1<<20 > size {
			break
		}
		if _, err := e.Run(ctx, "dd", "if=/dev/zero", "of="+path, "bs=1M", "count=1", "seek="+strconv.FormatInt(gib*1024, 10), "oflag=direct", "status=none"); err != nil {
			return done, fmt.Errorf("zero %s at %d GiB: %w", path, gib, err)
		}
		done = append(done, fmt.Sprintf("zeroed 1 MiB at %d GiB", gib))
	}
	return done, nil
}

// CheckWipeable refuses a disk that is not a block device or that has a
// mounted file system or partition, such as the root disk.
func CheckWipeable(ctx context.Context, e Exec, path string) error {
	mounts, err := e.Run(ctx, "lsblk", "-nro", "MOUNTPOINTS", path)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	if strings.TrimSpace(mounts) != "" {
		return fmt.Errorf("%s is mounted at %s: refusing to wipe it", path, strings.Join(strings.Fields(mounts), ", "))
	}
	return nil
}
