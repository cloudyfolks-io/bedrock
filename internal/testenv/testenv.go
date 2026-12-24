package testenv

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"

	"k8s.io/apimachinery/pkg/util/version"
)

func CRDPaths() []string {
	root, err := moduleRoot()
	if err != nil {
		panic(err)
	}
	paths, err := crdPathsIn(root)
	if err != nil {
		panic(err)
	}
	return paths
}

func crdPathsIn(root string) ([]string, error) {
	vendors, err := os.ReadDir(filepath.Join(root, "test", "crds"))
	if err != nil {
		return nil, fmt.Errorf("read vendored CRDs: %w", err)
	}
	paths := []string{filepath.Join(root, "manifests", "00-crds")}
	for _, vendor := range vendors {
		if !vendor.IsDir() {
			continue
		}
		path, err := newestCRDs(filepath.Join(root, "test", "crds", vendor.Name()))
		if err != nil {
			return nil, err
		}
		paths = append(paths, path)
	}
	return paths, nil
}

// newestCRDs is the directory of the newest version below a vendor that keeps
// its CRDs by version, else the vendor directory itself.
func newestCRDs(vendor string) (string, error) {
	entries, err := os.ReadDir(vendor)
	if err != nil {
		return "", fmt.Errorf("read vendored CRDs: %w", err)
	}
	path, newest := vendor, version.MajorMinor(0, 0)
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		parsed, err := version.ParseGeneric(entry.Name())
		if err != nil {
			return "", fmt.Errorf("vendored CRDs in %s: %w", vendor, err)
		}
		if newest.LessThan(parsed) {
			path, newest = filepath.Join(vendor, entry.Name()), parsed
		}
	}
	return path, nil
}

func moduleRoot() (string, error) {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		return "", errors.New("locate the testenv source file")
	}
	return findModuleRoot(filepath.Dir(file))
}

func findModuleRoot(dir string) (string, error) {
	if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
		return dir, nil
	}
	parent := filepath.Dir(dir)
	if parent == dir {
		return "", errors.New("go.mod not found in any parent directory")
	}
	return findModuleRoot(parent)
}
