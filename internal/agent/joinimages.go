package agent

import (
	"context"
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/host"
	"github.com/cloudyfolks-io/bedrock/internal/release"
)

// checkJoinImages counts the images of the joined bundle that containerd
// does not have yet, and ends the wait when it has all of them.
func checkJoinImages(ctx context.Context, deps Deps) error {
	pending, found, err := host.ReadJoinImages(deps.Root)
	if err != nil || !found {
		return err
	}
	if !runsContainers(deps.Root) {
		return nil
	}
	callCtx, cancel := context.WithTimeout(ctx, ctrCallTimeout)
	defer cancel()
	present, err := containerdImages(callCtx, deps.Exec)
	if err != nil {
		return err
	}
	missing := 0
	for _, ref := range pending.Images {
		names, err := release.ContainerdNames(ref)
		if err != nil {
			return err
		}
		if !containsAll(present, names) {
			missing++
		}
	}
	if missing == 0 {
		logLine(fmt.Sprintf("the %d images of the joined bundle are imported", len(pending.Images)))
		return host.RemoveJoinImages(deps.Root)
	}
	if missing == pending.Missing {
		return nil
	}
	pending.Missing = missing
	return host.WriteJoinImages(deps.Root, pending)
}

func joinImagesCondition(deps Deps, generation int64) []metav1.Condition {
	pending, found, err := host.ReadJoinImages(deps.Root)
	if err != nil || !found {
		return nil
	}
	message := fmt.Sprintf("%d of the %d images of the joined bundle are not imported yet", pending.Missing, len(pending.Images))
	return []metav1.Condition{condition(platformv1.ConditionImagesImported, metav1.ConditionFalse, platformv1.ReasonImagesImporting, message, generation)}
}
