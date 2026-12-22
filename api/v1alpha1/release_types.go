package v1alpha1

// A component of a release.
type ReleaseComponent struct {
	// The component.
	Name string `json:"name"`
	// Its version.
	Version string `json:"version"`
	// Its image.
	Image string `json:"image"`
}

// ReleaseSpec is the metadata of a release bundle (release.yaml). It is not a
// cluster object.
type ReleaseSpec struct {
	// The release version.
	Version string `json:"version"`
	// The operator image.
	Image string `json:"image"`
	// The k0s version.
	K0sVersion string `json:"k0sVersion"`
	// The components.
	// +optional
	Components []ReleaseComponent `json:"components,omitempty"`
	// The supported operating systems.
	// +optional
	SupportedOS []string `json:"supportedOS,omitempty"`
	// The checksums of the k0s binaries.
	// +optional
	K0sChecksums map[string]string `json:"k0sChecksums,omitempty"`
	// The checksums of the k0s image bundles.
	// +optional
	K0sAirgapChecksums map[string]string `json:"k0sAirgapChecksums,omitempty"`
	// The checksums of the bedrock binaries.
	// +optional
	BedrockChecksums map[string]string `json:"bedrockChecksums,omitempty"`
	// All images of the release.
	// +optional
	Images []string `json:"images,omitempty"`
}
