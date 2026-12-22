package operator

import (
	"context"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/settings"
)

const (
	noReceiverMessage   = "no alert receiver is set: every alert goes to the Alertmanager receiver null. Set alertmanager.webhook-url or alertmanager.email-to, see docs/alerts.md#alert-receivers"
	noBackupMessage     = "backup.target is not set: the etcd and OVN snapshots stay on the controllers and are lost with them. Set backup.target and backup.archive-recipients, see docs/backup.md"
	noRecipientsMessage = "backup.archive-recipients is not set: only the key of the host that made an archive opens it. Add an admin recipient, see docs/backup.md"
)

// operationalConditions reports the day-2 settings that an install does not
// need but production does: an alert receiver and an off-cluster backup.
// Both are warnings: they never block anything.
func operationalConditions(values map[string]string, generation int64) []metav1.Condition {
	receiver := metav1.Condition{Type: platformv1.ConditionAlertReceiver, Status: metav1.ConditionTrue, Reason: "Configured", ObservedGeneration: generation}
	if !settings.AlertReceiverConfigured(values) {
		receiver.Status, receiver.Reason, receiver.Message = metav1.ConditionFalse, "NoReceiver", noReceiverMessage
	}
	backup := metav1.Condition{Type: platformv1.ConditionBackupTarget, Status: metav1.ConditionTrue, Reason: "Configured", ObservedGeneration: generation}
	switch {
	case values[settings.BackupTarget] == "":
		backup.Status, backup.Reason, backup.Message = metav1.ConditionFalse, "NoTarget", noBackupMessage
	case values["backup.archive-recipients"] == "":
		backup.Reason, backup.Message = "NoArchiveRecipients", noRecipientsMessage
	}
	return []metav1.Condition{receiver, backup}
}

func (r *ClusterReconciler) reconcileOperational(ctx context.Context, cluster platformv1.Cluster) error {
	var list platformv1.SettingList
	if err := r.Client.List(ctx, &list); err != nil {
		return err
	}
	values := map[string]string{}
	for _, setting := range list.Items {
		values[setting.Name] = setting.Spec.Value
	}
	conditions := operationalConditions(values, cluster.Generation)
	return r.writeStatus(ctx, func(s *platformv1.ClusterStatus) {
		for _, condition := range conditions {
			commonv1.SetCondition(&s.Conditions, condition)
		}
	})
}
