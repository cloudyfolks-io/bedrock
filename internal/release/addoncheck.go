package release

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
)

// CheckInstalledAddons refuses a release that leaves an installed add-on
// without a way to go on: it has neither the version on the cluster nor one
// that this version may move to. The operator would hold such an add-on.
func CheckInstalledAddons(spec platformv1.ReleaseSpec, addons []platformv1.Addon) error {
	var refused []error
	for _, addon := range addons {
		current := addon.Status.TargetVersion
		if current == "" {
			current = addon.Status.Version
		}
		if current == "" {
			continue
		}
		var names []string
		usable := false
		for _, listed := range spec.Addons {
			if listed.Name != addon.Name {
				continue
			}
			for _, version := range listed.Versions {
				names = append(names, version.Version)
				usable = usable || version.Version == current || slices.Contains(version.From, current)
			}
		}
		switch {
		case usable:
		case len(names) == 0:
			refused = append(refused, fmt.Errorf("add-on %s runs version %s, and %s does not have it; turn it off first", addon.Name, current, spec.Version))
		default:
			refused = append(refused, fmt.Errorf("add-on %s runs version %s, and %s has only %s; first move it with spec.version to one of these, or to one that may move to them", addon.Name, current, spec.Version, strings.Join(names, ", ")))
		}
	}
	return errors.Join(refused...)
}
