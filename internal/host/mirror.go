package host

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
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

// HandWrittenRegistriesError tells that a configured registry entry was not
// written because its certs.d directory exists without the Bedrock marker and differs
// from what Bedrock would write. Bedrock leaves such a directory alone.
type HandWrittenRegistriesError struct {
	Dir        string
	Registries []string
	// Unmirrored are the registries whose mirror was not written because
	// certs.d/_default is hand-written.
	Unmirrored []string
}

func (e *HandWrittenRegistriesError) Error() string {
	var parts []string
	if len(e.Unmirrored) > 0 {
		parts = append(parts, fmt.Sprintf("no registry mirror for %s: %s is hand-written and a mirror entry would take these registries away from it",
			strings.Join(e.Unmirrored, ", "), filepath.Join(e.Dir, defaultRegistry)))
	}
	if len(e.Registries) > 0 {
		parts = append(parts, e.handWritten())
	}
	return strings.Join(parts, "; ")
}

func (e *HandWrittenRegistriesError) handWritten() string {
	paths := make([]string, len(e.Registries))
	for i, registry := range e.Registries {
		paths[i] = filepath.Join(e.Dir, registry)
	}
	return fmt.Sprintf("registry config not applied: %s is hand-written (no %s file) and differs from what Bedrock would write; Bedrock does not change registry config it did not write. Remove the directory to let Bedrock write it, or keep it: for a mirror, unset spec.registry.mirror", strings.Join(paths, ", "), RegistryMarker)
}

// Mirror is how containerd reaches a registry: at another endpoint, or with
// the CA that signs the certificate of the registry itself.
type Mirror struct {
	Registry string
	Endpoint string
	CA       string
	// Authorization marks a RegistryMirror: its Endpoint holds the whole path
	// of the API, and this is the header that it wants.
	Authorization string `json:",omitempty"`
	// Fallback is the mirror of the Cluster, which containerd asks before the
	// registry itself when a RegistryMirror does not serve a pull.
	Fallback string `json:",omitempty"`
}

const registryCAFile = "ca.crt"

// defaultRegistry is the certs.d directory of the mirror of the Cluster.
const defaultRegistry = "_default"

// registryConfigPath is the drop-in that makes containerd read certs.d.
const registryConfigPath = "[plugins.\"io.containerd.cri.v1.images\".registry]\nconfig_path = \"" + hostpaths.ContainerdDropInDir + "/certs.d\"\n"

func MirrorFilesFor(mirrors []Mirror) map[string]string {
	if len(mirrors) == 0 {
		return map[string]string{}
	}
	files := map[string]string{"cri-registry.toml": registryConfigPath}
	for _, mirror := range mirrors {
		files["certs.d/"+mirror.Registry+"/hosts.toml"] = hostsTOML(mirror)
		if mirror.CA != "" {
			files["certs.d/"+mirror.Registry+"/"+registryCAFile] = mirror.CA
		}
	}
	return files
}

func MirrorFiles(mirror string) map[string]string {
	return MirrorFilesFor([]Mirror{{Registry: defaultRegistry, Endpoint: mirror}})
}

func hostsTOML(mirror Mirror) string {
	if mirror.Endpoint == "" {
		return fmt.Sprintf("server = %q\nca = %q\n", "https://"+mirror.Registry, registryCAFile)
	}
	entry := func(endpoint string) string {
		return fmt.Sprintf("[host.%q]\ncapabilities = [\"pull\", \"resolve\"]\n", endpoint)
	}
	if mirror.Authorization == "" {
		return entry(mirror.Endpoint)
	}
	content := entry(mirror.Endpoint) + "override_path = true\n"
	if mirror.CA != "" {
		content += fmt.Sprintf("ca = %q\n", registryCAFile)
	}
	// A mirror whose address drops packets must not cost each request the
	// default of 30s before containerd asks the next one.
	content += "dial_timeout = \"3s\"\n"
	content += fmt.Sprintf("[host.%q.header]\nAuthorization = %q\n", mirror.Endpoint, mirror.Authorization)
	if mirror.Fallback != "" {
		content += entry(mirror.Fallback)
	}
	return content
}

func markerContent(mirror Mirror) string {
	files := fmt.Sprintf("%q", "hosts.toml")
	if mirror.CA != "" {
		files += fmt.Sprintf(", %q", registryCAFile)
	}
	return "# Written by Bedrock for the registry mirror of the Cluster (spec.registry.mirror), for a RegistryMirror or for the hosted registry.\n" +
		"# Bedrock rewrites the files in this directory and removes the directory when the entry is no longer configured.\n" +
		"# Directories under certs.d without this file are the admin's: Bedrock never changes or removes them.\n" +
		"registry = " + fmt.Sprintf("%q", mirror.Registry) + "\n" +
		"files = [" + files + "]\n"
}

// EnsureRegistryConfig writes the containerd drop-in that names certs.d. init
// and join write it on every host: k0s restarts containerd when a drop-in
// changes, and reads certs.d at each pull without one.
func EnsureRegistryConfig(root string) error {
	_, err := ReplaceFile(filepath.Join(root, containerdDropInDir, "cri-registry.toml"), registryConfigPath, 0o644)
	return err
}

// EnsureMirrors writes the certs.d directory of every mirror and removes the
// directories of mirrors no longer configured. It changes and removes only
// directories with the Bedrock marker. An unmarked directory that holds
// exactly what Bedrock would write is adopted (marked); any other unmarked
// directory of a configured mirror is left alone and reported in a
// *HandWrittenRegistriesError after the other mirrors are applied.
func EnsureMirrors(root string, mirrors []Mirror) error {
	if err := EnsureRegistryConfig(root); err != nil {
		return err
	}
	certsDir := filepath.Join(root, containerdDropInDir, "certs.d")
	mirrors, unmirrored, err := besideDefault(certsDir, mirrors)
	if err != nil {
		return err
	}
	handWritten, err := writeRegistries(certsDir, mirrors)
	if err != nil {
		return err
	}
	if err := removeStaleRegistries(certsDir, registriesOf(mirrors)); err != nil {
		return err
	}
	return handWrittenError(certsDir, handWritten, unmirrored)
}

// besideDefault drops the RegistryMirrors on a host with a hand-written
// _default: containerd reads that one only for a registry without a directory
// of its own.
func besideDefault(certsDir string, mirrors []Mirror) (kept []Mirror, unmirrored []string, err error) {
	hosts := ""
	for _, mirror := range mirrors {
		if mirror.Registry == defaultRegistry {
			hosts = hostsTOML(mirror)
		}
	}
	owned, err := claimRegistry(filepath.Join(certsDir, defaultRegistry), hosts)
	if err != nil || owned {
		return mirrors, nil, err
	}
	for _, mirror := range mirrors {
		if mirror.Authorization != "" {
			unmirrored = append(unmirrored, mirror.Registry)
			continue
		}
		kept = append(kept, mirror)
	}
	return kept, unmirrored, nil
}

// EnsureMirror writes the mirror of the Cluster and leaves the other entries
// to the agent.
func EnsureMirror(root, mirror string) error {
	if err := EnsureRegistryConfig(root); err != nil {
		return err
	}
	certsDir := filepath.Join(root, containerdDropInDir, "certs.d")
	handWritten, err := writeRegistries(certsDir, []Mirror{{Registry: defaultRegistry, Endpoint: mirror}})
	if err != nil {
		return err
	}
	return handWrittenError(certsDir, handWritten, nil)
}

// EnsureTrustedRegistries writes the entries of the registries that hosts
// must trust, on a host whose other files Bedrock does not manage. _default
// is left to init and join.
func EnsureTrustedRegistries(root string, registries []Mirror) error {
	if len(registries) > 0 {
		if err := EnsureRegistryConfig(root); err != nil {
			return err
		}
	}
	certsDir := filepath.Join(root, containerdDropInDir, "certs.d")
	registries, unmirrored, err := besideDefault(certsDir, registries)
	if err != nil {
		return err
	}
	handWritten, err := writeRegistries(certsDir, registries)
	if err != nil {
		return err
	}
	keep := registriesOf(registries)
	keep[defaultRegistry] = struct{}{}
	if err := removeStaleRegistries(certsDir, keep); err != nil {
		return err
	}
	return handWrittenError(certsDir, handWritten, unmirrored)
}

func writeRegistries(certsDir string, mirrors []Mirror) (handWritten []string, err error) {
	for _, mirror := range mirrors {
		owned, err := claimRegistry(filepath.Join(certsDir, mirror.Registry), hostsTOML(mirror))
		if err != nil {
			return nil, err
		}
		if !owned {
			handWritten = append(handWritten, mirror.Registry)
			continue
		}
		if err := writeRegistry(filepath.Join(certsDir, mirror.Registry), mirror); err != nil {
			return nil, err
		}
	}
	return handWritten, nil
}

// Mirrors tells whether the entry of the mirror of the Cluster is one of the
// hand-written ones.
func (e *HandWrittenRegistriesError) Mirrors() bool {
	return slices.Contains(e.Registries, defaultRegistry)
}

func handWrittenError(certsDir string, handWritten, unmirrored []string) error {
	if len(handWritten) == 0 && len(unmirrored) == 0 {
		return nil
	}
	sort.Strings(handWritten)
	sort.Strings(unmirrored)
	return &HandWrittenRegistriesError{Dir: certsDir, Registries: handWritten, Unmirrored: unmirrored}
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

// writeRegistry marks the directory first, so a run that stops in between
// leaves a directory that the next run still owns.
func writeRegistry(path string, mirror Mirror) error {
	if _, err := ReplaceFile(filepath.Join(path, RegistryMarker), markerContent(mirror), 0o644); err != nil {
		return err
	}
	if mirror.CA != "" {
		if _, err := ReplaceFile(filepath.Join(path, registryCAFile), mirror.CA, 0o644); err != nil {
			return err
		}
	} else if err := os.Remove(filepath.Join(path, registryCAFile)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	hosts, mode := filepath.Join(path, "hosts.toml"), os.FileMode(0o644)
	if mirror.Authorization != "" {
		mode = 0o600
	}
	// ReplaceFile keeps the mode of a file that is there.
	if err := os.Chmod(hosts, mode); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	_, err := ReplaceFile(hosts, hostsTOML(mirror), mode)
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
