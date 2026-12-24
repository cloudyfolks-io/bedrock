package cli

import (
	"context"
	"fmt"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/addons"
	"github.com/cloudyfolks-io/bedrock/internal/release"
)

// The operator installs the required addons after the core release, and init
// returns only after them and after the storage.
const addonInstallTimeout = 30 * time.Minute

var requiredAddons = []string{addons.Rook, addons.KubeVirt}

// The images of these addons are imported before the operator installs them.
// init does not wait for monitoring itself: nothing of the core depends on it.
var preloadedAddons = []string{addons.Rook, addons.KubeVirt, addons.Monitoring}

// defaultAddonImages are the images of the addon version that a new
// installation gets.
func defaultAddonImages(bundle release.Bundle, name string) ([]string, error) {
	listed := bundle.AddonVersions(name)
	if len(listed) == 0 {
		return nil, nil
	}
	newest := listed[len(listed)-1]
	images := release.ImagesOf([]release.Group{{Objects: bundle.Addons[name][newest.Version]}})
	if name != addons.Rook {
		return images, nil
	}
	rook, err := addons.RookPart(newest)
	if err != nil {
		return nil, err
	}
	return append(images, rook.Image), nil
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

// waitStorage waits until the storage is ready, or until only a disk or
// another host can bring it further.
func waitStorage(ctx context.Context, c client.Client, pause time.Duration) error {
	ticker := time.NewTicker(pause)
	defer ticker.Stop()
	var conditions []metav1.Condition
	for {
		var cluster platformv1.Cluster
		if err := c.Get(ctx, client.ObjectKey{Name: platformv1.ClusterName}, &cluster); err == nil {
			conditions = cluster.Status.Conditions
		}
		if storage := meta.FindStatusCondition(conditions, platformv1.ConditionStorageReady); storage != nil {
			if storage.Status == metav1.ConditionTrue {
				return nil
			}
			switch storage.Reason {
			case "NoDevices", "DevicesNotAccepted", platformv1.ReasonWaitingForIdentity, platformv1.ReasonWaitingForHosts:
				return nil
			case "Failed":
				return fmt.Errorf("storage failed: %s", storage.Message)
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("storage is not ready (%s): %w", addonState(conditions), ctx.Err())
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
