package addons

import (
	"slices"
	"testing"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
)

// catalog lists 1.0, 1.1 from 1.0, and 1.2 from 1.1.
func catalog() []platformv1.ReleaseAddonVersion {
	return []platformv1.ReleaseAddonVersion{
		{Version: "1.0"},
		{Version: "1.1", From: []string{"1.0"}},
		{Version: "1.2", From: []string{"1.1"}},
	}
}

func TestChooseVersionAndAvailableVersions(t *testing.T) {
	cases := map[string]struct {
		listed          []platformv1.ReleaseAddonVersion
		wanted, current string
		rolling         bool
		available       []string
		target, reason  string
		hold            bool
	}{
		"first install":                       {listed: catalog(), available: []string{"1.0", "1.1", "1.2"}, target: "1.2"},
		"first install of a chosen version":   {listed: catalog(), wanted: "1.0", available: []string{"1.0", "1.1", "1.2"}, target: "1.0"},
		"first install of an unknown version": {listed: catalog(), wanted: "9.9", available: []string{"1.0", "1.1", "1.2"}, reason: reasonUnknownVersion, hold: true},
		"installed stays":                     {listed: catalog(), current: "1.0", available: []string{"1.0", "1.1"}, target: "1.0"},
		"allowed":                             {listed: catalog(), wanted: "1.1", current: "1.0", available: []string{"1.0", "1.1"}, target: "1.1"},
		"downgrade":                           {listed: catalog(), wanted: "1.0", current: "1.1", available: []string{"1.1", "1.2"}, target: "1.1", reason: reasonDowngrade},
		"skip":                                {listed: catalog(), wanted: "1.2", current: "1.0", available: []string{"1.0", "1.1"}, target: "1.0", reason: reasonSkippedVersion},
		"unknown":                             {listed: catalog(), wanted: "9.9", current: "1.0", available: []string{"1.0", "1.1"}, target: "1.0", reason: reasonUnknownVersion},
		"in progress":                         {listed: catalog(), current: "1.1", rolling: true, available: []string{"1.1"}, target: "1.1"},
		"in progress with the same spec":      {listed: catalog(), wanted: "1.1", current: "1.1", rolling: true, available: []string{"1.1"}, target: "1.1"},
		"in progress with another spec":       {listed: catalog(), wanted: "1.2", current: "1.1", rolling: true, available: []string{"1.1"}, target: "1.1", reason: reasonChangeInProgress},
		"in progress and asked back":          {listed: catalog(), wanted: "1.0", current: "1.1", rolling: true, available: []string{"1.1"}, target: "1.1", reason: reasonChangeInProgress},
		"removed without a from path":         {listed: catalog(), current: "0.8", reason: reasonVersionNotInRelease, hold: true},
		"removed with a from path":            {listed: catalog()[1:], current: "1.0", available: []string{"1.1"}, reason: reasonVersionNotInRelease, hold: true},
		"removed and moved on":                {listed: catalog()[1:], wanted: "1.1", current: "1.0", available: []string{"1.1"}, target: "1.1"},
		"removed while in progress":           {listed: catalog()[1:], wanted: "1.1", current: "1.0", rolling: true, available: []string{"1.1"}, target: "1.1"},
		"no versions":                         {wanted: "1.0", reason: reasonUnknownVersion},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got := availableVersions(tc.listed, tc.current, tc.rolling); !slices.Equal(got, tc.available) {
				t.Errorf("available %v, want %v", got, tc.available)
			}
			got := chooseVersion(tc.listed, tc.wanted, tc.current, tc.rolling, false)
			if got.target != tc.target || got.reason != tc.reason || got.hold != tc.hold {
				t.Errorf("choice %+v, want target %q reason %q hold %v", got, tc.target, tc.reason, tc.hold)
			}
		})
	}
}

func TestARequiredAddonIsNeverToldToTurnOff(t *testing.T) {
	for name, tc := range map[string]struct {
		listed []platformv1.ReleaseAddonVersion
		want   string
	}{
		"without a from path": {catalog(), "version 0.8 is installed and this release does not have it; install a Bedrock release that lists version 0.8"},
		"with a from path":    {[]platformv1.ReleaseAddonVersion{{Version: "1.1", From: []string{"0.8"}}}, "version 0.8 is installed and this release does not have it; set spec.version to 1.1, or install a Bedrock release that lists version 0.8"},
	} {
		if got := chooseVersion(tc.listed, "", "0.8", false, true); got.message != tc.want {
			t.Errorf("%s: %q, want %q", name, got.message, tc.want)
		}
	}
}
