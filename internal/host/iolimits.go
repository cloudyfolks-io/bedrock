package host

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// IOMax is the io.max of one device. Zero is no limit.
type IOMax struct {
	ReadBPS, WriteBPS, ReadIOPS, WriteIOPS uint64
}

// Line is what io.max takes for the device.
func (l IOMax) Line(device string) string {
	value := func(limit uint64) string {
		if limit == 0 {
			return "max"
		}
		return strconv.FormatUint(limit, 10)
	}
	return fmt.Sprintf("%s rbps=%s wbps=%s riops=%s wiops=%s", device, value(l.ReadBPS), value(l.WriteBPS), value(l.ReadIOPS), value(l.WriteIOPS))
}

// ParseIOMax maps each device of an io.max file to its limits.
func ParseIOMax(text string) map[string]IOMax {
	devices := map[string]IOMax{}
	for line := range strings.Lines(text) {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		var limits IOMax
		for _, field := range fields[1:] {
			key, value, _ := strings.Cut(field, "=")
			// "max" does not parse and stays zero.
			number, _ := strconv.ParseUint(value, 10, 64)
			switch key {
			case "rbps":
				limits.ReadBPS = number
			case "wbps":
				limits.WriteBPS = number
			case "riops":
				limits.ReadIOPS = number
			case "wiops":
				limits.WriteIOPS = number
			}
		}
		devices[fields[0]] = limits
	}
	return devices
}

// RBDImage is a mapped RBD image and the device that the I/O of its users
// goes to, as major:minor.
type RBDImage struct {
	Pool, Image string
	Device      string
	// Encrypted: the device is the LUKS mapping over the RBD device.
	Encrypted bool
}

// MappedRBDImages lists the images that the kernel of the host has mapped.
// A device that goes away while it is read is left out.
func MappedRBDImages(root string) ([]RBDImage, error) {
	ids, err := VolumeRelease{Root: root}.RBDDevices()
	if err != nil {
		return nil, err
	}
	read := func(path ...string) string {
		text, err := os.ReadFile(filepath.Join(append([]string{root, "sys"}, path...)...))
		if err != nil {
			return ""
		}
		return strings.TrimSpace(string(text))
	}
	var images []RBDImage
	for _, id := range ids {
		block := "rbd" + id
		image := RBDImage{
			Pool:   read("bus", "rbd", "devices", id, "pool"),
			Image:  read("bus", "rbd", "devices", id, "name"),
			Device: read("block", block, "dev"),
		}
		holders, err := os.ReadDir(filepath.Join(root, "sys", "block", block, "holders"))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		for _, holder := range holders {
			if strings.HasPrefix(read("block", holder.Name(), "dm", "name"), luksMapping) {
				image.Device, image.Encrypted = read("block", holder.Name(), "dev"), true
			}
		}
		if image.Image != "" && image.Device != "" {
			images = append(images, image)
		}
	}
	return images, nil
}

func cgroupRoot(root string) string {
	return filepath.Join(root, "sys", "fs", "cgroup")
}

// IOControllerAvailable says whether the host has the io controller of
// cgroup v2.
func IOControllerAvailable(root string) bool {
	controllers, err := os.ReadFile(filepath.Join(cgroupRoot(root), "cgroup.controllers"))
	return err == nil && slices.Contains(strings.Fields(string(controllers)), "io")
}

// PodCgroup is the cgroup of a pod, below /sys/fs/cgroup.
type PodCgroup struct {
	Dir string
	// Unit is the slice of the pod when kubelet uses the systemd driver.
	Unit string
}

// FindPodCgroup looks for the cgroup of a pod in every QoS class, as the
// systemd and the cgroupfs driver of kubelet name it.
func FindPodCgroup(root, uid string) (PodCgroup, bool) {
	slice := "pod" + strings.ReplaceAll(uid, "-", "_") + ".slice"
	candidates := []PodCgroup{
		{Dir: "kubepods.slice/kubepods-" + slice, Unit: "kubepods-" + slice},
		{Dir: "kubepods/pod" + uid},
	}
	for _, class := range []string{"burstable", "besteffort"} {
		unit := "kubepods-" + class + "-" + slice
		candidates = append(candidates,
			PodCgroup{Dir: "kubepods.slice/kubepods-" + class + ".slice/" + unit, Unit: unit},
			PodCgroup{Dir: "kubepods/" + class + "/pod" + uid})
	}
	for _, candidate := range candidates {
		if info, err := os.Stat(filepath.Join(cgroupRoot(root), candidate.Dir)); err == nil && info.IsDir() {
			return candidate, true
		}
	}
	return PodCgroup{}, false
}

// EnableIO gives the pod cgroup an io.max. With the systemd driver systemd
// must know that the slice uses the io controller, or a daemon-reload turns
// the controller off and drops the limits. The limits themselves are not
// given to systemd: it moves a limit of a dm-crypt device to the RBD device
// below it, where the writes are no longer those of the pod.
func EnableIO(ctx context.Context, e Exec, root string, pod PodCgroup) error {
	if pod.Unit != "" {
		_, err := e.Run(ctx, "systemctl", "set-property", "--runtime", pod.Unit, "IOAccounting=yes")
		return err
	}
	parts := strings.Split(pod.Dir, "/")
	for depth := range parts {
		control := filepath.Join(cgroupRoot(root), filepath.Join(parts[:depth]...), "cgroup.subtree_control")
		enabled, err := os.ReadFile(control)
		if err != nil {
			return err
		}
		if slices.ContainsFunc(strings.Fields(string(enabled)), func(c string) bool { return c == "io" || c == "+io" }) {
			continue
		}
		if err := writeCgroupFile(control, "+io"); err != nil {
			return err
		}
	}
	return nil
}

// ReadIOMax returns the limits of a pod. The error is fs.ErrNotExist when
// the cgroup has no io controller.
func ReadIOMax(root string, pod PodCgroup) (map[string]IOMax, error) {
	text, err := os.ReadFile(filepath.Join(cgroupRoot(root), pod.Dir, "io.max"))
	if err != nil {
		return nil, err
	}
	return ParseIOMax(string(text)), nil
}

// WriteIOMax sets the limits of one device for a pod.
func WriteIOMax(root string, pod PodCgroup, device string, limits IOMax) error {
	return writeCgroupFile(filepath.Join(cgroupRoot(root), pod.Dir, "io.max"), limits.Line(device))
}

// writeCgroupFile writes without creating: the kernel makes the files of a
// cgroup.
func writeCgroupFile(path, value string) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0)
	if err != nil {
		return err
	}
	_, err = file.WriteString(value)
	return errors.Join(err, file.Close())
}
