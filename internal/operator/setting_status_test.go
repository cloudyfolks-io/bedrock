package operator

import (
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
)

func TestSettingStatusDoesNotMutateInput(t *testing.T) {
	setting := platformv1.Setting{
		ObjectMeta: metav1.ObjectMeta{Name: "storage.replicas", Generation: 2},
		Spec:       platformv1.SettingSpec{Value: "0"},
		Status: platformv1.SettingStatus{
			ObservedGeneration: 2,
			Applied:            "3",
		},
	}
	commonv1.SetCondition(&setting.Status.Conditions, metav1.Condition{
		Type:               commonv1.ConditionReady,
		Status:             metav1.ConditionTrue,
		Reason:             "Valid",
		ObservedGeneration: 2,
	})

	next := settingStatus(setting, nil)

	if len(setting.Status.Conditions) != 1 || setting.Status.Conditions[0].Status != metav1.ConditionTrue || setting.Status.Conditions[0].Reason != "Valid" {
		t.Fatalf("input status was mutated, got %+v", setting.Status.Conditions)
	}
	if commonv1.IsConditionTrue(next.Conditions, commonv1.ConditionReady) {
		t.Fatalf("returned status should not be Ready, got %+v", next.Conditions)
	}
	if len(next.Conditions) != 1 || next.Conditions[0].Reason != "Invalid" {
		t.Fatalf("expected Invalid reason, got %+v", next.Conditions)
	}
	if next.Applied != "" {
		t.Fatalf("expected Applied to be cleared, got %q", next.Applied)
	}
	if statusEqual(setting.Status, next) {
		t.Fatal("statusEqual should report a difference between input and returned status")
	}
}

func TestSettingStatusRefusesAnOverlappingRange(t *testing.T) {
	setting := platformv1.Setting{
		ObjectMeta: metav1.ObjectMeta{Name: "database.vip-range", Generation: 1},
		Spec:       platformv1.SettingSpec{Value: "100.69.0.0/25"},
	}
	next := settingStatus(setting, map[string]string{"database.vip-range": "100.69.0.0/25"})
	if len(next.Conditions) != 1 || next.Conditions[0].Reason != "Invalid" || next.Applied != "" {
		t.Fatalf("status %+v", next)
	}
	other := platformv1.Setting{ObjectMeta: metav1.ObjectMeta{Name: "storage.replicas", Generation: 1}, Spec: platformv1.SettingSpec{Value: "2"}}
	if next := settingStatus(other, map[string]string{"database.vip-range": "100.69.0.0/25"}); next.Applied != "2" {
		t.Fatalf("an unrelated Setting was refused: %+v", next)
	}
}
