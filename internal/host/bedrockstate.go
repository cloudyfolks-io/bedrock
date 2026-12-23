package host

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/cloudyfolks-io/bedrock/internal/hostpaths"
)

// ClusterIdentityFile records which cluster the Bedrock PKI of the host
// belongs to, relative to the root. bedrock init and bedrock join write it,
// bedrock reset removes it with the PKI.
var ClusterIdentityFile = hostpaths.Rel(hostpaths.ClusterIdentityFile)

// ResetBackupDir holds a copy of the PKI and configuration of each reset,
// in a directory named after the UTC time of the reset, relative to the root.
var ResetBackupDir = hostpaths.Rel(hostpaths.ResetBackupDir)

// BedrockPKIPaths are the keys, certificates, tokens and cluster
// configuration that Bedrock keeps for its cluster on a host, relative to the
// root. bedrock init reuses what it finds there (the authn CA, the Secrets
// key), the agent reuses the host backup key, so bedrock reset backs them up
// and removes them: a new cluster on the host starts with its own.
var BedrockPKIPaths = []string{
	ClusterIdentityFile,
	hostpaths.Rel(hostpaths.AuthnDir),
	hostpaths.Rel(hostpaths.EncryptionDir),
	hostpaths.Rel(hostpaths.BackupKeyDir),
	hostpaths.Rel(hostpaths.AuditDir),
	hostpaths.Rel(hostpaths.AuthnBootstrapDir),
	hostpaths.Rel(hostpaths.CABackupDir),
}

// BedrockClusterStatePaths are the records of the agent of the old cluster
// and the depot that older releases served, relative to the root. The records
// name objects, versions, times and configuration of that cluster only, so
// bedrock reset removes them without a copy, and the agent of the next one
// applies its configuration again.
var BedrockClusterStatePaths = []string{
	hostpaths.Rel(hostpaths.CertRenewMarker),
	hostpaths.Rel(hostpaths.EtcdShipState),
	hostpaths.Rel(hostpaths.EtcdDefragState),
	hostpaths.Rel(hostpaths.OVNBackupState),
	hostpaths.Rel(hostpaths.ImageSyncState),
	hostpaths.Rel(hostpaths.ImageUnnamedRecord),
	hostpaths.Rel(hostpaths.ImageLinksRecord),
	hostpaths.Rel(hostpaths.DepotDir),
	hostpaths.Rel(hostpaths.HostRuntimeRecord),
	hostpaths.Rel(hostpaths.AuditForwardDir),
}

// PresentPaths returns the paths of the list that exist under the root.
func PresentPaths(root string, rels []string) ([]string, error) {
	var present []string
	for _, rel := range rels {
		_, err := os.Lstat(filepath.Join(root, rel))
		switch {
		case err == nil:
			present = append(present, rel)
		case !errors.Is(err, fs.ErrNotExist):
			return nil, err
		}
	}
	return present, nil
}

// BackUpBedrockPKI copies the present BedrockPKIPaths into a new directory
// ResetBackupDir/<UTC time> with mode 0700 (the parent too), keeping the
// modes of the files, and then removes them. Nothing is removed when the copy
// fails. It returns the backup directory, empty when there was nothing to
// back up, and the relative paths that it moved.
func BackUpBedrockPKI(root string, now time.Time) (string, []string, error) {
	present, err := PresentPaths(root, BedrockPKIPaths)
	if err != nil || len(present) == 0 {
		return "", nil, err
	}
	parent := filepath.Join(root, ResetBackupDir)
	if err := mkdirPrivate(parent); err != nil {
		return "", nil, err
	}
	backup := filepath.Join(parent, now.UTC().Format("20060102T150405Z"))
	for i := 1; ; i++ {
		err := os.Mkdir(backup, 0o700)
		if err == nil {
			break
		}
		if !errors.Is(err, fs.ErrExist) {
			return "", nil, err
		}
		backup = filepath.Join(parent, fmt.Sprintf("%s-%d", now.UTC().Format("20060102T150405Z"), i))
	}
	if err := os.Chmod(backup, 0o700); err != nil {
		return "", nil, err
	}
	for _, rel := range present {
		if err := copyTree(filepath.Join(root, rel), filepath.Join(backup, rel)); err != nil {
			return backup, nil, fmt.Errorf("back up %s: %w", filepath.Join("/", rel), err)
		}
	}
	var errs []error
	var moved []string
	for _, rel := range present {
		if err := os.RemoveAll(filepath.Join(root, rel)); err != nil {
			errs = append(errs, err)
			continue
		}
		moved = append(moved, rel)
	}
	return backup, moved, errors.Join(errs...)
}

// RemoveBedrockClusterState removes the present BedrockClusterStatePaths.
func RemoveBedrockClusterState(root string) ([]string, error) {
	present, err := PresentPaths(root, BedrockClusterStatePaths)
	if err != nil {
		return nil, err
	}
	var removed []string
	var errs []error
	for _, rel := range present {
		if err := os.RemoveAll(filepath.Join(root, rel)); err != nil {
			errs = append(errs, err)
			continue
		}
		removed = append(removed, rel)
	}
	return removed, errors.Join(errs...)
}

func mkdirPrivate(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return os.Chmod(dir, 0o700)
}

// copyTree copies a file, a symbolic link or a directory tree. The parents
// that it creates in the backup have mode 0700.
func copyTree(src, dst string) error {
	if err := mkdirPrivate(filepath.Dir(dst)); err != nil {
		return err
	}
	dirModes := map[string]fs.FileMode{}
	err := filepath.WalkDir(src, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		info, err := entry.Info()
		if err != nil {
			return err
		}
		switch {
		case entry.IsDir():
			dirModes[target] = info.Mode().Perm()
			return os.Mkdir(target, 0o700)
		case info.Mode()&fs.ModeSymlink != 0:
			link, err := os.Readlink(path)
			if err != nil {
				return err
			}
			return os.Symlink(link, target)
		case info.Mode().IsRegular():
			return copyFile(path, target, info.Mode().Perm())
		}
		return nil
	})
	if err != nil {
		return err
	}
	for dir, mode := range dirModes {
		if err := os.Chmod(dir, mode); err != nil {
			return err
		}
	}
	return nil
}

func copyFile(src, dst string, mode fs.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return os.Chmod(dst, mode)
}
