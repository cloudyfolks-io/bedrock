package agent

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"

	sigyaml "sigs.k8s.io/yaml"

	"github.com/cloudyfolks-io/bedrock/internal/release"
)

func archiveFile(root, version, name string) string {
	return filepath.Join(root, archiveDir, version, runtime.GOARCH, name)
}

func k0sFile(root, name string) string {
	return filepath.Join(root, k0sImagesDir, name)
}

var twoVersionLists = map[string][]string{
	"v0.2.0": {"shared.tar", "old.tar"},
	"v0.3.0": {"shared.tar", "new.tar"},
}

func TestAdoptFilesATarballIntoEveryVersionThatNamesIt(t *testing.T) {
	root := t.TempDir()
	writeImageTarball(t, root, "shared.tar")
	writeImageTarball(t, root, "new.tar")
	if err := adoptK0sImages(root, twoVersionLists); err != nil {
		t.Fatal(err)
	}
	for _, kept := range []string{archiveFile(root, "v0.2.0", "shared.tar"), archiveFile(root, "v0.3.0", "shared.tar"), archiveFile(root, "v0.3.0", "new.tar")} {
		if readFixtureFile(t, kept) != "tar" {
			t.Fatalf("%s must hold the tarball", kept)
		}
	}
	if exists(archiveFile(root, "v0.2.0", "new.tar")) {
		t.Fatal("a version that does not name the tarball must not get it")
	}
	if len(k0sDirEntries(t, root)) != 0 {
		t.Fatalf("filed tarballs must leave the k0s directory, left %v", k0sDirEntries(t, root))
	}
}

func TestAdoptLeavesATarballThatNoVersionNamesUntouched(t *testing.T) {
	root := t.TempDir()
	writeImageTarball(t, root, "stranger.tar")
	if err := adoptK0sImages(root, twoVersionLists); err != nil {
		t.Fatal(err)
	}
	if readFixtureFile(t, k0sFile(root, "stranger.tar")) != "tar" {
		t.Fatal("an unnamed tarball must stay in the k0s directory")
	}
}

func TestAdoptFilesAirgapTarballsByVersion(t *testing.T) {
	root := t.TempDir()
	writeFixtureFile(t, k0sFile(root, "k0s-airgap-v0.2.0.tar"), "old airgap")
	writeFixtureFile(t, k0sFile(root, "k0s-airgap-v0.3.0.tar"), "new airgap")
	if err := adoptK0sImages(root, nil); err != nil {
		t.Fatal(err)
	}
	for version, want := range map[string]string{"v0.2.0": "old airgap", "v0.3.0": "new airgap"} {
		if readFixtureFile(t, archiveFile(root, version, "k0s-airgap.tar")) != want {
			t.Fatalf("%s must hold its airgap tarball", version)
		}
	}
	if len(k0sDirEntries(t, root)) != 0 {
		t.Fatalf("left %v", k0sDirEntries(t, root))
	}
}

func TestAdoptRemovesAnUnversionedAirgapThatIsAlreadyArchived(t *testing.T) {
	root := t.TempDir()
	writeFixtureFile(t, archiveFile(root, "v0.5.0", "k0s-airgap.tar"), "same")
	writeFixtureFile(t, k0sFile(root, "k0s-airgap.tar"), "same")
	if err := adoptK0sImages(root, nil); err != nil {
		t.Fatal(err)
	}
	if len(k0sDirEntries(t, root)) != 0 {
		t.Fatalf("left %v", k0sDirEntries(t, root))
	}
}

func TestAdoptNeverDeletesASourceThatDiffersFromTheArchivedFile(t *testing.T) {
	root := t.TempDir()
	writeFixtureFile(t, archiveFile(root, "v0.3.0", "k0s-airgap.tar"), "other content")
	writeImageTarball(t, root, "k0s-airgap.tar")
	if err := adoptK0sImages(root, nil); err != nil {
		t.Fatal(err)
	}
	if readFixtureFile(t, k0sFile(root, "k0s-airgap.tar")) != "tar" {
		t.Fatal("a source that differs from the archived file must stay")
	}
	if readFixtureFile(t, archiveFile(root, "v0.3.0", "k0s-airgap.tar")) != "other content" {
		t.Fatal("the archived file must stay")
	}
}

func TestAdoptRemovesASourceEqualToTheArchivedFile(t *testing.T) {
	root := t.TempDir()
	writeFixtureFile(t, archiveFile(root, "v0.3.0", "new.tar"), "tar")
	writeImageTarball(t, root, "new.tar")
	for range 2 {
		if err := adoptK0sImages(root, twoVersionLists); err != nil {
			t.Fatal(err)
		}
	}
	if len(k0sDirEntries(t, root)) != 0 {
		t.Fatal("a duplicate must go")
	}
}

func TestAdoptSkipsLinksTheAgentMade(t *testing.T) {
	root := t.TempDir()
	writeArchived(t, root, "v0.2.0", "old.tar")
	writeImageTarball(t, root, "v0.2.0-old.tar")
	if err := recordLinks(root, []string{"v0.2.0-old.tar"}); err != nil {
		t.Fatal(err)
	}
	if err := adoptK0sImages(root, twoVersionLists); err != nil {
		t.Fatal(err)
	}
	if !exists(k0sFile(root, "v0.2.0-old.tar")) || exists(archiveFile(root, "v0.3.0", "v0.2.0-old.tar")) {
		t.Fatal("a recorded link is not a legacy file")
	}
}

func TestAdoptSkipsAFileThatIsTheSameInodeAsAnArchivedFile(t *testing.T) {
	root := t.TempDir()
	writeArchived(t, root, "v0.2.0", "old.tar")
	if err := os.MkdirAll(filepath.Join(root, k0sImagesDir), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(archiveFile(root, "v0.2.0", "old.tar"), k0sFile(root, "restore-script-name.tar")); err != nil {
		t.Fatal(err)
	}
	if err := adoptK0sImages(root, twoVersionLists); err != nil {
		t.Fatal(err)
	}
	if !exists(k0sFile(root, "restore-script-name.tar")) {
		t.Fatal("a hard link of an archived file must not be filed again")
	}
}

func TestAdoptWithoutTheK0sDirectoryDoesNothing(t *testing.T) {
	if err := adoptK0sImages(t.TempDir(), twoVersionLists); err != nil {
		t.Fatal(err)
	}
}

func TestReleaseListsReadsTheBundleManifestsOfTheArchive(t *testing.T) {
	root := t.TempDir()
	spec, err := sigyaml.Marshal(release.BundleSpec{Version: "v0.3.0", Images: []release.BundleImage{{Ref: pinnedImage, File: release.ImageFileName(pinnedImage)}}})
	if err != nil {
		t.Fatal(err)
	}
	writeFixtureFile(t, archiveFile(root, "v0.3.0", release.BundleFileName), string(spec))
	got := releaseLists(root)
	if !slices.Equal(got["v0.3.0"], []string{release.ImageFileName(pinnedImage)}) {
		t.Fatalf("lists %v", got)
	}
}

func namesOf(t *testing.T, refs ...string) []string {
	t.Helper()
	var names []string
	for _, ref := range refs {
		refNames, err := release.ContainerdNames(ref)
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, refNames...)
	}
	return names
}

func writeImageTarball(t *testing.T, root, name string) {
	t.Helper()
	writeFixtureFile(t, filepath.Join(root, k0sImagesDir, name), "tar")
}

func writeArchived(t *testing.T, root, version string, names ...string) {
	t.Helper()
	for _, name := range names {
		writeFixtureFile(t, archiveFile(root, version, name), "tar")
	}
}
