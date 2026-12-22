package operator

import (
	"context"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
)

const (
	// MaintenanceFinalizer holds the deletion of a Host while it has
	// status.maintenance, until the operator undid what the maintenance
	// did: the cordon of the Node, the noout flags of status.maintenance.noOutOSDs
	// and the VirtualMachineInstanceMigrations that it started.
	MaintenanceFinalizer = "bedrock.cloudyfolks.io/maintenance"

	// maintenanceFinalizerTimeout bounds how long a deleted Host waits for
	// Ceph to clear its noout flags (or for any other undo step). Then the
	// operator gives up, records a Warning event that names what is left
	// and lets the Host go.
	maintenanceFinalizerTimeout = 10 * time.Minute

	// ReasonMaintenanceLeftovers is the reason of the Warning event when a
	// deleted Host went before the operator could undo all of its
	// maintenance.
	ReasonMaintenanceLeftovers = "MaintenanceLeftovers"
)

// ensureMaintenanceFinalizer adds (or drops) the MaintenanceFinalizer and keeps the
// resource version of host current, so the status writes that follow keep
// their optimistic lock.
func ensureMaintenanceFinalizer(ctx context.Context, c client.Client, host *platformv1.Host, present bool) error {
	if controllerutil.ContainsFinalizer(host, MaintenanceFinalizer) == present {
		return nil
	}
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var latest platformv1.Host
		if err := c.Get(ctx, client.ObjectKeyFromObject(host), &latest); err != nil {
			return client.IgnoreNotFound(err)
		}
		changed := controllerutil.AddFinalizer(&latest, MaintenanceFinalizer)
		if !present {
			changed = controllerutil.RemoveFinalizer(&latest, MaintenanceFinalizer)
		}
		if changed {
			if err := c.Update(ctx, &latest); err != nil {
				return client.IgnoreNotFound(err)
			}
		}
		host.ResourceVersion = latest.ResourceVersion
		host.Finalizers = latest.Finalizers
		return nil
	})
}

// deleteMaintenanceMigrations deletes the VirtualMachineInstanceMigrations
// that the maintenance of the host started; KubeVirt cancels one that runs.
func deleteMaintenanceMigrations(ctx context.Context, c client.Client, name string) error {
	var list unstructured.UnstructuredList
	list.SetGroupVersionKind(vmimGVK.GroupVersion().WithKind(vmimGVK.Kind + "List"))
	err := c.List(ctx, &list, client.MatchingLabels{MaintenanceHostLabel: name})
	if meta.IsNoMatchError(err) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, migration := range list.Items {
		if err := client.IgnoreNotFound(c.Delete(ctx, &migration)); err != nil {
			return err
		}
	}
	return nil
}

// finalize undoes the maintenance of a deleted Host, then drops the
// finalizer: it deletes the migrations of the maintenance, uncordons the
// Node and clears the noout flags of status.maintenance.noOutOSDs at once,
// without waiting for the OSDs to be up (the Host goes, so nobody would
// clear them later; Ceph recovers the copies of OSDs that stay down).
//
// A step that fails is tried again every 10 s for maintenanceFinalizerTimeout
// after the deletion. Then the operator records a Warning event on the
// Host that names what is left and how to undo it by hand, and drops the
// finalizer anyway: an unreachable Ceph must not keep a Host forever. A
// noout flag left behind shows as the Ceph health warning OSD_FLAGS.
//
// A Host that bedrock node remove removes has no Node and no OSDs any more:
// only the migrations go.
func (r *MaintenanceReconciler) finalize(ctx context.Context, host *platformv1.Host) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(host, MaintenanceFinalizer) {
		return ctrl.Result{}, nil
	}
	var left []string
	if err := deleteMaintenanceMigrations(ctx, r.Client, host.Name); err != nil {
		left = append(left, fmt.Sprintf("the VirtualMachineInstanceMigrations labelled %s=%s (%v)", MaintenanceHostLabel, host.Name, err))
	}
	if !removing(*host) && host.Status.Maintenance != nil {
		if problem := r.uncordonDeleted(ctx, host.Name); problem != "" {
			left = append(left, problem)
		}
		if problem := r.clearDeletedNoOut(ctx, host); problem != "" {
			left = append(left, problem)
		}
	}
	if len(left) > 0 {
		waited := r.now().Sub(host.DeletionTimestamp.Time)
		if waited < maintenanceFinalizerTimeout {
			ctrl.LoggerFrom(ctx).Info("the deleted Host waits for its maintenance to be undone", "host", host.Name, "left", left)
			return ctrl.Result{RequeueAfter: maintenanceStepInterval}, nil
		}
		message := fmt.Sprintf("the Host was deleted during its maintenance; after %s the operator gave up undoing: %s", maintenanceFinalizerTimeout, strings.Join(left, "; "))
		ctrl.LoggerFrom(ctx).Info(message, "host", host.Name)
		r.event(host, corev1.EventTypeWarning, ReasonMaintenanceLeftovers, message)
	}
	return ctrl.Result{}, ensureMaintenanceFinalizer(ctx, r.Client, host, false)
}

func (r *MaintenanceReconciler) uncordonDeleted(ctx context.Context, name string) string {
	err := setUnschedulable(ctx, r.Client, name, false)
	if err == nil || apierrors.IsNotFound(err) {
		return ""
	}
	return fmt.Sprintf("the cordon of the Node (kubectl uncordon %s; %v)", name, err)
}

func (r *MaintenanceReconciler) clearDeletedNoOut(ctx context.Context, host *platformv1.Host) string {
	ids := host.Status.Maintenance.NoOutOSDs
	if len(ids) == 0 {
		return ""
	}
	present, err := cephPresent(ctx, r.Client)
	if err == nil && !present {
		return ""
	}
	if err == nil {
		err = r.ceph(host.Name).setNoOut(ctx, ids, false)
	}
	if err == nil {
		return ""
	}
	return fmt.Sprintf("the noout flag of %s (ceph osd rm-noout %s; %v)", strings.Join(osdNames(ids), ", "), strings.Join(osdNames(ids), " "), err)
}
