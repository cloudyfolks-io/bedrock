package release

import (
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
)

func TestCheckInstalledAddons(t *testing.T) {
	spec := platformv1.ReleaseSpec{Version: "v0.2.0", Addons: []platformv1.ReleaseAddon{
		{Name: "rook-ceph", Versions: []platformv1.ReleaseAddonVersion{{Version: "1.21", From: []string{"1.20"}}, {Version: "1.22", From: []string{"1.21"}}}},
	}}
	for name, c := range map[string]struct {
		addon, version, target string
		refused                []string
	}{
		"listed":                            {addon: "rook-ceph", version: "1.21"},
		"not listed, with a way to go on":   {addon: "rook-ceph", version: "1.20"},
		"not listed":                        {addon: "rook-ceph", version: "1.19", refused: []string{"add-on rook-ceph runs version 1.19", "v0.2.0 has only 1.21, 1.22", "spec.version"}},
		"a roll to a listed version":        {addon: "rook-ceph", version: "1.19", target: "1.21"},
		"a roll to a version that is gone":  {addon: "rook-ceph", version: "1.21", target: "1.30", refused: []string{"runs version 1.30"}},
		"not installed":                     {addon: "rook-ceph"},
		"gone from the release":             {addon: "kata", version: "3.2", refused: []string{"add-on kata runs version 3.2", "v0.2.0 does not have it", "turn it off"}},
		"without versions, not in the list": {addon: "descheduler"},
	} {
		t.Run(name, func(t *testing.T) {
			err := CheckInstalledAddons(spec, []platformv1.Addon{{
				ObjectMeta: metav1.ObjectMeta{Name: c.addon},
				Status:     platformv1.AddonStatus{Version: c.version, TargetVersion: c.target},
			}})
			if (err != nil) != (c.refused != nil) {
				t.Fatalf("error %v, want %v", err, c.refused)
			}
			for _, part := range c.refused {
				if !strings.Contains(err.Error(), part) {
					t.Errorf("error %q lacks %q", err, part)
				}
			}
		})
	}
}

func TestCheckInstalledAddonsNamesEveryAddon(t *testing.T) {
	err := CheckInstalledAddons(platformv1.ReleaseSpec{Version: "v0.2.0"}, []platformv1.Addon{
		{ObjectMeta: metav1.ObjectMeta{Name: "a"}, Status: platformv1.AddonStatus{Version: "1.0"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "b"}, Status: platformv1.AddonStatus{Version: "2.0"}},
	})
	if err == nil || !strings.Contains(err.Error(), "add-on a ") || !strings.Contains(err.Error(), "add-on b ") {
		t.Fatalf("error %v", err)
	}
}
