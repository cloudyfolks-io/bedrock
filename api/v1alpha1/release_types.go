package v1alpha1

type ReleaseComponent struct {
	Name    string `json:"name"`
	Version string `json:"version"`
	Image   string `json:"image"`
}

// ReleaseSpec is the metadata of a release bundle (release.yaml). It is not a
// cluster object.
type ReleaseSpec struct {
	Version    string `json:"version"`
	Image      string `json:"image"`
	K0sVersion string `json:"k0sVersion"`
	// +optional
	Components []ReleaseComponent `json:"components,omitempty"`
	// +optional
	SupportedOS []string `json:"supportedOS,omitempty"`
	// +optional
	K0sChecksums map[string]string `json:"k0sChecksums,omitempty"`
	// +optional
	K0sAirgapChecksums map[string]string `json:"k0sAirgapChecksums,omitempty"`
	// +optional
	BedrockChecksums map[string]string `json:"bedrockChecksums,omitempty"`
	// +optional
	Images []string `json:"images,omitempty"`
}
