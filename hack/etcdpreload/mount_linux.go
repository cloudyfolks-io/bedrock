package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

func archiveMount(file *os.File) error {
	fd := int(file.Fd())
	var fs unix.Statfs_t
	if err := unix.Fstatfs(fd, &fs); err != nil {
		return err
	}
	fdinfo, err := os.ReadFile(fmt.Sprintf("/proc/self/fdinfo/%d", fd))
	if err != nil {
		return err
	}
	mountinfo, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return err
	}
	return checkArchiveMount(filepath.Dir(file.Name()), fs, string(fdinfo), string(mountinfo))
}

func checkArchiveMount(inputs string, fs unix.Statfs_t, fdinfo, mountinfo string) error {
	if inputs == "/" {
		return errors.New("supplemental archive requires a dedicated guest input mount")
	}
	// 9p2000.L may report the backing filesystem's type in statfs.
	// Only mountinfo identifies the mount that owns this descriptor.
	if fs.Flags&unix.ST_RDONLY == 0 {
		return errors.New("supplemental archive descriptor is not read-only")
	}
	var id string
	for _, line := range strings.Split(fdinfo, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 || fields[0] != "mnt_id:" {
			continue
		}
		if len(fields) != 2 || id != "" {
			return errors.New("invalid supplemental archive mount ID")
		}
		id = fields[1]
	}
	if number, err := strconv.ParseUint(id, 10, 64); err != nil || number == 0 {
		return errors.New("invalid supplemental archive mount ID")
	}

	var mount []string
	var rows [][]string
	for _, line := range strings.Split(strings.TrimSuffix(mountinfo, "\n"), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 10 || fields[len(fields)-4] != "-" {
			return errors.New("invalid supplemental archive mountinfo")
		}
		if strings.HasPrefix(fields[4], inputs+"/") {
			return errors.New("supplemental archive input mount has a submount")
		}
		if fields[0] == id || fields[4] == inputs {
			if mount != nil || fields[0] != id || fields[4] != inputs {
				return errors.New("supplemental archive descriptor differs from the checked input mount")
			}
			mount = fields
		}
		rows = append(rows, fields)
	}
	if mount == nil || mount[3] != "/" || !isBrinputs(mount) {
		return errors.New("supplemental archive is not on the brinputs 9p mount")
	}
	options := strings.Split(mount[5], ",")
	if !slices.Contains(options, "ro") || !slices.Contains(options, "nodev") || !slices.Contains(options, "nosuid") {
		return errors.New("supplemental archive input mount requires ro,nodev,nosuid")
	}
	for _, row := range rows {
		if row[0] != id && (row[2] == mount[2] || isBrinputs(row)) {
			return errors.New("supplemental archive input mount has an alias")
		}
	}
	return nil
}

func isBrinputs(row []string) bool {
	return row[len(row)-3] == "9p" && row[len(row)-2] == "brinputs"
}
