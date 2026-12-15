package agent

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	sigyaml "sigs.k8s.io/yaml"

	"github.com/cloudyfolks-io/bedrock/internal/depot"
	"github.com/cloudyfolks-io/bedrock/internal/release"
)

// The agent of this release runs Preload, Backup, the K0sUpdate of the
// ControlPlane phase, AgentUpdate and the Cleanup of an abort of the
// upgrade to the next release, and its code cannot change after the tag
// (docs/upgrade.md, "Upgrade to the next release"). The bundle format of
// the next release may only add fields. These tests give the agent a
// bundle.yaml with fields it does not know, a new image and a newer k0s.

const (
	futureK0s   = "v1.37.1+k0s.0"
	futureImage = "ghcr.io/cloudyfolks-io/future:v2@sha256:2222222222222222222222222222222222222222222222222222222222222222"
)

// writeFutureBundle adds futureImage to the depot bundle of the fixture
// and writes a bundle.yaml of the next release.
func writeFutureBundle(t *testing.T, fixture preloadFixture) {
	t.Helper()
	bundle := depot.BundleDir(fixture.depotRoot, "v0.3.0", runtime.GOARCH)
	names, err := release.ContainerdNames(futureImage)
	if err != nil {
		t.Fatal(err)
	}
	file := release.ImageFileName(futureImage)
	writeFixtureFile(t, filepath.Join(bundle, "images", file), imageLayout(t, names...))
	fixture.container.images[file] = names
	spec := map[string]any{
		"version":       "v0.3.0",
		"arch":          runtime.GOARCH,
		"k0sVersion":    futureK0s,
		"formatVersion": 2,
		"signatures":    map[string]any{"cosign": "bundle.sig", "keyless": true},
		"addons":        []any{map[string]any{"name": "future-product", "images": []any{futureImage}}},
		"images": []any{
			map[string]any{"ref": pinnedImage, "file": release.ImageFileName(pinnedImage), "digest": "sha256:" + strings.Repeat("1", 64), "platforms": []any{"linux/" + runtime.GOARCH}, "size": 1234},
			map[string]any{"ref": futureImage, "file": file, "digest": "sha256:" + strings.Repeat("2", 64), "platforms": []any{"linux/" + runtime.GOARCH}, "size": 5678, "optional": false},
		},
	}
	raw, err := sigyaml.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	writeFixtureFile(t, filepath.Join(bundle, release.BundleFileName), string(raw))
}

func TestPreloadAcceptsABundleOfTheNextRelease(t *testing.T) {
	fixture := newPreloadFixture(t)
	writeFixtureFile(t, filepath.Join(fixture.nodeRoot, "run/k0s/containerd.sock"), "")
	writeFutureBundle(t, fixture)
	fixture.env.Target.Spec.K0sVersion = futureK0s
	fixture.env.Target.Spec.Images = append(fixture.env.Target.Spec.Images, futureImage)

	outcome, err := preload(context.Background(), fixture.env)
	if err != nil {
		t.Fatal(err)
	}
	if outcome.Message != "k0s, bedrock and 2 images staged" {
		t.Fatalf("message %q", outcome.Message)
	}
	for _, file := range []string{release.ImageFileName(pinnedImage), release.ImageFileName(futureImage), "k0s-airgap.tar"} {
		if !slices.ContainsFunc(fixture.container.calls, func(call string) bool {
			return strings.Contains(call, " images import ") && strings.HasSuffix(call, "/"+file)
		}) {
			t.Fatalf("%s not imported: %v", file, fixture.container.calls)
		}
		if !exists(archiveFile(fixture.nodeRoot, "v0.3.0", file)) {
			t.Fatalf("%s not archived", file)
		}
	}
	archived := readFixtureFile(t, archiveFile(fixture.nodeRoot, "v0.3.0", release.BundleFileName))
	if !strings.Contains(archived, "formatVersion") {
		t.Fatalf("the archive must keep the bundle.yaml of the next release as it is: %s", archived)
	}
	if lists := releaseLists(context.Background(), nil, fixture.nodeRoot); !slices.Contains(lists["v0.3.0"], release.ImageFileName(futureImage)) {
		t.Fatalf("the image sync must read the archived bundle.yaml of the next release: %v", lists)
	}
}

func TestPreloadOfTheNextReleaseStillRefusesAnImageOutsideIt(t *testing.T) {
	fixture := newPreloadFixture(t)
	writeFixtureFile(t, filepath.Join(fixture.nodeRoot, "run/k0s/containerd.sock"), "")
	writeFutureBundle(t, fixture)
	fixture.env.Target.Spec.K0sVersion = futureK0s
	if _, err := preload(context.Background(), fixture.env); err == nil || !strings.Contains(err.Error(), "is not in release") {
		t.Fatalf("error %v must reject the image that Release/v0.3.0 does not name", err)
	}
}

func TestCleanupAfterTheNextReleaseKeepsTheRunningOne(t *testing.T) {
	env, container := finishEnv(t, namesOf(t, oldOnly, newOnly, shared, retagged, futureImage))
	env.Target.Spec.K0sVersion = futureK0s
	env.Target.Spec.Images = append(env.Target.Spec.Images, futureImage)
	root := env.Deps.Root
	writeArchived(t, root, "v0.2.0", release.ImageFileName(oldOnly), release.ImageFileName(shared), "k0s-airgap.tar")
	writeArchived(t, root, "v0.3.0", release.ImageFileName(newOnly), release.ImageFileName(futureImage), "k0s-airgap.tar")
	writeFixtureFile(t, archiveFile(root, "v0.3.0", release.BundleFileName), "version: v0.3.0\nformatVersion: 2\nk0sVersion: "+futureK0s+"\nimages:\n- ref: "+futureImage+"\n  file: "+release.ImageFileName(futureImage)+"\n  size: 5678\n")

	if _, err := cleanup(context.Background(), env); err != nil {
		t.Fatal(err)
	}
	want := namesOf(t, newOnly, futureImage)
	want = append(want, "quay.io/a/shared:1.0.1")
	slices.Sort(want)
	got := removed(container)
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Fatalf("removed %v, want %v", got, want)
	}
	if exists(filepath.Join(root, archiveDir, "v0.3.0")) {
		t.Fatal("the archive of the next release must go")
	}
	for _, kept := range []string{release.ImageFileName(oldOnly), release.ImageFileName(shared), "k0s-airgap.tar"} {
		if !exists(archiveFile(root, "v0.2.0", kept)) {
			t.Fatalf("%s of the running release must stay", kept)
		}
	}
	if _, err := os.Stat(filepath.Join(root, "var/lib/bedrock/staged/v0.3.0")); !os.IsNotExist(err) {
		t.Fatal("the staged files of the next release must go")
	}
}
