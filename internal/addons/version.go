package addons

import (
	"fmt"
	"slices"
	"strings"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/release"
)

const (
	reasonUnknownVersion      = "UnknownVersion"
	reasonVersionNotInRelease = "VersionNotInRelease"
	reasonDowngrade           = "Downgrade"
	reasonSkippedVersion      = "SkippedVersion"
	reasonChangeInProgress    = "ChangeInProgress"
)

// versionChoice says which version of an addon to apply. An addon without
// versions has no listed version and the target "".
type versionChoice struct {
	target string
	// hold says that nothing may be applied.
	hold bool
	// reason and message say why spec.version or the installed version is not
	// followed.
	reason, message string
}

// chooseVersion takes the version that is on the cluster, which is the target
// of a running roll and otherwise the installed version.
func chooseVersion(listed []platformv1.ReleaseAddonVersion, wanted, current string, rolling, required bool) versionChoice {
	names := versionNames(listed)
	available := availableVersions(listed, current, rolling)
	switch {
	case current == "" && wanted == "":
		if len(names) == 0 {
			return versionChoice{}
		}
		return versionChoice{target: names[len(names)-1]}
	case wanted != "" && slices.Contains(available, wanted):
		return versionChoice{target: wanted}
	case current != "" && !slices.Contains(names, current):
		state := fmt.Sprintf("version %s is installed", current)
		if rolling {
			state = fmt.Sprintf("the roll to version %s has not finished", current)
		}
		way := "turn the addon off and on again"
		if required {
			way = "install a Bedrock release that lists version " + current
		}
		if len(available) > 0 {
			way = "set spec.version to " + strings.Join(available, " or ") + ", or " + way
		}
		return versionChoice{hold: true, reason: reasonVersionNotInRelease, message: fmt.Sprintf("%s and this release does not have it; %s", state, way)}
	case wanted == "" || wanted == current:
		return versionChoice{target: current}
	}
	// An addon without versions has one thing to apply, installed or not.
	choice := versionChoice{target: current, hold: current == "" && len(names) > 0}
	switch {
	case !slices.Contains(names, wanted):
		choice.reason, choice.message = reasonUnknownVersion, fmt.Sprintf("this release has no version %s of the addon", wanted)
	case rolling:
		choice.reason, choice.message = reasonChangeInProgress, fmt.Sprintf("the change to version %s has to finish before version %s", current, wanted)
	case release.CompareVersions(wanted, current) < 0:
		choice.reason, choice.message = reasonDowngrade, fmt.Sprintf("version %s is installed and version %s is older", current, wanted)
	default:
		choice.reason, choice.message = reasonSkippedVersion, fmt.Sprintf("version %s cannot move to version %s directly", current, wanted)
	}
	return choice
}

// availableVersions lists what spec.version may be set to.
func availableVersions(listed []platformv1.ReleaseAddonVersion, current string, rolling bool) []string {
	names := versionNames(listed)
	if current == "" {
		return names
	}
	if rolling && slices.Contains(names, current) {
		return []string{current}
	}
	var available []string
	for _, version := range listed {
		if version.Version == current || slices.Contains(version.From, current) {
			available = append(available, version.Version)
		}
	}
	return available
}

func versionNames(listed []platformv1.ReleaseAddonVersion) []string {
	var names []string
	for _, version := range listed {
		names = append(names, version.Version)
	}
	return names
}
