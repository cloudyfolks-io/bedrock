package host

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"strconv"
	"strings"
)

const (
	SignatureBlueStore = "ceph_bluestore"
	SignatureLVM       = "LVM2_member"
)

type Device struct {
	Path      string
	Block     bool
	Signature string
	CephFSID  string
	// BlueStoreCopyAt is the offset of a copy of a BlueStore label, such as
	// "1 GiB", on a device without a signature at its start.
	BlueStoreCopyAt string
}

// blueStoreLabelCopies are the offsets where BlueStore (Ceph 19 and later)
// keeps copies of its label. wipefs -a and sgdisk --zap-all clear only the
// start of the disk; ceph-volume raw list still finds the OSD on a copy, and
// Rook skips the disk as an OSD of another Ceph cluster.
var blueStoreLabelCopies = []int64{1, 10, 100, 1000}

func ProbeDevice(ctx context.Context, e Exec, statFn func(string) (fs.FileInfo, error), path string) (Device, error) {
	info, err := statFn(path)
	if err != nil {
		return Device{}, err
	}
	mode := info.Mode()
	block := mode&fs.ModeDevice != 0 && mode&fs.ModeCharDevice == 0
	if !block {
		return Device{Path: path}, nil
	}
	out, err := e.Run(ctx, "blkid", "-p", "-o", "value", "-s", "TYPE", path)
	signature := strings.TrimSpace(out)
	var exit *ExitError
	if err != nil && (!errors.As(err, &exit) || signature != "") {
		return Device{}, err
	}
	device := Device{Path: path, Block: true, Signature: signature}
	if signature == "" {
		if device.BlueStoreCopyAt, err = blueStoreLabelCopy(ctx, e, path); err != nil {
			return Device{}, err
		}
	}
	return device, nil
}

// blueStoreLabelCopy returns the offset of the first copy of a BlueStore
// label on the device, or "" when it has none.
func blueStoreLabelCopy(ctx context.Context, e Exec, path string) (string, error) {
	out, err := e.Run(ctx, "blockdev", "--getsize64", path)
	if err != nil {
		return "", fmt.Errorf("size of %s: %w", path, err)
	}
	size, err := strconv.ParseInt(strings.TrimSpace(out), 10, 64)
	if err != nil {
		return "", fmt.Errorf("size of %s: %w", path, err)
	}
	for _, gib := range blueStoreLabelCopies {
		offset := gib << 30
		if offset+bluestoreLabelBytes > size {
			break
		}
		label, err := e.Run(ctx, "dd", "if="+path, "bs="+strconv.Itoa(bluestoreLabelBytes), "skip="+strconv.FormatInt(offset/bluestoreLabelBytes, 10), "count=1", "status=none")
		if err != nil {
			return "", fmt.Errorf("read %s at %d GiB: %w", path, gib, err)
		}
		if strings.HasPrefix(label, bluestoreMagic) {
			return fmt.Sprintf("%d GiB", gib), nil
		}
	}
	return "", nil
}

func ProbeCephLabel(ctx context.Context, e Exec, device Device) (Device, error) {
	fsid, err := cephFSID(ctx, e, device)
	if err != nil {
		return Device{}, fmt.Errorf("read Ceph label: %w", err)
	}
	device.CephFSID = fsid
	return device, nil
}

func cephFSID(ctx context.Context, e Exec, device Device) (string, error) {
	switch device.Signature {
	case SignatureBlueStore:
		return BlueStoreFSID(ctx, e, device.Path)
	case SignatureLVM:
		return LVMCephFSID(ctx, e, device.Path)
	default:
		return "", nil
	}
}
