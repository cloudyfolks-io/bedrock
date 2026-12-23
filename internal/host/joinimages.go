package host

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/cloudyfolks-io/bedrock/internal/hostpaths"
)

// JoinImagesFile lists the images of the bundle that bedrock join gave to
// k0s. k0s imports them after it starts, one by one, and kubelet is up
// before the import ends. The node keeps the taint
// bedrock.cloudyfolks.io/images-importing while the file exists; the agent
// removes the file when containerd has every image.
var JoinImagesFile = hostpaths.Rel(hostpaths.JoinImagesFile)

type JoinImages struct {
	Images  []string `json:"images"`
	Missing int      `json:"missing"`
}

func WriteJoinImages(root string, images JoinImages) error {
	path := filepath.Join(root, JoinImagesFile)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	raw, err := json.Marshal(images)
	if err != nil {
		return err
	}
	_, err = ReplaceFile(path, string(raw)+"\n", 0o644)
	return err
}

// ReadJoinImages returns false when no import is pending.
func ReadJoinImages(root string) (JoinImages, bool, error) {
	raw, err := os.ReadFile(filepath.Join(root, JoinImagesFile))
	if errors.Is(err, fs.ErrNotExist) {
		return JoinImages{}, false, nil
	}
	if err != nil {
		return JoinImages{}, false, err
	}
	var images JoinImages
	if err := json.Unmarshal(raw, &images); err != nil {
		return JoinImages{}, false, err
	}
	return images, true, nil
}

func RemoveJoinImages(root string) error {
	if err := os.Remove(filepath.Join(root, JoinImagesFile)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}
