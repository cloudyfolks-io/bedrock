package host

import (
	"context"
	"errors"
	"io/fs"
	"strings"
	"testing"
	"time"
)

type fakeInfo struct{ mode fs.FileMode }

func (f fakeInfo) Name() string       { return "dev" }
func (f fakeInfo) Size() int64        { return 0 }
func (f fakeInfo) Mode() fs.FileMode  { return f.mode }
func (f fakeInfo) ModTime() time.Time { return time.Time{} }
func (f fakeInfo) IsDir() bool        { return false }
func (f fakeInfo) Sys() any           { return nil }

func TestProbeDeviceBlockWithoutSignature(t *testing.T) {
	e := &FakeExec{
		Errors:           map[string]error{"blkid -p -o value -s TYPE /dev/sdb": &ExitError{Code: 2}},
		Responses:        map[string]string{"blockdev --getsize64 /dev/sdb": "161061273600\n"},
		ResponsePrefixes: map[string]string{"dd if=/dev/sdb ": ""},
	}
	dev, err := ProbeDevice(context.Background(), e, func(string) (fs.FileInfo, error) { return fakeInfo{fs.ModeDevice}, nil }, "/dev/sdb")
	if err != nil {
		t.Fatal(err)
	}
	if !dev.Block || dev.Signature != "" {
		t.Fatalf("device %+v", dev)
	}
}

func TestProbeDeviceMissingBlkidFails(t *testing.T) {
	e := &FakeExec{Errors: map[string]error{"blkid -p -o value -s TYPE /dev/sdb": errors.New("executable file not found in $PATH")}}
	_, err := ProbeDevice(context.Background(), e, func(string) (fs.FileInfo, error) { return fakeInfo{fs.ModeDevice}, nil }, "/dev/sdb")
	if err == nil {
		t.Fatal("missing blkid binary must be an error")
	}
}

func TestProbeDeviceWithFilesystem(t *testing.T) {
	e := &FakeExec{Responses: map[string]string{"blkid -p -o value -s TYPE /dev/sdb": "ext4\n"}}
	dev, err := ProbeDevice(context.Background(), e, func(string) (fs.FileInfo, error) { return fakeInfo{fs.ModeDevice}, nil }, "/dev/sdb")
	if err != nil {
		t.Fatal(err)
	}
	if dev.Signature != "ext4" {
		t.Fatalf("device %+v", dev)
	}
}

func TestProbeDeviceNotBlock(t *testing.T) {
	e := &FakeExec{}
	dev, err := ProbeDevice(context.Background(), e, func(string) (fs.FileInfo, error) { return fakeInfo{fs.ModeDevice | fs.ModeCharDevice}, nil }, "/dev/null")
	if err != nil {
		t.Fatal(err)
	}
	if dev.Block {
		t.Fatal("char device must not be block")
	}
}

// A disk that was a Ceph Tentacle OSD and was wiped with wipefs -a keeps
// the copies of its BlueStore label (seen on the 3-node lab at 1, 10 and
// 100 GiB of a 150 GiB disk); Rook then skipped it as an OSD of another
// Ceph cluster and StorageReady stayed OSDsNotUp.
func TestProbeDeviceFindsACopyOfABlueStoreLabel(t *testing.T) {
	e := &FakeExec{
		Errors:    map[string]error{"blkid -p -o value -s TYPE /dev/sdb": &ExitError{Code: 2}},
		Responses: map[string]string{"blockdev --getsize64 /dev/sdb": "161061273600\n"},
		ResponsePrefixes: map[string]string{
			"dd if=/dev/sdb bs=4096 skip=262144 ":  "\x00\x00",
			"dd if=/dev/sdb bs=4096 skip=2621440 ": "bluestore block device\nf7ff89d6-6850-4424-88b5-b5cfa0834509\n",
		},
	}
	dev, err := ProbeDevice(context.Background(), e, func(string) (fs.FileInfo, error) { return fakeInfo{fs.ModeDevice}, nil }, "/dev/sdb")
	if err != nil {
		t.Fatal(err)
	}
	if dev.Signature != "" || dev.BlueStoreCopyAt != "10 GiB" {
		t.Fatalf("device %+v", dev)
	}
	for _, call := range e.Calls {
		if strings.Contains(call, "skip=26214400 ") {
			t.Fatalf("read past the 10 GiB copy that was found: %v", e.Calls)
		}
	}
}

func TestProbeDeviceReadsNoCopyPastTheEndOfTheDisk(t *testing.T) {
	e := &FakeExec{
		Errors:           map[string]error{"blkid -p -o value -s TYPE /dev/sdb": &ExitError{Code: 2}},
		Responses:        map[string]string{"blockdev --getsize64 /dev/sdb": "5368709120\n"},
		ResponsePrefixes: map[string]string{"dd if=/dev/sdb bs=4096 skip=262144 ": ""},
	}
	dev, err := ProbeDevice(context.Background(), e, func(string) (fs.FileInfo, error) { return fakeInfo{fs.ModeDevice}, nil }, "/dev/sdb")
	if err != nil {
		t.Fatal(err)
	}
	if dev.BlueStoreCopyAt != "" {
		t.Fatalf("device %+v", dev)
	}
	if len(e.Calls) != 3 {
		t.Fatalf("a 5 GiB disk has one copy offset: %v", e.Calls)
	}
}
