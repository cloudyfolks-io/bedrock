package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/cloudyfolks-io/bedrock/internal/host"
	"github.com/cloudyfolks-io/bedrock/internal/hostpaths"
	"github.com/cloudyfolks-io/bedrock/internal/k0s"
)

// clusterIdentity is the record of host.ClusterIdentityFile. K0sCA is the
// k0s.CAIdentity of the cluster that the Bedrock PKI of the host belongs to.
// It is empty while the bedrock init that made the PKI has not started k0s.
type clusterIdentity struct {
	K0sCA string `json:"k0sCA,omitempty"`
}

// stalePKIPaths are the paths of host.BedrockPKIPaths that a new cluster
// must not inherit. The audit policy is the same for every cluster.
func stalePKIPaths() []string {
	return slices.DeleteFunc(slices.Clone(host.BedrockPKIPaths), func(rel string) bool {
		return rel == host.ClusterIdentityFile || rel == hostpaths.Rel(hostpaths.AuditDir)
	})
}

func readClusterIdentity(root string) (*clusterIdentity, error) {
	raw, err := os.ReadFile(filepath.Join(root, host.ClusterIdentityFile))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var record clusterIdentity
	if err := json.Unmarshal(raw, &record); err != nil {
		return nil, fmt.Errorf("%s: %w", filepath.Join("/", host.ClusterIdentityFile), err)
	}
	return &record, nil
}

func writeClusterIdentity(root string, record clusterIdentity) error {
	raw, err := json.Marshal(record)
	if err != nil {
		return err
	}
	path := filepath.Join(root, host.ClusterIdentityFile)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, append(raw, '\n'), 0o600)
}

// encryptionPKI is the Secrets key. bedrock init keeps a key that is on the
// host before the first start (docs/secrets-at-rest.md), so without a record
// of its cluster init warns and keeps it.
var encryptionPKI = hostpaths.Rel(hostpaths.EncryptionDir)

// checkHostPKI refuses Bedrock PKI on a host without k0s state that belongs
// to another cluster than the one being created (want empty, bedrock init) or
// joined (want the identity of the CA of the join token). A host keeps such
// PKI after k0s reset or a bedrock reset of an older release; bedrock init
// would start the new cluster with the old authn CA and Secrets key, and the
// agent would seal backups with the old host key. The PKI of an unfinished
// init on this host (a record without k0sCA) passes for init, and the PKI of
// the cluster being joined passes for join. The paths of adoptable pass
// without a record, with a warning on warn.
func checkHostPKI(root, want string, adoptable []string, warn io.Writer) error {
	present, err := host.PresentPaths(root, stalePKIPaths())
	if err != nil || len(present) == 0 {
		return err
	}
	record, err := readClusterIdentity(root)
	if err != nil {
		return err
	}
	var owner string
	switch {
	case record == nil:
		owner = "no record names the cluster it belongs to (" + filepath.Join("/", host.ClusterIdentityFile) + " is missing)"
		kept := slices.DeleteFunc(slices.Clone(present), func(rel string) bool { return !slices.Contains(adoptable, rel) })
		if len(kept) == len(present) {
			fmt.Fprintf(warn, "WARNING: %s is on this host and %s. This command keeps it for the new cluster. If it is left from another cluster, stop now and run `sudo bedrock reset --yes`, which copies it to %s and removes it\n",
				joinRooted(kept), owner, filepath.Join("/", host.ResetBackupDir))
			return nil
		}
	case record.K0sCA == want:
		return nil
	case record.K0sCA == "":
		owner = "it belongs to a bedrock init on this host that did not finish"
	default:
		owner = "it belongs to the cluster with the k0s CA " + record.K0sCA
	}
	return fmt.Errorf("this host holds the Bedrock PKI of another cluster: %s, and %s. A new cluster must not take over its authn CA, Secrets key or backup key: run `sudo bedrock reset --yes`, which copies them to %s and removes them, or move them off the host, then run this command again",
		joinRooted(present), owner, filepath.Join("/", host.ResetBackupDir))
}

func joinRooted(rels []string) string {
	paths := make([]string, len(rels))
	for i, rel := range rels {
		paths[i] = filepath.Join("/", rel)
	}
	return strings.Join(paths, ", ")
}

// recordInitIdentity records the cluster of the k0s CA of an init that got
// its API server. Without the record, a later init or join on this host
// refuses the PKI that this init made.
func recordInitIdentity(root, dataDir string, stderr io.Writer) {
	ca, err := os.ReadFile(hostpaths.CACertFile(dataDir))
	if err == nil {
		var identity string
		if identity, err = k0s.CAIdentity(ca); err == nil {
			err = writeClusterIdentity(root, clusterIdentity{K0sCA: identity})
		}
	}
	if err != nil {
		fmt.Fprintf(stderr, "WARNING: cannot record the cluster of the Bedrock PKI in %s: %v\n", filepath.Join("/", host.ClusterIdentityFile), err)
	}
}

// guardInitPKI runs checkHostPKI for an init on a host without k0s state and
// marks the PKI that the init makes as its own.
func guardInitPKI(root, dataDir string, running bool, warn io.Writer) error {
	installed, err := dirExists(hostpaths.EtcdDataDir(dataDir))
	if err != nil || running || installed {
		return err
	}
	if err := checkHostPKI(root, "", []string{encryptionPKI}, warn); err != nil {
		return err
	}
	present, err := host.PresentPaths(root, stalePKIPaths())
	if err != nil || len(present) > 0 {
		return err
	}
	return writeClusterIdentity(root, clusterIdentity{})
}

// guardJoinPKI runs checkHostPKI for a join on a host where k0s does not run
// and records the cluster of the join token as the owner of the PKI that the
// join gets.
func guardJoinPKI(root string, running func() bool, k0sToken string) error {
	identity, idErr := tokenIdentity(k0sToken)
	present, err := host.PresentPaths(root, stalePKIPaths())
	if err != nil {
		return err
	}
	if len(present) > 0 && !running() {
		want := identity
		if idErr != nil {
			// No record matches a cluster that the token does not name.
			want = "unknown"
		}
		if err := checkHostPKI(root, want, nil, io.Discard); err != nil {
			return err
		}
	}
	if idErr != nil {
		return nil
	}
	return writeClusterIdentity(root, clusterIdentity{K0sCA: identity})
}

func tokenIdentity(k0sToken string) (string, error) {
	ca, err := k0s.TokenCA(k0sToken)
	if err != nil {
		return "", err
	}
	return k0s.CAIdentity(ca)
}
