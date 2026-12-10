package host

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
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
		path := filepath.Join(root, "etc", "origin", "ovn", name)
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
