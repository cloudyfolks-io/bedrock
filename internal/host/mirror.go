package host

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/cloudyfolks-io/bedrock/internal/hostpaths"
)

var containerdDropInDir = hostpaths.Rel(hostpaths.ContainerdDropInDir)

// RegistryMarker is the file Bedrock puts in every certs.d/<registry>
// directory it writes. Bedrock rewrites and removes only directories that
// hold it, so registry configuration written by an admin (an air-gap
// _default block, a private CA) is never touched. containerd reads only
// hosts.toml from such a directory (and, without hosts.toml, *.crt, *.cert
// and *.key files), so the dot file does not change what containerd does.
const RegistryMarker = ".bedrock-managed"

// HandWrittenRegistriesError tells that a configured mirror was not written
// because its certs.d directory exists without the Bedrock marker and differs
// from what Bedrock would write. Bedrock leaves such a directory alone.
type HandWrittenRegistriesError struct {
	Dir        string
	Registries []string
}

func (e *HandWrittenRegistriesError) Error() string {
	paths := make([]string, len(e.Registries))
	for i, registry := range e.Registries {
		paths[i] = filepath.Join(e.Dir, registry)
	}
	return fmt.Sprintf("registry mirror not applied: %s is hand-written (no %s file) and differs from the mirror config; Bedrock does not change registry config it did not write. Remove the directory to let Bedrock write the mirror, or unset spec.registry.mirror to keep it", strings.Join(paths, ", "), RegistryMarker)
}

// Mirror is a registry that containerd pulls from another endpoint.
type Mirror struct {
	Registry string
	Endpoint string
}

func MirrorFilesFor(mirrors []Mirror) map[string]string {
	if len(mirrors) == 0 {
		return map[string]string{}
	}
	files := map[string]string{"cri-registry.toml": "[plugins.\"io.containerd.cri.v1.images\".registry]\nconfig_path = \"" + hostpaths.ContainerdDropInDir + "/certs.d\"\n"}
	for _, mirror := range mirrors {
		files["certs.d/"+mirror.Registry+"/hosts.toml"] = hostsTOML(mirror.Endpoint)
	}
	return files
}

func MirrorFiles(mirror string) map[string]string {
	return MirrorFilesFor([]Mirror{{Registry: "_default", Endpoint: mirror}})
}

func hostsTOML(endpoint string) string {
	return fmt.Sprintf("[host.%q]\ncapabilities = [\"pull\", \"resolve\"]\n", endpoint)
}

func markerContent(registry string) string {
	return "# Written by Bedrock for the registry mirror of the Cluster (spec.registry.mirror).\n" +
		"# Bedrock rewrites hosts.toml in this directory and removes the directory when the mirror is unset.\n" +
		"# Directories under certs.d without this file are the admin's: Bedrock never changes or removes them.\n" +
		"registry = " + fmt.Sprintf("%q", registry) + "\n" +
		"files = [\"hosts.toml\"]\n"
}

// EnsureMirrors writes the certs.d directory of every mirror and removes the
// directories of mirrors no longer configured. It changes and removes only
// directories with the Bedrock marker. An unmarked directory that holds
// exactly what Bedrock would write is adopted (marked); any other unmarked
// directory of a configured mirror is left alone and reported in a
// *HandWrittenRegistriesError after the other mirrors are applied.
func EnsureMirrors(root string, mirrors []Mirror) error {
	dir := filepath.Join(root, containerdDropInDir)
	certsDir := filepath.Join(dir, "certs.d")
	if len(mirrors) > 0 {
		if _, err := ReplaceFile(filepath.Join(dir, "cri-registry.toml"), MirrorFilesFor(mirrors)["cri-registry.toml"], 0o644); err != nil {
			return err
		}
	}
	var handWritten []string
	for _, mirror := range mirrors {
		owned, err := claimRegistry(filepath.Join(certsDir, mirror.Registry), hostsTOML(mirror.Endpoint))
		if err != nil {
			return err
		}
		if !owned {
			handWritten = append(handWritten, mirror.Registry)
			continue
		}
		if err := writeRegistry(filepath.Join(certsDir, mirror.Registry), mirror); err != nil {
			return err
		}
	}
	if err := removeStaleRegistries(certsDir, registriesOf(mirrors)); err != nil {
		return err
	}
	if len(handWritten) > 0 {
		sort.Strings(handWritten)
		return &HandWrittenRegistriesError{Dir: certsDir, Registries: handWritten}
	}
	return nil
}

func EnsureMirror(root, mirror string) error {
	return EnsureMirrors(root, []Mirror{{Registry: "_default", Endpoint: mirror}})
}

// claimRegistry tells whether Bedrock may write the registry directory: it
// does not exist, carries the marker, or holds only the hosts.toml Bedrock
// would write (a directory written before the marker existed).
func claimRegistry(path, hosts string) (bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if !info.IsDir() {
		return false, nil
	}
	if marked, err := isMarked(path); err != nil || marked {
		return marked, err
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return false, err
	}
	if len(entries) != 1 || entries[0].Name() != "hosts.toml" || !entries[0].Type().IsRegular() {
		return false, nil
	}
	current, err := os.ReadFile(filepath.Join(path, "hosts.toml"))
	if err != nil {
		return false, err
	}
	return string(current) == hosts, nil
}

func writeRegistry(path string, mirror Mirror) error {
	if _, err := ReplaceFile(filepath.Join(path, "hosts.toml"), hostsTOML(mirror.Endpoint), 0o644); err != nil {
		return err
	}
	_, err := ReplaceFile(filepath.Join(path, RegistryMarker), markerContent(mirror.Registry), 0o644)
	return err
}

func isMarked(path string) (bool, error) {
	info, err := os.Lstat(filepath.Join(path, RegistryMarker))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return info.Mode().IsRegular(), nil
}

func registriesOf(mirrors []Mirror) map[string]struct{} {
	registries := make(map[string]struct{}, len(mirrors))
	for _, mirror := range mirrors {
		registries[mirror.Registry] = struct{}{}
	}
	return registries
}

func removeStaleRegistries(dir string, keep map[string]struct{}) error {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if _, wanted := keep[entry.Name()]; wanted || !entry.IsDir() {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		marked, err := isMarked(path)
		if err != nil {
			return err
		}
		if !marked {
			continue
		}
		if err := os.RemoveAll(path); err != nil {
			return err
		}
	}
	return nil
}
