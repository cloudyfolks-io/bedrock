package addons

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
)

// StallAfter is how long a roll may run before it is stalled. A stalled roll
// no longer holds back host maintenance or another addon.
const StallAfter = time.Hour

const (
	reasonUpgrading         = "Upgrading"
	reasonStalled           = "Stalled"
	reasonWaitingForHosts   = "WaitingForHosts"
	reasonHostInMaintenance = "HostInMaintenance"
	reasonWaitingForAddon   = "WaitingForAddon"
	reasonWaitingForHealth  = "WaitingForHealth"
)

// rollPlan is what an addon that may be applied does next.
type rollPlan struct {
	version string
	// start says that a roll is recorded before the first apply.
	start bool
	// hold says that nothing may be applied.
	hold bool
	// reason and message say which gate a roll waits for.
	reason, message string
}

// currentVersion is the version that is on the cluster: the target of a
// running roll, which may be half applied, and otherwise the installed one.
func currentVersion(status platformv1.AddonStatus) string {
	if status.TargetVersion != "" {
		return status.TargetVersion
	}
	return status.Version
}

func rolling(status platformv1.AddonStatus) bool {
	return status.RollStartedAt != nil
}

func stalled(status platformv1.AddonStatus, now time.Time) bool {
	return rolling(status) && now.Sub(status.RollStartedAt.Time) >= StallAfter
}

// MaintenanceBlockers lists the addons whose running roll holds back host
// maintenance, each as a problem of the maintenance.
func MaintenanceBlockers(defs []Definition, addons []platformv1.Addon, now time.Time) []string {
	var blockers []string
	for _, addon := range addons {
		def, known := findDefinition(defs, addon.Name)
		if known && def.BlocksMaintenance && rolling(addon.Status) && !stalled(addon.Status, now) {
			blockers = append(blockers, fmt.Sprintf("the addon %s is being rolled out", addon.Name))
		}
	}
	slices.Sort(blockers)
	return blockers
}

// planRoll decides between applying the installed version, going on with a
// roll and starting one. A roll is the first install, a change of the version,
// or the apply of a new Bedrock release (a patch roll).
func (r *Reconciler) planRoll(ctx context.Context, def Definition, status platformv1.AddonStatus, choice versionChoice) (rollPlan, error) {
	if choice.hold {
		return rollPlan{hold: true}, nil
	}
	listed := versionNames(r.Bundle.AddonVersions(def.Name))
	present := status.ReleaseVersion != "" || status.Version != "" || status.TargetVersion != ""
	patch := status.ReleaseVersion != r.Bundle.Spec.Version
	// An addon without versions has the installed version "".
	installedListed := slices.Contains(listed, status.Version) || len(listed) == 0 && status.Version == ""
	plan := rollPlan{version: choice.target, start: true}
	health := false
	switch {
	// The first install has no gates and waits for no other addon.
	case !present:
		return plan, nil
	case rolling(status) && choice.target == status.TargetVersion:
		if !patch {
			return rollPlan{version: choice.target}, nil
		}
	// A new release repairs the installed version before it changes it, so
	// this roll has no health gate.
	case !rolling(status) && patch && installedListed:
		plan.version = status.Version
	case !rolling(status) && choice.target == status.Version:
		return rollPlan{version: choice.target}, nil
	default:
		health = true
	}
	reason, message, err := r.gate(ctx, def, health)
	if err != nil || reason == "" {
		return plan, err
	}
	blocked := rollPlan{hold: true, reason: reason, message: message}
	// A blocked change keeps applying the installed version. A blocked patch
	// roll applies nothing: the hosts may not have its images.
	if !patch && !rolling(status) && installedListed {
		blocked.version, blocked.hold = status.Version, false
	}
	return blocked, nil
}

// gate says what a roll has to wait for before it starts. An empty reason
// lets it start.
func (r *Reconciler) gate(ctx context.Context, def Definition, health bool) (string, string, error) {
	var hosts platformv1.HostList
	if err := r.Reader.List(ctx, &hosts); err != nil {
		return "", "", err
	}
	var maintained, behind []string
	for _, host := range hosts.Items {
		if host.Spec.Maintenance || host.Status.Maintenance != nil {
			maintained = append(maintained, host.Name)
		}
		if host.Status.AgentVersion != r.Bundle.Spec.Version || r.Bundle.Spec.K0sVersion != "" && host.Status.K0sVersion != r.Bundle.Spec.K0sVersion {
			behind = append(behind, host.Name)
		}
	}
	if len(maintained) > 0 {
		return reasonHostInMaintenance, "waiting for the maintenance of " + strings.Join(maintained, ", "), nil
	}
	// Every host has the images of the release once it runs it.
	if len(behind) > 0 {
		return reasonWaitingForHosts, fmt.Sprintf("waiting for %s to run release %s and its k0s; remove a dead host with bedrock node remove", strings.Join(behind, ", "), r.Bundle.Spec.Version), nil
	}
	if def.Required && def.BlocksMaintenance {
		var addons platformv1.AddonList
		if err := r.Reader.List(ctx, &addons); err != nil {
			return "", "", err
		}
		for _, other := range addons.Items {
			peer, known := findDefinition(r.definitions(), other.Name)
			if other.Name != def.Name && known && peer.Required && peer.BlocksMaintenance && rolling(other.Status) && !stalled(other.Status, time.Now()) {
				return reasonWaitingForAddon, "waiting for the addon " + other.Name, nil
			}
		}
	}
	if health && def.Start != nil {
		ok, message, err := def.Start(ctx, r.Reader)
		if err != nil {
			return reasonWaitingForHealth, err.Error(), nil
		}
		if !ok {
			return reasonWaitingForHealth, message, nil
		}
	}
	return "", "", nil
}

// startRoll records the roll. Nothing of it is applied before this write.
func (r *Reconciler) startRoll(ctx context.Context, name, version string) error {
	return r.writeStatus(ctx, name, func(status *platformv1.AddonStatus) {
		status.TargetVersion = version
		status.ReleaseVersion = r.Bundle.Spec.Version
		status.RollStartedAt = &metav1.Time{Time: time.Now()}
	})
}

// liveReady is the Ready condition of an addon that is not applied: the state
// of the workloads that it has.
func (r *Reconciler) liveReady(ctx context.Context, name string) (metav1.Condition, bool) {
	inventory, err := readInventory(ctx, r.Client, name)
	if err != nil || len(inventory) == 0 {
		return metav1.Condition{}, false
	}
	return r.readyOf(ctx, objectsOf(inventory)), true
}
