package release

import (
	"context"
	"fmt"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

type groupEvents struct {
	beforeReady func(context.Context, Group) error
	before      string
	after       string
}

func Install(ctx context.Context, c client.Client, bundle Bundle, vars map[string]string, gates Gates, interval, groupTimeout time.Duration, report func(group Group, err error)) error {
	return applyGroups(ctx, c, bundle, vars, gates, interval, groupTimeout, report, SkipHook, SkipHook, groupEvents{})
}

func SkipHook(context.Context, Group) error {
	return nil
}

func InstallGroups(ctx context.Context, c client.Client, bundle Bundle, vars map[string]string, gates Gates, interval, groupTimeout time.Duration, report func(group Group, err error), before, after func(ctx context.Context, group Group) error) error {
	return applyGroups(ctx, c, bundle, vars, gates, interval, groupTimeout, report, before, after, groupEvents{before: "pre-install", after: "post-install"})
}

func UpgradeGroups(ctx context.Context, c client.Client, bundle Bundle, vars map[string]string, gates Gates, interval, groupTimeout time.Duration, report func(group Group, err error), before, beforeReady, after func(ctx context.Context, group Group) error) error {
	return applyGroups(ctx, c, bundle, vars, gates, interval, groupTimeout, report, before, after, groupEvents{before: "pre-upgrade", beforeReady: beforeReady, after: "post-upgrade"})
}

func applyGroups(ctx context.Context, c client.Client, bundle Bundle, vars map[string]string, gates Gates, interval, groupTimeout time.Duration, report func(group Group, err error), before, after func(ctx context.Context, group Group) error, events groupEvents) error {
	bundle, err := render(bundle, vars)
	if err != nil {
		return err
	}
	previous, err := ReadInventory(ctx, c)
	if err != nil {
		return err
	}
	applier := Applier{Client: c}
	currentGroups := make([]Group, 0, len(bundle.Groups))
	for _, group := range bundle.Groups {
		selected := forHelmEvents(group, "", events.before, events.after)
		err := applyGroup(ctx, c, applier, gates, selected, interval, groupTimeout, before, after, events)
		report(selected, err)
		if err != nil {
			return fmt.Errorf("group %s: %w", group.Name, err)
		}
		currentGroups = append(currentGroups, selected)
	}
	current := InventoryOf(currentGroups)
	if err := applier.Prune(ctx, previous, current); err != nil {
		return err
	}
	return WriteInventory(ctx, c, current)
}

func groupContext(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if timeout <= 0 {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, timeout)
}

func InstallGroup(ctx context.Context, c client.Client, bundle Bundle, vars map[string]string, gates Gates, interval, groupTimeout time.Duration, name string, before, after func(ctx context.Context, group Group) error) error {
	return applyNamedGroup(ctx, c, bundle, vars, gates, interval, groupTimeout, name, before, after, groupEvents{})
}

// ReapplyGroup applies the objects of one group again without its Helm
// hooks. A change of the cluster's members (a join or a host removal)
// re-renders a group, but its version stays, so the pre-upgrade and
// post-upgrade hooks of the chart have nothing to do and would only touch
// the running network on every join.
func ReapplyGroup(ctx context.Context, c client.Client, bundle Bundle, vars map[string]string, gates Gates, interval, groupTimeout time.Duration, name string, before, beforeReady, after func(ctx context.Context, group Group) error) error {
	return applyNamedGroup(ctx, c, bundle, vars, gates, interval, groupTimeout, name, before, after, groupEvents{beforeReady: beforeReady})
}

// ApplyGroup applies the objects of one group as InstallGroup does, without
// waiting for them.
func ApplyGroup(ctx context.Context, c client.Client, bundle Bundle, vars map[string]string, name string) error {
	group, err := renderGroup(bundle, vars, name)
	if err != nil {
		return err
	}
	if err := (Applier{Client: c}).Apply(ctx, forHelmEvents(group, "")); err != nil {
		return fmt.Errorf("group %s: %w", group.Name, err)
	}
	return nil
}

func applyNamedGroup(ctx context.Context, c client.Client, bundle Bundle, vars map[string]string, gates Gates, interval, groupTimeout time.Duration, name string, before, after func(ctx context.Context, group Group) error, events groupEvents) error {
	group, err := renderGroup(bundle, vars, name)
	if err != nil {
		return err
	}
	selected := forHelmEvents(group, "", events.before, events.after)
	if err := applyGroup(ctx, c, Applier{Client: c}, gates, selected, interval, groupTimeout, before, after, events); err != nil {
		return fmt.Errorf("group %s: %w", group.Name, err)
	}
	return nil
}

func render(bundle Bundle, vars map[string]string) (Bundle, error) {
	bundle, err := Substitute(bundle, vars)
	if err != nil {
		return Bundle{}, err
	}
	bundle, err = SetPodMTU(bundle, vars)
	if err != nil {
		return Bundle{}, err
	}
	bundle = SetCentralTopology(bundle, vars)
	return SetControlReplicas(bundle, vars), nil
}

func renderGroup(bundle Bundle, vars map[string]string, name string) (Group, error) {
	bundle, err := render(bundle, vars)
	if err != nil {
		return Group{}, err
	}
	for _, group := range bundle.Groups {
		if group.Name == name {
			return group, nil
		}
	}
	return Group{}, fmt.Errorf("group %s: not in the release", name)
}

func applyGroup(ctx context.Context, c client.Client, applier Applier, gates Gates, group Group, interval, timeout time.Duration, before, after func(ctx context.Context, group Group) error, events groupEvents) error {
	groupCtx, cancel := groupContext(ctx, timeout)
	defer cancel()
	if err := before(groupCtx, group); err != nil {
		return err
	}
	steps := []string{""}
	if events.before != "" {
		steps = []string{events.before, "", events.after}
	}
	for _, event := range steps {
		phase := forHelmEvents(group, event)
		if err := applier.Apply(groupCtx, phase); err != nil {
			return err
		}
		if event == "" && events.beforeReady != nil {
			if err := events.beforeReady(groupCtx, phase); err != nil {
				return err
			}
		}
		if err := WaitGroup(groupCtx, c, gates, phase, interval); err != nil {
			return err
		}
	}
	return after(groupCtx, group)
}
