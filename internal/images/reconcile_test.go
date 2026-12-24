package images

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/testenv"
)

type loop struct {
	t      *testing.T
	c      client.Client
	status computev1.ImageStatus
	plan   Plan
}

func (l *loop) pass(s Subject) Plan {
	l.t.Helper()
	plan, err := reconcileSubject(context.Background(), l.c, l.c, s, l.status, time.Now())
	if err != nil {
		l.t.Fatal(err)
	}
	l.status = BuildStatus(l.status, 1, plan.Result, metav1.Now())
	l.plan = plan
	return plan
}

func imageSubject(spec computev1.ImageSpec, name string) Subject {
	img := ubuntuImage()
	img.Name = name
	img.Spec = spec
	return SubjectOfImage(img, "acme", "web")
}

func TestReconcileDrivesAnHTTPImageToReady(t *testing.T) {
	c := startEnv(t)
	tenantNamespace(t, c, "acme-web")
	s := imageSubject(httpSpec("https://example.com/rocky.qcow2"), "rocky")
	l := &loop{t: t, c: c}

	if plan := l.pass(s); plan.Result.Phase != "Pending" {
		t.Fatalf("pass 1 %+v", plan.Result)
	}
	dv := fetch(t, c, DataVolumeGVK, "acme-web", "rocky-import")
	if got := nested(t, dv, "spec", "source", "http", "url"); got != "https://example.com/rocky.qcow2" {
		t.Fatalf("url %v", got)
	}
	if dv.GetLabels()["bedrock.cloudyfolks.io/tenant"] != "acme" {
		t.Fatalf("labels %v", dv.GetLabels())
	}

	claim := simulateImportSucceeded(t, c, "acme-web", "rocky-import")
	digest := "uid:" + string(claim.UID)
	if plan := l.pass(s); plan.Result.Phase != "Importing" || plan.Result.Reason != "Snapshotting" {
		t.Fatalf("pass 2 %+v", plan.Result)
	}
	golden := goldenNameOf(s, digest)
	snapshot := fetch(t, c, VolumeSnapshotGVK, "acme-web", golden)
	if got := nested(t, snapshot, "spec", "volumeSnapshotClassName"); got != "block" {
		t.Fatalf("class %v", got)
	}
	if snapshot.GetAnnotations()[AnnotationDigest] != digest || snapshot.GetAnnotations()[AnnotationSourceHash] != SourceHash(s.Spec) {
		t.Fatalf("annotations %v", snapshot.GetAnnotations())
	}

	markSnapshotReady(t, c, "acme-web", golden, "10Gi")
	if plan := l.pass(s); plan.Result.Phase != "Importing" || plan.Result.Reason != "WaitingForDataSource" {
		t.Fatalf("pass 3 %+v", plan.Result)
	}
	for _, name := range []string{"rocky", golden} {
		ds := fetch(t, c, DataSourceGVK, "acme-web", name)
		if got := nested(t, ds, "spec", "source", "snapshot", "name"); got != golden {
			t.Fatalf("data source %s points at %v", name, got)
		}
	}
	if !isGone(c, DataVolumeGVK, "acme-web", "rocky-import") {
		t.Fatal("the import DataVolume must be deleted")
	}

	markDataSourceReady(t, c, "acme-web", "rocky")
	plan := l.pass(s)
	r := plan.Result
	if r.Phase != "Ready" || r.DataSource != "rocky" || r.SizeBytes != 10737418240 || r.Digest != digest || len(r.Versions) != 1 {
		t.Fatalf("pass 4 %+v", r)
	}
}

func TestReconcileDrivesARegistryImageOffline(t *testing.T) {
	c := startEnv(t)
	tenantNamespace(t, c, "acme-web")
	s := imageSubject(registrySpec(cirrosRef), "cirros")
	l := &loop{t: t, c: c}

	l.pass(s)
	dv := fetch(t, c, DataVolumeGVK, "acme-web", "cirros-import")
	if got := nested(t, dv, "spec", "source", "registry", "pullMethod"); got != "node" {
		t.Fatalf("pull method %v", got)
	}
	if got := nested(t, dv, "spec", "source", "registry", "url"); got != "docker://"+cirrosRef {
		t.Fatalf("url %v", got)
	}

	simulateImportSucceeded(t, c, "acme-web", "cirros-import")
	l.pass(s)
	golden := goldenNameOf(s, "sha256:ebdb8d8b9b480f6ee7664ed3fdde8428767664f507d98f94090edeff04d7ebf2")
	markSnapshotReady(t, c, "acme-web", golden, "10Gi")
	l.pass(s)
	markDataSourceReady(t, c, "acme-web", "cirros")
	r := l.pass(s).Result
	if r.Phase != "Ready" || r.Digest != "sha256:ebdb8d8b9b480f6ee7664ed3fdde8428767664f507d98f94090edeff04d7ebf2" {
		t.Fatalf("result %+v", r)
	}
}

func TestReconcileScheduledImageGetsVersionDataSources(t *testing.T) {
	c := startEnv(t)
	tenantNamespace(t, c, "acme-web")
	spec := registrySpec("quay.io/containerdisks/ubuntu:24.04")
	spec.Refresh = &computev1.ImageRefresh{Schedule: "0 3 * * *", Keep: 2}
	s := imageSubject(spec, "ubuntu")
	l := &loop{t: t, c: c}

	l.pass(s)
	cron := fetch(t, c, DataImportCronGVK, "acme-web", "ubuntu")
	if got := nested(t, cron, "spec", "managedDataSource"); got != "ubuntu" {
		t.Fatalf("managed data source %v", got)
	}

	patchObjectStatus(t, c, DataImportCronGVK, "acme-web", "ubuntu", map[string]any{
		"currentImports": []any{map[string]any{"DataVolumeName": "ubuntu-1a2b3c4d5e6f", "Digest": "sha256:1a2b3c4d5e6f0000"}},
		"conditions":     []any{map[string]any{"type": "UpToDate", "status": "True", "reason": "UpToDate", "message": "", "lastTransitionTime": time.Now().UTC().Format(time.RFC3339)}},
	})
	snapshot := GoldenSnapshot(s, "ubuntu-import", "sha256:1a2b3c4d5e6f0000")
	snapshot.SetName("ubuntu-1a2b3c4d5e6f")
	snapshot.SetLabels(map[string]string{labelDataImportCron: "ubuntu"})
	snapshot.SetOwnerReferences(nil)
	snapshot.SetAnnotations(nil)
	applyAll(t, c, snapshot)
	markSnapshotReady(t, c, "acme-web", "ubuntu-1a2b3c4d5e6f", "10Gi")
	alias := DataSource(s, "ubuntu", "ubuntu-1a2b3c4d5e6f")
	alias.SetOwnerReferences(nil)
	alias.SetLabels(nil)
	if err := c.Create(context.Background(), alias); err != nil {
		t.Fatal(err)
	}
	markDataSourceReady(t, c, "acme-web", "ubuntu")

	r := l.pass(s).Result
	if r.Phase != "Ready" || len(r.Versions) != 1 || r.Versions[0].DataSource != "ubuntu-1a2b3c4d5e6f" {
		t.Fatalf("result %+v", r)
	}
	fetch(t, c, DataSourceGVK, "acme-web", "ubuntu-1a2b3c4d5e6f")
	aliasNow := fetch(t, c, DataSourceGVK, "acme-web", "ubuntu")
	for _, entry := range aliasNow.GetManagedFields() {
		if entry.Manager == computev1.ImagesFieldManager {
			t.Fatalf("the alias must stay with CDI: %+v", entry)
		}
	}
}

func TestClusterImageWaitsForTheCatalogNamespace(t *testing.T) {
	c := startEnv(t)
	img := computev1.ClusterImage{ObjectMeta: metav1.ObjectMeta{Name: "ubuntu-24.04", UID: testUID}, Spec: httpSpec("https://example.com/a.qcow2")}
	s := SubjectOfClusterImage(img)
	l := &loop{t: t, c: c}

	plan := l.pass(s)
	if plan.Result.Phase != "Pending" || plan.Result.Reason != "CatalogNamespaceMissing" || len(plan.Apply) != 0 {
		t.Fatalf("plan %+v", plan)
	}

	ensureNamespace(t, c, "bedrock-images", nil)
	l.pass(s)
	dv := fetch(t, c, DataVolumeGVK, "bedrock-images", "ubuntu-24.04-import")
	if owners := dv.GetOwnerReferences(); len(owners) != 1 || owners[0].Kind != "ClusterImage" || owners[0].Controller == nil || !*owners[0].Controller {
		t.Fatalf("owners %v", owners)
	}
}

func TestVolumeRefImageClonesTheClaim(t *testing.T) {
	c := startEnv(t)
	tenantNamespace(t, c, "acme-web")
	s := imageSubject(computev1.ImageSpec{Source: computev1.ImageSource{VolumeRef: &computev1.ImageVolumeSource{Name: "web-root"}}}, "golden")
	l := &loop{t: t, c: c}

	if plan := l.pass(s); plan.Result.Reason != "VolumeNotFound" || len(plan.Apply) != 0 {
		t.Fatalf("plan %+v", plan.Result)
	}
	if !isGone(c, DataVolumeGVK, "acme-web", "golden-import") {
		t.Fatal("no DataVolume without the claim")
	}

	createClaim(t, c, "acme-web", "web-root", "12Gi")
	l.pass(s)
	dv := fetch(t, c, DataVolumeGVK, "acme-web", "golden-import")
	want := map[string]any{"namespace": "acme-web", "name": "web-root"}
	if got := nested(t, dv, "spec", "source", "pvc"); !equalMaps(got, want) {
		t.Fatalf("source %v", got)
	}
	if got := nested(t, dv, "spec", "storage", "resources", "requests", "storage"); got != "12Gi" {
		t.Fatalf("size %v", got)
	}
}

func equalMaps(got any, want map[string]any) bool {
	m, ok := got.(map[string]any)
	return ok && len(m) == len(want) && m["namespace"] == want["namespace"] && m["name"] == want["name"]
}

func TestExecuteIgnoresMissingObjects(t *testing.T) {
	c := startEnv(t)
	tenantNamespace(t, c, "acme-web")
	missing := ImportDataVolume(httpSubject(), 10)
	if err := Execute(context.Background(), c, Plan{Delete: []*unstructured.Unstructured{missing}}); err != nil {
		t.Fatal(err)
	}
}

func TestTenantOfReadsTheNamespaceLabels(t *testing.T) {
	tenant, project := tenantOf(corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{commonv1.LabelTenant: "acme", commonv1.LabelProject: "web"}}})
	if tenant != "acme" || project != "web" {
		t.Fatalf("%q %q", tenant, project)
	}
	tenant, project = tenantOf(corev1.Namespace{})
	if tenant != "" || project != "" {
		t.Fatalf("%q %q", tenant, project)
	}
}

func TestReconcileReportsAFailedApply(t *testing.T) {
	c, cfg := startEnvWithCRDs(t, testenv.CRDPaths())
	watching, err := client.NewWithWatch(cfg, client.Options{Scheme: testScheme(t)})
	if err != nil {
		t.Fatal(err)
	}
	denying := interceptor.NewClient(watching, interceptor.Funcs{
		Apply: func(context.Context, client.WithWatch, runtime.ApplyConfiguration, ...client.ApplyOption) error {
			return errors.New("admission webhook denied the request")
		},
	})
	tenantNamespace(t, c, "acme-web")
	img := httpImage("rocky", "acme-web")
	if err := c.Create(context.Background(), img); err != nil {
		t.Fatal(err)
	}

	r := &ImageReconciler{Client: denying, Now: fixedNow}
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(img)}); err == nil {
		t.Fatal("the failure must be returned for a back off")
	}
	var got computev1.Image
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(img), &got); err != nil {
		t.Fatal(err)
	}
	cond := got.Status.Conditions[0]
	if got.Status.Phase != "Failed" || cond.Status != metav1.ConditionFalse || cond.Reason != "ApplyFailed" || !strings.Contains(cond.Message, "admission webhook denied") {
		t.Fatalf("status %+v", got.Status)
	}
}

func TestImageShowsTheRefusalOfItsImportClaim(t *testing.T) {
	c := startEnv(t)
	tenantNamespace(t, c, "acme-web")
	s := imageSubject(httpSpec("https://example.com/rocky.qcow2"), "rocky")
	l := &loop{t: t, c: c}
	l.pass(s)
	refusal := `is forbidden: exceeded quota: project-quota, requested: block.storageclass.storage.k8s.io/requests.storage=10Gi, used: block.storageclass.storage.k8s.io/requests.storage=5Gi, limited: block.storageclass.storage.k8s.io/requests.storage=12Gi`
	want := `the quota of the project for the volume type "block" is too small: 10Gi more are requested and 5Gi of 12Gi are used`
	dv := fetch(t, c, DataVolumeGVK, "acme-web", "rocky-import")
	dv.Object["status"] = map[string]any{"phase": "Pending", "conditions": []any{
		map[string]any{"type": "Bound", "status": "False", "reason": "ErrExceededQuota", "message": refusal},
	}}
	if err := c.Status().Update(context.Background(), dv); err != nil {
		t.Fatal(err)
	}
	plan := l.pass(s)
	if plan.Result.Phase != "Pending" || plan.Result.Reason != ReasonQuotaExceeded || plan.Result.Message != want || plan.Requeue == 0 {
		t.Fatalf("plan %+v", plan)
	}
}
