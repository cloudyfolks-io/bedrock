package operator

import (
	"context"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
)

// The controllers of a newer operator start before its Cluster reconciler has
// written the Progressing condition.
func TestANewerOperatorHoldsHostWorkBeforeItWritesTheCondition(t *testing.T) {
	ctx := context.Background()
	for recorded, want := range map[string]bool{"": false, "v0.1.0": true, "v0.2.0": false, "v0.3.0": false} {
		cluster := &platformv1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: platformv1.ClusterName}, Status: platformv1.ClusterStatus{Version: recorded}}
		c := fake.NewClientBuilder().WithScheme(newTestScheme(t)).WithObjects(cluster).Build()

		renewal, err := (&HostReconciler{Client: c, APIReader: c, Release: "v0.2.0"}).certRenewalInput(ctx, nil, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		if renewal.Applying != want {
			t.Errorf("cluster at %q: certificate renewal sees Applying=%t", recorded, renewal.Applying)
		}
		maintenance, err := (&MaintenanceReconciler{Client: c, APIReader: c, Release: "v0.2.0"}).facts(ctx, platformv1.Host{ObjectMeta: metav1.ObjectMeta{Name: "a"}})
		if err != nil {
			t.Fatal(err)
		}
		if maintenance.Applying != want {
			t.Errorf("cluster at %q: maintenance sees Applying=%t", recorded, maintenance.Applying)
		}
	}
}
