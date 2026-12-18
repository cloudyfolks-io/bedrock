package release

import (
	"slices"

	"github.com/cloudyfolks-io/bedrock/api/v1alpha1"
)

// Includes reports whether the release lists the component. An optional
// product is part of a release only when its component is listed.
func Includes(bundle Bundle, component string) bool {
	return slices.ContainsFunc(bundle.Spec.Components, func(c v1alpha1.ReleaseComponent) bool { return c.Name == component })
}
