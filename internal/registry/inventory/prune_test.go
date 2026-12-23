package inventory

import (
	"maps"
	"slices"
	"testing"
)

func TestPruneDropsWhatWasReadOfBlobsThatAreGone(t *testing.T) {
	scanner := Scanner{
		sizes: map[string]int64{"sha256:kept": 1, "sha256:gone": 2},
		named: map[string][]string{"sha256:kept": nil, "sha256:gone": {"sha256:kept"}},
	}
	scanner.Prune(map[string]int64{"sha256:kept": 1})
	if got := slices.Collect(maps.Keys(scanner.sizes)); !slices.Equal(got, []string{"sha256:kept"}) {
		t.Errorf("sizes %q", got)
	}
	if got := slices.Collect(maps.Keys(scanner.named)); !slices.Equal(got, []string{"sha256:kept"}) {
		t.Errorf("manifests %q", got)
	}
}
