package host

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/cloudyfolks-io/bedrock/internal/hostpaths"
)

// OVNDatabaseFiles are the clustered OVN databases that Fabric's ovn-central
// keeps on a master host.
var OVNDatabaseFiles = []string{"ovnnb_db.db", "ovnsb_db.db"}

// RemoveOVNDatabases removes the OVN Northbound and Southbound database files
// of a host that leaves its cluster. ovn-central trusts an existing clustered
// database: on a new cluster it would start as a member of the old raft
// cluster and wait for ever for the old peers. The raft headers (*.hdr) stay:
// with them Fabric joins the live cluster again under the old server ID when
// the host rejoins the same cluster, and bootstraps or joins a new cluster
// otherwise.
func RemoveOVNDatabases(root string) ([]string, error) {
	var removed []string
	var errs []error
	for _, name := range OVNDatabaseFiles {
		path := filepath.Join(root, hostpaths.OVNDir, name)
		err := os.Remove(path)
		switch {
		case err == nil:
			removed = append(removed, path)
		case !errors.Is(err, fs.ErrNotExist):
			errs = append(errs, err)
		}
	}
	return removed, errors.Join(errs...)
}

// OVSDatabaseFiles are the Open vSwitch configuration database of the ovs-ovn
// DaemonSet and its lock, relative to the root. The system id
// (system-id.conf) stays: it names the chassis, not a bridge.
var OVSDatabaseFiles = []string{hostpaths.Rel(hostpaths.OVSDir + "/conf.db"), hostpaths.Rel(hostpaths.OVSDir + "/.conf.db.~lock~")}

// RemoveOVSDatabase removes the Open vSwitch database of a host that leaves its
// cluster. ovs-ovn keeps it on the host and loads it again at the next start,
// so a new cluster on the host got the bridges and ports of the old one: the
// provider bridges of providers the new cluster does not have, with ports on
// interfaces that may now serve something else. ovs-ovn creates an empty
// database when there is none.
func RemoveOVSDatabase(root string) ([]string, error) {
	var removed []string
	var errs []error
	for _, rel := range OVSDatabaseFiles {
		path := filepath.Join(root, rel)
		err := os.Remove(path)
		switch {
		case err == nil:
			removed = append(removed, path)
		case !errors.Is(err, fs.ErrNotExist):
			errs = append(errs, err)
		}
	}
	return removed, errors.Join(errs...)
}

// CNIConfigPaths are the CNI configurations that the multus and Fabric
// DaemonSets write on every host, relative to the root.
var CNIConfigPaths = []string{
	hostpaths.Rel(hostpaths.CNINetworkDir + "/00-multus.conf"),
	hostpaths.Rel(hostpaths.CNINetworkDir + "/multus.d"),
	hostpaths.Rel(hostpaths.CNINetworkDir + "/01-fabric.conflist"),
	hostpaths.Rel(hostpaths.CNIConfigDir + "/multus"),
}

// RemoveCNIConfig removes the CNI configuration of multus and Fabric from a
// host that leaves its cluster. A new cluster installs Fabric before multus:
// with the old 00-multus.conf in place, kubelet hands every pod network to
// multus-shim, which waits for a multus daemon that does not run yet, and the
// install stops.
func RemoveCNIConfig(root string) ([]string, error) {
	var removed []string
	var errs []error
	for _, rel := range CNIConfigPaths {
		path := filepath.Join(root, rel)
		if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err := os.RemoveAll(path); err != nil {
			errs = append(errs, err)
			continue
		}
		removed = append(removed, path)
	}
	return removed, errors.Join(errs...)
}

// RookDataDir is dataDirHostPath of the CephCluster, relative to the root.
var RookDataDir = hostpaths.Rel(hostpaths.RookDataDir)

// RemoveRookState removes the Ceph monitor stores and the Rook files of a
// host that leaves its cluster. Rook names the monitors of a new cluster a,
// b, c again, and the mkfs of a monitor keeps a store that is already there:
// a new cluster on the host would start mon.a with the monitor map and keys
// of the old cluster, and wait for ever for the old peers. A host that joins
// the same cluster again gets a new store from the monitor quorum. The OSD
// data is on the OSD disks, not here.
func RemoveRookState(root string) (bool, error) {
	path := filepath.Join(root, RookDataDir)
	if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err := os.RemoveAll(path); err != nil {
		return false, err
	}
	return true, nil
}

// ImageArchiveDir is where the agent files the image tarballs of each
// release, relative to the root.
var ImageArchiveDir = hostpaths.Rel(hostpaths.ImageArchiveDir)

// RemoveImageArchive removes the image archive of the old cluster and the
// image list of an unfinished join. The agent moves a tarball that k0s
// imported into the archive only when the archive has no other file of that
// name: after a reinstall of the same release on a reset host every tarball
// of the bundle "differs from an archived file of the same name" and stays in
// the k0s images directory, and k0s imports all of them again at every start.
func RemoveImageArchive(root string) ([]string, error) {
	var removed []string
	var errs []error
	for _, rel := range []string{ImageArchiveDir, JoinImagesFile} {
		path := filepath.Join(root, rel)
		if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err := os.RemoveAll(path); err != nil {
			errs = append(errs, err)
			continue
		}
		removed = append(removed, path)
	}
	return removed, errors.Join(errs...)
}
