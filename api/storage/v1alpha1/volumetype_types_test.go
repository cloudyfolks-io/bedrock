package v1alpha1

import "testing"

func TestTypesAndClassesMapBothWays(t *testing.T) {
	for volumeType, class := range map[string]string{"block": "block", "fast": "vt-fast", "vt-x": "vt-vt-x"} {
		if got := ClassOfType(volumeType); got != class {
			t.Errorf("ClassOfType(%q) = %q, want %q", volumeType, got, class)
		}
		if got := TypeOfClass(class); got != volumeType {
			t.Errorf("TypeOfClass(%q) = %q, want %q", class, got, volumeType)
		}
	}
	for _, class := range []string{"", "filesystem", "block-retain", "vt-", "vt-block"} {
		if got := TypeOfClass(class); got != "" {
			t.Errorf("TypeOfClass(%q) = %q, want none", class, got)
		}
	}
}
