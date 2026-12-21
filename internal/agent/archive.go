package agent

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"

	"github.com/cloudyfolks-io/bedrock/internal/release"
)

var versionedAirgapName = regexp.MustCompile(`^k0s-airgap-(.+)\.tar$`)

func archiveVersionDir(root, version string) string {
	return filepath.Join(root, archiveDir, version, runtime.GOARCH)
}

func releaseLists(root string) map[string][]string {
	lists := map[string][]string{}
	versions, _ := os.ReadDir(filepath.Join(root, archiveDir))
	for _, version := range versions {
		spec, err := readBundleSpec(filepath.Join(archiveVersionDir(root, version.Name()), release.BundleFileName))
		if err != nil {
			continue
		}
		for _, image := range spec.Images {
			lists[version.Name()] = appendMissing(lists[version.Name()], image.File)
		}
	}
	return lists
}

func appendMissing(list []string, item string) []string {
	if slices.Contains(list, item) {
		return list
	}
	return append(list, item)
}

func adoptK0sImages(root string, lists map[string][]string) error {
	entries, err := os.ReadDir(filepath.Join(root, k0sImagesDir))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	recorded := readLinkRecord(root)
	archived := archivedFileInfos(root)
	for _, entry := range entries {
		if !entry.Type().IsRegular() || slices.Contains(recorded, entry.Name()) {
			continue
		}
		source := filepath.Join(root, k0sImagesDir, entry.Name())
		if isArchivedFile(source, archived) {
			continue
		}
		if entry.Name() == airgapFile && archivedAirgapEqual(root, source) {
			if err := os.Remove(source); err != nil {
				return err
			}
			continue
		}
		targets := filingTargets(entry.Name(), lists)
		if len(targets) == 0 {
			logLine(fmt.Sprintf("image tarball %s is not in any release image list, k0s keeps importing it", entry.Name()))
			continue
		}
		if err := fileInto(source, targets, root); err != nil {
			return err
		}
	}
	return nil
}

func archivedAirgapEqual(root, source string) bool {
	versions, _ := os.ReadDir(filepath.Join(root, archiveDir))
	return slices.ContainsFunc(versions, func(version os.DirEntry) bool {
		same, err := sameContent(source, filepath.Join(archiveVersionDir(root, version.Name()), airgapFile))
		return err == nil && same
	})
}

type filingTarget struct{ version, name string }

func filingTargets(file string, lists map[string][]string) []filingTarget {
	if match := versionedAirgapName.FindStringSubmatch(file); match != nil {
		return []filingTarget{{match[1], airgapFile}}
	}
	if file == airgapFile {
		return nil
	}
	var targets []filingTarget
	for version, files := range lists {
		if slices.Contains(files, file) {
			targets = append(targets, filingTarget{version, file})
		}
	}
	return targets
}

func fileInto(source string, targets []filingTarget, root string) error {
	complete := true
	for _, target := range targets {
		placed, err := placeCopy(source, filepath.Join(archiveVersionDir(root, target.version), target.name))
		if err != nil {
			return err
		}
		complete = complete && placed
	}
	if !complete {
		logLine(fmt.Sprintf("%s differs from an archived file of the same name, kept in the k0s directory", filepath.Base(source)))
		return nil
	}
	return os.Remove(source)
}

func placeCopy(source, dest string) (bool, error) {
	if _, err := os.Stat(dest); err == nil {
		return sameContent(source, dest)
	}
	if err := keepTarball(source, dest); err != nil {
		return false, err
	}
	return sameContent(source, dest)
}

func sameContent(a, b string) (bool, error) {
	infoA, err := os.Stat(a)
	if err != nil {
		return false, err
	}
	infoB, err := os.Stat(b)
	if err != nil {
		return false, err
	}
	if os.SameFile(infoA, infoB) {
		return true, nil
	}
	if infoA.Size() != infoB.Size() {
		return false, nil
	}
	sumA, err := fileDigest(a)
	if err != nil {
		return false, err
	}
	sumB, err := fileDigest(b)
	return err == nil && sumA == sumB, err
}

func fileDigest(path string) (string, error) {
	in, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer in.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, in); err != nil {
		return "", err
	}
	return string(hash.Sum(nil)), nil
}

func archivedFileInfos(root string) []os.FileInfo {
	var infos []os.FileInfo
	filepath.WalkDir(filepath.Join(root, archiveDir), func(_ string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.Type().IsRegular() {
			return nil
		}
		if info, err := entry.Info(); err == nil {
			infos = append(infos, info)
		}
		return nil
	})
	return infos
}

func isArchivedFile(path string, archived []os.FileInfo) bool {
	info, err := os.Stat(path)
	if err != nil {
		return false
	}
	return slices.ContainsFunc(archived, func(other os.FileInfo) bool { return os.SameFile(info, other) })
}
