package operator

import (
	"testing"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
)

func TestOperationalConditionsWarnWithoutAReceiverOrABackupTarget(t *testing.T) {
	conditions := operationalConditions(map[string]string{}, 3)
	receiver := meta.FindStatusCondition(conditions, platformv1.ConditionAlertReceiver)
	backup := meta.FindStatusCondition(conditions, platformv1.ConditionBackupTarget)
	if receiver == nil || receiver.Status != metav1.ConditionFalse || receiver.Reason != "NoReceiver" || receiver.ObservedGeneration != 3 {
		t.Fatalf("receiver %+v", receiver)
	}
	if backup == nil || backup.Status != metav1.ConditionFalse || backup.Reason != "NoTarget" {
		t.Fatalf("backup %+v", backup)
	}
}

func TestOperationalConditionsAcceptEveryReceiver(t *testing.T) {
	for _, values := range []map[string]string{
		{"alertmanager.webhook-url": "https://hooks.example.test/a"},
		{"alertmanager.critical-webhook-url": "https://hooks.example.test/c"},
		{"alertmanager.email-to": "ops@example.test", "alertmanager.smtp-smarthost": "smtp.example.test:587", "alertmanager.smtp-from": "b@example.test"},
	} {
		if receiver := meta.FindStatusCondition(operationalConditions(values, 1), platformv1.ConditionAlertReceiver); receiver.Status != metav1.ConditionTrue {
			t.Errorf("%v: %+v", values, receiver)
		}
	}
	incomplete := map[string]string{"alertmanager.email-to": "ops@example.test"}
	if receiver := meta.FindStatusCondition(operationalConditions(incomplete, 1), platformv1.ConditionAlertReceiver); receiver.Status != metav1.ConditionFalse {
		t.Errorf("an incomplete mail route sends nothing: %+v", receiver)
	}
}

func TestOperationalConditionsNoteMissingArchiveRecipients(t *testing.T) {
	backup := meta.FindStatusCondition(operationalConditions(map[string]string{"backup.target": "s3://minio.example.test/bedrock"}, 1), platformv1.ConditionBackupTarget)
	if backup.Status != metav1.ConditionTrue || backup.Reason != "NoArchiveRecipients" {
		t.Fatalf("backup %+v", backup)
	}
	backup = meta.FindStatusCondition(operationalConditions(map[string]string{"backup.target": "s3://minio.example.test/bedrock", "backup.archive-recipients": "age1x"}, 1), platformv1.ConditionBackupTarget)
	if backup.Status != metav1.ConditionTrue || backup.Reason != "Configured" {
		t.Fatalf("backup %+v", backup)
	}
}
