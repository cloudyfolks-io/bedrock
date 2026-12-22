package database

import (
	"context"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	databasev1 "github.com/cloudyfolks-io/bedrock/api/database/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/database/engine"
	"github.com/cloudyfolks-io/bedrock/internal/database/valkey"
)

func valkeySpec(uid string) engine.Spec {
	podLabels := map[string]string{"app.kubernetes.io/instance": uid, "app.kubernetes.io/component": "engine"}
	return engine.Spec{
		Name: uid, Namespace: PlatformNamespace, Image: "valkey/valkey:9.1.2@sha256:aaa", CPUMilli: 500, MemoryMi: 1024, StorageGi: 20,
		Instances: 1, Labels: map[string]string{"app.kubernetes.io/instance": uid}, PodLabels: podLabels,
		Images: map[string]string{valkey.ImageExporter: "exporter@sha256:bbb"},
	}
}

func createValkeyDeployment(t *testing.T, c client.Client, spec engine.Spec) {
	t.Helper()
	cfg, err := LoadConfig(context.Background(), c)
	must(t, err)
	must(t, EnsurePlatform(context.Background(), c, cfg))
	objs, err := valkey.Render(spec)
	must(t, err)
	for _, obj := range objs {
		if obj.GetKind() == "Deployment" {
			var deployment appsv1.Deployment
			must(t, runtime.DefaultUnstructuredConverter.FromUnstructured(obj.Object, &deployment))
			create(t, c, &deployment)
		}
	}
}

func platformDeployment(t *testing.T, c client.Client, name string) appsv1.Deployment {
	t.Helper()
	var deployment appsv1.Deployment
	must(t, c.Get(context.Background(), client.ObjectKey{Namespace: PlatformNamespace, Name: name}, &deployment))
	return deployment
}

func TestApplyPlanRestartsAndSuspendsAndResumes(t *testing.T) {
	c := startEnv(t)
	ctx := context.Background()
	uid := "valkey-apply-" + nextSequence()
	spec := valkeySpec(uid)
	createValkeyDeployment(t, c, spec)
	now := time.Date(2026, 10, 19, 12, 0, 0, 0, time.UTC)

	must(t, ApplyPlan(ctx, c, databasev1.DatabaseEngineValkey, spec, Result{Steps: []Step{StepRestart}}, now))
	if got := platformDeployment(t, c, uid).Spec.Template.Annotations["kubectl.kubernetes.io/restartedAt"]; got != "2026-10-19T12:00:00Z" {
		t.Fatalf("restartedAt %q", got)
	}
	must(t, ApplyPlan(ctx, c, databasev1.DatabaseEngineValkey, spec, Result{Steps: []Step{StepSuspend}}, now))
	if replicas := *platformDeployment(t, c, uid).Spec.Replicas; replicas != 0 {
		t.Fatalf("suspended replicas %d", replicas)
	}
	must(t, ApplyPlan(ctx, c, databasev1.DatabaseEngineValkey, spec, Result{Steps: []Step{StepResume}}, now))
	if replicas := *platformDeployment(t, c, uid).Spec.Replicas; replicas != 1 {
		t.Fatalf("resumed replicas %d", replicas)
	}
}

func TestApplyPlanKeepsTheRunningImageUntilARefresh(t *testing.T) {
	c := startEnv(t)
	ctx := context.Background()
	uid := "valkey-image-" + nextSequence()
	spec := valkeySpec(uid)
	createValkeyDeployment(t, c, spec)
	running := spec.Image
	catalog := "valkey/valkey:9.1.3@sha256:ccc"

	spec.Image = ImageToApply(running, "9.1", "9.1", catalog, false)
	must(t, ApplyPlan(ctx, c, databasev1.DatabaseEngineValkey, spec, Result{Steps: []Step{StepResize}}, time.Now()))
	if got := platformDeployment(t, c, uid).Spec.Template.Spec.Containers[0].Image; got != running {
		t.Fatalf("a catalog change rolled the database: %s", got)
	}

	spec.Image = ImageToApply(running, "9.1", "9.1", catalog, true)
	must(t, ApplyPlan(ctx, c, databasev1.DatabaseEngineValkey, spec, Result{Steps: []Step{StepRefreshImage, StepRestart}}, time.Now()))
	if got := platformDeployment(t, c, uid).Spec.Template.Spec.Containers[0].Image; got != catalog {
		t.Fatalf("the refresh did not apply the catalog image: %s", got)
	}
}

func TestApplyPlanCreatesOnePreUpgradeBackup(t *testing.T) {
	scheme := runtime.NewScheme()
	must(t, corev1.AddToScheme(scheme))
	c := fake.NewClientBuilder().WithScheme(scheme).Build()
	spec := engineSpecFor(nil)
	now := time.Date(2026, 10, 19, 12, 0, 0, 0, time.UTC)
	result := Result{Hold: &Refusal{Reason: ReasonBackupRequired, Message: "m"}, RequestBackup: true}
	must(t, ApplyPlan(context.Background(), c, databasev1.DatabaseEnginePostgreSQL, spec, result, now))
	must(t, ApplyPlan(context.Background(), c, databasev1.DatabaseEnginePostgreSQL, spec, result, now))
	list := &unstructured.UnstructuredList{}
	list.SetAPIVersion("postgresql.cnpg.io/v1")
	list.SetKind("BackupList")
	must(t, c.List(context.Background(), list))
	if len(list.Items) != 1 || !strings.HasPrefix(list.Items[0].GetName(), "uid-1-pre-") {
		t.Fatalf("backups %v", list.Items)
	}
}

func TestApplyPlanWithoutBackupAndWithoutStepsChangesNothing(t *testing.T) {
	scheme := runtime.NewScheme()
	c := fake.NewClientBuilder().WithScheme(scheme).Build()
	if err := ApplyPlan(context.Background(), c, databasev1.DatabaseEngineValkey, valkeySpec("uid-9"), Result{}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := ApplyPlan(context.Background(), c, databasev1.DatabaseEngineValkey, valkeySpec("uid-9"), Result{RequestBackup: true}, time.Now()); err == nil {
		t.Fatal("valkey got a backup")
	}
}

func TestOldRequestedAndPreUpgradeMySQLBackupsArePruned(t *testing.T) {
	now := time.Date(2026, 10, 19, 12, 0, 0, 0, time.UTC)
	mysqlBackup := func(name, state string, age time.Duration) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "ps.percona.com/v1", "kind": "PerconaServerMySQLBackup",
			"metadata": map[string]any{"name": name, "namespace": PlatformNamespace, "creationTimestamp": now.Add(-age).Format(time.RFC3339)},
			"spec":     map[string]any{"clusterName": "db-uid-1"},
			"status":   map[string]any{"state": state, "completed": now.Add(-age).Format(time.RFC3339)},
		}}
	}
	backups := []*unstructured.Unstructured{
		mysqlBackup("db-uid-1-req-1", "Succeeded", 72*time.Hour),
		mysqlBackup("db-uid-1-pre-2", "Failed", 72*time.Hour),
		mysqlBackup("db-uid-1-pre-3", "Succeeded", 25*time.Hour),
		mysqlBackup("db-uid-1-req-4", "Running", 72*time.Hour),
		mysqlBackup("db-uid-1-daily-5", "Succeeded", 72*time.Hour),
		mysqlBackup("db-uid-2-req-6", "Succeeded", 72*time.Hour),
	}
	builder := fake.NewClientBuilder().WithScheme(runtime.NewScheme())
	for _, backup := range backups {
		builder = builder.WithObjects(backup.DeepCopy())
	}
	c := builder.Build()
	db := &databasev1.Database{Spec: databasev1.DatabaseSpec{Engine: databasev1.DatabaseEngineMySQL, Backup: databasev1.DatabaseBackupSpec{Enabled: true, RetentionDays: days(1)}}}
	db.UID = "uid-1"
	r := &Reconciler{Client: c, Now: func() time.Time { return now }}
	stored := make([]*unstructured.Unstructured, 0, len(backups))
	for _, backup := range backups {
		got := backup.DeepCopy()
		must(t, c.Get(context.Background(), client.ObjectKeyFromObject(backup), got))
		stored = append(stored, got)
	}
	r.pruneMySQLBackups(context.Background(), &flow{cfg: Config{BackupMaxAge: 26 * time.Hour}, db: db}, stored)
	for _, backup := range backups {
		got := &unstructured.Unstructured{}
		got.SetGroupVersionKind(backup.GroupVersionKind())
		must(t, c.Get(context.Background(), client.ObjectKeyFromObject(backup), got))
		deleting := got.GetDeletionTimestamp() != nil
		if want := backup.GetName() == "db-uid-1-req-1" || backup.GetName() == "db-uid-1-pre-2"; deleting != want {
			t.Errorf("%s deleting %v", backup.GetName(), deleting)
		}
		if deleting && (len(got.GetFinalizers()) != 1 || got.GetFinalizers()[0] != "percona.com/delete-backup") {
			t.Errorf("%s finalizers %v", backup.GetName(), got.GetFinalizers())
		}
	}
}

func TestTheNewestSucceededMySQLBackupIsNeverPruned(t *testing.T) {
	now := time.Date(2026, 10, 19, 12, 0, 0, 0, time.UTC)
	backup := func(name, state string, age time.Duration) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{
			"metadata": map[string]any{"name": name, "creationTimestamp": now.Add(-age).Format(time.RFC3339)},
			"status":   map[string]any{"state": state, "completed": now.Add(-age).Format(time.RFC3339)},
		}}
	}
	// The schedule is stuck: the newest succeeded backup is an old requested one, which a restore resolves to.
	newest := backup("db-uid-1-req-2", "Succeeded", 48*time.Hour)
	older := backup("db-uid-1-req-1", "Succeeded", 96*time.Hour)
	failed := backup("db-uid-1-pre-3", "Failed", 24*time.Hour)
	expired := expiredMySQLBackups("db-uid-1", []*unstructured.Unstructured{failed, newest, older}, now.Add(-12*time.Hour))
	names := []string{}
	for _, b := range expired {
		names = append(names, b.GetName())
	}
	if len(names) != 2 || names[0] != "db-uid-1-pre-3" || names[1] != "db-uid-1-req-1" {
		t.Fatalf("expired %v, want the failed and the older requested backup only", names)
	}
}
