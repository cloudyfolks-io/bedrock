package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/cloudyfolks-io/bedrock/api/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/operator"
)

const nodeMaintenanceUsage = `usage: bedrock node maintenance on NAME [--wait] [--timeout 30m] [--kubeconfig FILE]
       bedrock node maintenance off NAME [--wait] [--timeout 30m] [--kubeconfig FILE]
       bedrock node maintenance status NAME [--kubeconfig FILE]`

type nodeMaintenanceOptions struct {
	action     string
	name       string
	kubeconfig string
	wait       bool
	timeout    time.Duration
}

// NodeMaintenanceDeps are the outside dependencies of bedrock node
// maintenance.
type NodeMaintenanceDeps struct {
	Client   func(kubeconfig string) (client.Client, error)
	Now      func() time.Time
	Interval time.Duration
}

func defaultNodeMaintenanceDeps() NodeMaintenanceDeps {
	return NodeMaintenanceDeps{Client: newClusterClient, Now: time.Now}
}

func parseNodeMaintenanceFlags(args []string, stderr io.Writer) (nodeMaintenanceOptions, error) {
	var o nodeMaintenanceOptions
	if len(args) == 0 || (args[0] != "on" && args[0] != "off" && args[0] != "status") {
		fmt.Fprintln(stderr, nodeMaintenanceUsage)
		return o, errors.New("on, off or status is required")
	}
	o.action = args[0]
	flags := flag.NewFlagSet("node maintenance "+o.action, flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.StringVar(&o.kubeconfig, "kubeconfig", "/var/lib/k0s/pki/admin.conf", "admin kubeconfig of this controller")
	if o.action != "status" {
		flags.BoolVar(&o.wait, "wait", false, "follow the progress until the host is in maintenance (on) or out of it (off)")
		flags.DurationVar(&o.timeout, "timeout", 30*time.Minute, "how long --wait follows the progress; the operator goes on after it")
	}
	var positional []string
	args = args[1:]
	for len(args) > 0 {
		if err := flags.Parse(args); err != nil {
			return o, err
		}
		args = flags.Args()
		if len(args) > 0 {
			positional = append(positional, args[0])
			args = args[1:]
		}
	}
	if len(positional) != 1 {
		fmt.Fprintln(stderr, nodeMaintenanceUsage)
		return o, errors.New("one host name is required")
	}
	o.name = strings.ToLower(positional[0])
	return o, nil
}

func nodeMaintenanceCommand(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	o, err := parseNodeMaintenanceFlags(args, stderr)
	if err != nil {
		return 2
	}
	return RunNodeMaintenance(ctx, o, defaultNodeMaintenanceDeps(), stdout, stderr)
}

// RunNodeMaintenance asks for the maintenance of a host (spec.maintenance)
// or ends it, or shows its state. The operator does the work and writes
// the progress in status.maintenance and the condition MaintenanceMode.
func RunNodeMaintenance(ctx context.Context, o nodeMaintenanceOptions, deps NodeMaintenanceDeps, stdout, stderr io.Writer) int {
	c, err := deps.Client(o.kubeconfig)
	if err != nil {
		return fail(stderr, fmt.Errorf("run this on a controller with the admin kubeconfig: %w", err))
	}
	var host v1alpha1.Host
	if err := c.Get(ctx, client.ObjectKey{Name: o.name}, &host); err != nil {
		return fail(stderr, fmt.Errorf("host %s: %w", o.name, err))
	}
	if o.action == "status" {
		printMaintenance(stdout, host, deps.Now())
		return 0
	}
	on := o.action == "on"
	if on && host.Annotations[operator.HostRemovingAnnotation] != "" {
		return fail(stderr, fmt.Errorf("bedrock node remove takes %s out of the cluster; it cannot enter maintenance", o.name))
	}
	if host.Spec.Maintenance == on {
		fmt.Fprintf(stdout, "spec.maintenance of %s is already %v\n", o.name, on)
	} else {
		patched := host.DeepCopy()
		patched.Spec.Maintenance = on
		if err := c.Patch(ctx, patched, client.MergeFrom(&host)); err != nil {
			return fail(stderr, err)
		}
		switch {
		case on:
			fmt.Fprintf(stdout, "maintenance of %s requested; the operator checks that the cluster can spare it, then cordons it, sets noout on its OSDs, live-migrates its VMs and drains it\n", o.name)
		case host.Status.Maintenance == nil:
			// A refused (or not yet started) maintenance changed nothing on
			// the host: there is nothing to undo.
			fmt.Fprintf(stdout, "maintenance of %s cancelled; it had not started, so the host is unchanged\n", o.name)
		default:
			fmt.Fprintf(stdout, "end of the maintenance of %s requested; the operator uncordons it and waits for its OSDs, its monitor and Ceph\n", o.name)
		}
	}
	if !o.wait {
		fmt.Fprintf(stdout, "follow it with bedrock node maintenance status %s\n", o.name)
		return 0
	}
	return followMaintenance(ctx, c, o, deps, stdout, stderr)
}

// maintenanceDone tells whether the host reached what the action asked
// for.
func maintenanceDone(host v1alpha1.Host, on bool) bool {
	if on {
		return v1alpha1.InMaintenance(host)
	}
	condition := meta.FindStatusCondition(host.Status.Conditions, v1alpha1.ConditionMaintenanceMode)
	return host.Status.Maintenance == nil && (condition == nil || condition.Reason != v1alpha1.ReasonMaintenanceRefused)
}

func followMaintenance(ctx context.Context, c client.Client, o nodeMaintenanceOptions, deps NodeMaintenanceDeps, stdout, stderr io.Writer) int {
	interval := deps.Interval
	if interval <= 0 {
		interval = 3 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, o.timeout)
	defer cancel()
	on := o.action == "on"
	last := ""
	for {
		var host v1alpha1.Host
		if err := c.Get(ctx, client.ObjectKey{Name: o.name}, &host); err != nil && ctx.Err() == nil {
			return fail(stderr, err)
		}
		condition := meta.FindStatusCondition(host.Status.Conditions, v1alpha1.ConditionMaintenanceMode)
		// A condition written before the request (observedGeneration below
		// it) says nothing about the request.
		if condition != nil && condition.ObservedGeneration >= host.Generation {
			if line := condition.Reason + ": " + condition.Message; line != last {
				fmt.Fprintf(stdout, "%s %s\n", deps.Now().UTC().Format(time.TimeOnly), line)
				last = line
			}
		}
		if host.Name != "" && maintenanceDone(host, on) {
			if on {
				fmt.Fprintf(stdout, "%s is in maintenance; end it with bedrock node maintenance off %s\n", o.name, o.name)
			} else {
				fmt.Fprintf(stdout, "%s is out of maintenance\n", o.name)
			}
			return 0
		}
		select {
		case <-ctx.Done():
			state := "no report from the operator yet"
			if condition != nil {
				state = condition.Reason
			}
			return fail(stderr, fmt.Errorf("%s after %s; the operator goes on. Follow it with bedrock node maintenance status %s", state, o.timeout, o.name))
		case <-time.After(interval):
		}
	}
}

// printMaintenance shows the maintenance of a host: what is asked for,
// the phase, the progress or the reasons of a refusal, and the times.
func printMaintenance(w io.Writer, host v1alpha1.Host, now time.Time) {
	requested := "off"
	if host.Spec.Maintenance {
		requested = "on"
	}
	status := host.Status.Maintenance
	phase := "NotInMaintenance"
	if status != nil {
		phase = status.Phase
	}
	condition := meta.FindStatusCondition(host.Status.Conditions, v1alpha1.ConditionMaintenanceMode)
	if status == nil && condition != nil && condition.Reason == v1alpha1.ReasonMaintenanceRefused {
		phase = v1alpha1.ReasonMaintenanceRefused
	}
	line := func(key, value string) { fmt.Fprintf(w, "%-10s %s\n", key+":", value) }
	line("host", host.Name)
	line("requested", requested+" (spec.maintenance)")
	line("phase", phase)
	if condition != nil {
		// lastTransitionTime is when the status (True or False) last
		// changed, not the reason: a refusal that is cancelled stays False.
		state := fmt.Sprintf("%s since %s, reason %s", condition.Status, since(condition.LastTransitionTime.Time, now), condition.Reason)
		if condition.ObservedGeneration < host.Generation {
			state += " (the operator has not seen the last request yet)"
		}
		line("condition", state)
		if reasons, ok := strings.CutPrefix(condition.Message, refusalPrefix(condition.Message)); ok && condition.Reason == v1alpha1.ReasonMaintenanceRefused {
			fmt.Fprintln(w, "refused:")
			for _, reason := range strings.Split(reasons, "; ") {
				fmt.Fprintf(w, "  - %s\n", reason)
			}
		} else if condition.Message != "" {
			line("progress", condition.Message)
		}
	}
	if status != nil {
		line("started", since(status.StartedAt.Time, now))
		if status.EnteredAt != nil {
			line("entered", fmt.Sprintf("%s, took %s", since(status.EnteredAt.Time, now), status.EnteredAt.Sub(status.StartedAt.Time).Round(time.Second)))
		}
		if status.LeavingAt != nil {
			line("leaving", since(status.LeavingAt.Time, now))
		}
		noout := "-"
		if len(status.NoOutOSDs) > 0 {
			names := make([]string, 0, len(status.NoOutOSDs))
			for _, id := range status.NoOutOSDs {
				names = append(names, fmt.Sprintf("osd.%d", id))
			}
			noout = strings.Join(names, ", ")
		}
		line("noout", noout)
		vms := "VMs"
		if status.Migrated == 1 {
			vms = "VM"
		}
		line("migrated", fmt.Sprintf("%d %s", status.Migrated, vms))
	}
}

// refusalPrefix is the text of a refusal before its list of reasons.
func refusalPrefix(message string) string {
	if index := strings.Index(message, "): "); index >= 0 && strings.HasPrefix(message, "refused") {
		return message[:index+3]
	}
	return ""
}

func since(at time.Time, now time.Time) string {
	return fmt.Sprintf("%s (%s ago)", at.UTC().Format(time.RFC3339), now.Sub(at).Round(time.Second))
}
