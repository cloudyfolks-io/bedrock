package cli

import (
	"context"
	"fmt"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/addons"
	"github.com/cloudyfolks-io/bedrock/internal/release"
)

// An installation has its storage when init returns, although the operator
// installs Rook as an addon after the core release.
const rookInstallTimeout = 30 * time.Minute

// defaultRookImages are the images of the Rook version that a new
// installation gets.
func defaultRookImages(bundle release.Bundle) ([]string, error) {
	listed := bundle.AddonVersions(addons.Rook)
	if len(listed) == 0 {
		return nil, nil
	}
	newest := listed[len(listed)-1]
	rook, err := addons.RookPart(newest)
	if err != nil {
		return nil, err
	}
	return append(release.ImagesOf([]release.Group{{Objects: bundle.Addons[addons.Rook][newest.Version]}}), rook.Image), nil
}

// waitAddonVersion waits until the addon runs a version.
func waitAddonVersion(ctx context.Context, c client.Client, name string, pause time.Duration) error {
	ticker := time.NewTicker(pause)
	defer ticker.Stop()
	var addon platformv1.Addon
	for {
		err := c.Get(ctx, client.ObjectKey{Name: name}, &addon)
		if err == nil && addon.Status.Version != "" {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("addon %s is not installed (%s): %w", name, addonState(addon.Status.Conditions), ctx.Err())
		case <-ticker.C:
		}
	}
}

func addonState(conditions []metav1.Condition) string {
	var states []string
	for _, condition := range conditions {
		states = append(states, fmt.Sprintf("%s=%s %s: %s", condition.Type, condition.Status, condition.Reason, condition.Message))
	}
	if len(states) == 0 {
		return "no condition"
	}
	return strings.Join(states, "; ")
}
