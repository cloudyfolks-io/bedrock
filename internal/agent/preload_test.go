package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cloudyfolks-io/bedrock/internal/release"
)

func imageListing(names []string, targets map[string]string) string {
	lines := []string{"REF TYPE DIGEST SIZE PLATFORMS LABELS"}
	for _, name := range names {
		target, overridden := targets[name]
		if !overridden {
			target = pinnedDigest(name, names)
		}
		if target == "" {
			target = "sha256:" + strings.Repeat("0", 64)
		}
		lines = append(lines, name+" application/vnd.oci.image.index.v1+json "+target+" 1.2 MiB linux/amd64 -")
	}
	return strings.Join(lines, "\n") + "\n"
}

// pinnedDigest returns the digest a name resolves to when imported from its pinned ref: its own, or its repository's digest name's.
func pinnedDigest(name string, names []string) string {
	if _, digest, pinned := strings.Cut(name, "@"); pinned {
		return digest
	}
	repository := name[:strings.LastIndex(name, ":")]
	for _, other := range names {
		if digestName, digest, pinned := strings.Cut(other, "@"); pinned && digestName == repository {
			return digest
		}
	}
	return ""
}

const pinnedImage = "quay.io/a/b:1@sha256:1111111111111111111111111111111111111111111111111111111111111111"

func writeFixtureFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
}

func readFixtureFile(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

type imageListingExec func(context.Context, string, ...string) (string, error)

func (execute imageListingExec) Run(ctx context.Context, name string, args ...string) (string, error) {
	return execute(ctx, name, args...)
}

func TestWaitForImagesRequiresImportedDigests(t *testing.T) {
	names, err := release.ContainerdNames(pinnedImage)
	if err != nil {
		t.Fatal(err)
	}
	replies := []string{
		imageListing(names[:1], nil),
		imageListing(names, map[string]string{names[1]: "sha256:" + strings.Repeat("2", 64)}),
		imageListing(names, nil),
	}
	calls := 0
	execute := imageListingExec(func(_ context.Context, binary string, args ...string) (string, error) {
		if binary != "/custom/k0s" || !slices.Equal(args, []string{"ctr", "--namespace", "k8s.io", "images", "ls"}) {
			t.Fatalf("unexpected command %s %v", binary, args)
		}
		if calls >= len(replies) {
			t.Fatal("the wait continued after the expected image was present")
		}
		reply := replies[calls]
		calls++
		return reply, nil
	})
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := WaitForImages(ctx, execute, "/custom/k0s", []string{pinnedImage}, time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if calls != len(replies) {
		t.Fatalf("image listing checks %d, want %d", calls, len(replies))
	}
}

func TestRequireImagesRejectsATagPointingAtOtherContent(t *testing.T) {
	names, err := release.ContainerdNames(pinnedImage)
	if err != nil {
		t.Fatal(err)
	}
	listing := imageListing(names, map[string]string{names[0]: "sha256:" + strings.Repeat("2", 64)})
	execute := imageListingExec(func(context.Context, string, ...string) (string, error) { return listing, nil })
	err = requireImages(context.Background(), execute, "/custom/k0s", []string{pinnedImage})
	if err == nil || !strings.Contains(err.Error(), names[0]+" points to") {
		t.Fatalf("a tag pointing at other content must fail the check, got %v", err)
	}
}

func TestWaitForImagesReportsMissingImagesOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	execute := imageListingExec(func(_ context.Context, _ string, _ ...string) (string, error) {
		cancel()
		return imageListing(nil, nil), nil
	})
	err := WaitForImages(ctx, execute, "/custom/k0s", []string{pinnedImage}, time.Millisecond)
	if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), pinnedImage) {
		t.Fatalf("wait error %v", err)
	}
}
