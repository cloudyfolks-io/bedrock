package operator

import (
	"context"
	"slices"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/addons"
)

func TestMaintenanceWaitsForTheRollOfAnAddonThatBlocksIt(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 23, 9, 0, 0, 0, time.UTC)
	rolling := func(name string, since time.Duration) *platformv1.Addon {
		return &platformv1.Addon{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Status:     platformv1.AddonStatus{RollStartedAt: &metav1.Time{Time: now.Add(-since)}},
		}
	}
	w := newMaintWorld(t)
	for _, addon := range []*platformv1.Addon{rolling("storage", time.Minute), rolling("stuck", addons.StallAfter), rolling("free", time.Minute)} {
		must(t, w.c.Create(ctx, addon))
	}
	r := w.reconciler()
	r.Now = func() time.Time { return now }
	r.Addons = []addons.Definition{{Name: "storage", BlocksMaintenance: true}, {Name: "stuck", BlocksMaintenance: true}, {Name: "free"}}
	f, err := r.facts(ctx, platformv1.Host{ObjectMeta: metav1.ObjectMeta{Name: "n1"}})
	if err != nil {
		t.Fatal(err)
	}
	want := "the addon storage is being rolled out"
	if got := maintenanceOtherProblems(f); !slices.Contains(got, want) || slices.ContainsFunc(f.Rolling, func(s string) bool { return s != want }) {
		t.Fatalf("problems %q, rolling %q", got, f.Rolling)
	}
}
