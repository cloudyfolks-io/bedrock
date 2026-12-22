package release

import (
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
)

func TestPendingAndSettled(t *testing.T) {
	applying := []metav1.Condition{{Type: commonv1.ConditionProgressing, Status: metav1.ConditionTrue, Reason: platformv1.ReasonApplyingRelease}}
	installed := []metav1.Condition{{Type: commonv1.ConditionProgressing, Status: metav1.ConditionFalse, Reason: "Installed"}}
	for _, tc := range []struct {
		name             string
		recorded         string
		conditions       []metav1.Condition
		pending, settled bool
	}{
		{"not installed", "", nil, false, false},
		{"same release", "v0.2.0", installed, false, true},
		{"newer operator, condition not written yet", "v0.1.0", installed, true, false},
		{"newer operator, applying", "v0.1.0", applying, true, false},
		{"older operator", "v0.3.0", installed, false, false},
		{"same release, an apply was cut off", "v0.2.0", applying, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := platformv1.Cluster{Status: platformv1.ClusterStatus{Version: tc.recorded, Conditions: tc.conditions}}
			if got := Pending(cluster, "v0.2.0"); got != tc.pending {
				t.Errorf("Pending = %t", got)
			}
			if got := Settled(cluster, "v0.2.0"); got != tc.settled {
				t.Errorf("Settled = %t", got)
			}
		})
	}
}
