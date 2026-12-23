package addons

import (
	"fmt"
	"slices"
)

const (
	reasonUnknownVersion      = "UnknownVersion"
	reasonVersionNotInRelease = "VersionNotInRelease"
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

func chooseVersion(listed []string, wanted, installed string) versionChoice {
	switch {
	case installed != "" && !slices.Contains(listed, installed):
		return versionChoice{hold: true, reason: reasonVersionNotInRelease, message: fmt.Sprintf("version %s is installed and this release does not have it", installed)}
	case wanted != "" && !slices.Contains(listed, wanted):
		// An addon without versions has one thing to apply, installed or not.
		return versionChoice{target: installed, hold: installed == "" && len(listed) > 0, reason: reasonUnknownVersion, message: fmt.Sprintf("this release has no version %s of the addon", wanted)}
	case wanted != "":
		return versionChoice{target: wanted}
	case installed != "":
		return versionChoice{target: installed}
	case len(listed) > 0:
		return versionChoice{target: listed[len(listed)-1]}
	}
	return versionChoice{}
}

// availableVersions lists what spec.version may be set to.
func availableVersions(listed []string, installed string) []string {
	if installed != "" && !slices.Contains(listed, installed) {
		return nil
	}
	return listed
}
