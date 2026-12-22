package operator

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	databasev1 "github.com/cloudyfolks-io/bedrock/api/database/v1alpha1"
	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
)

const (
	oldRunning = "quay.io/a/running:1"
	oldScaled  = "quay.io/a/scaled:1"
	oldCron    = "quay.io/a/cron:1"
	oldCustom  = "quay.io/a/custom:1"
	oldHistory = "quay.io/a/history:1"
	oldUnused  = "quay.io/a/unused:1"
	oldDone    = "quay.io/a/done:1"
)

func podSpec(image string) corev1.PodSpec {
	return corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: image}}}
}

func template(image string) corev1.PodTemplateSpec {
	return corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"a": "b"}}, Spec: podSpec(image)}
}

func createOldImageUsers(t *testing.T, ctx context.Context, c client.Client) {
	t.Helper()
	selector := &metav1.LabelSelector{MatchLabels: map[string]string{"a": "b"}}
	history := func(namespace string) *appsv1.ReplicaSet {
		return &appsv1.ReplicaSet{
			ObjectMeta: metav1.ObjectMeta{Name: "old", Namespace: namespace, OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "Deployment", Name: "web", UID: "1"}}},
			Spec:       appsv1.ReplicaSetSpec{Replicas: ptr.To[int32](0), Selector: selector, Template: template(oldHistory)},
		}
	}
	cronSpec := template(oldCron)
	cronSpec.Spec.RestartPolicy = corev1.RestartPolicyNever
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "running", Namespace: "default"}, Spec: podSpec(oldRunning)}
	done := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "done", Namespace: "default"}, Spec: podSpec(oldDone)}
	for _, obj := range []client.Object{
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "bedrock-system"}},
		pod, done,
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "default"}, Spec: appsv1.DeploymentSpec{Replicas: ptr.To[int32](0), Selector: selector, Template: template(oldScaled)}},
		&batchv1.CronJob{ObjectMeta: metav1.ObjectMeta{Name: "nightly", Namespace: "default"}, Spec: batchv1.CronJobSpec{Schedule: "0 0 1 1 *", Suspend: ptr.To(true), JobTemplate: batchv1.JobTemplateSpec{Spec: batchv1.JobSpec{Template: cronSpec}}}},
		&databasev1.DatabaseVersion{ObjectMeta: metav1.ObjectMeta{Name: "valkey-9"}, Spec: databasev1.DatabaseVersionSpec{Engine: "valkey", Major: "9", Port: 6379, Image: oldCustom + "@sha256:" + strings.Repeat("a", 64)}},
		history("bedrock-system"),
	} {
		if err := c.Create(ctx, obj); err != nil {
			t.Fatal(err)
		}
	}
	done.Status.Phase = corev1.PodSucceeded
	if err := c.Status().Update(ctx, done); err != nil {
		t.Fatal(err)
	}
}

// operatorClient is a client that may do what the ClusterRole of the
// operator says, and no more.
func operatorClient(t *testing.T, ctx context.Context, admin client.Client, reader func(user string) client.Client) client.Client {
	t.Helper()
	role, err := OperatorRole(rbacBundle(t))
	if err != nil {
		t.Fatal(err)
	}
	binding := &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "as-operator"}, RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: role.Name}, Subjects: []rbacv1.Subject{{Kind: "User", Name: "as-operator"}}}
	for _, obj := range []client.Object{&role, binding} {
		if err := admin.Create(ctx, obj); err != nil {
			t.Fatal(err)
		}
	}
	return reader("as-operator")
}

func oldImagesHost(name string, spec platformv1.ReleaseSpec, images ...string) *platformv1.Host {
	return &platformv1.Host{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       platformv1.HostSpec{Roles: []string{"control-plane"}},
		Status:     platformv1.HostStatus{AgentVersion: spec.Version, K0sVersion: spec.K0sVersion, OlderImages: images},
	}
}

func createHost(t *testing.T, ctx context.Context, c client.Client, host *platformv1.Host) {
	t.Helper()
	status := host.Status
	if err := c.Create(ctx, host); err != nil {
		t.Fatal(err)
	}
	host.Status = status
	if err := c.Status().Update(ctx, host); err != nil {
		t.Fatal(err)
	}
}

func oldImagesOf(t *testing.T, ctx context.Context, c client.Client) *platformv1.OldImagesStatus {
	t.Helper()
	var cluster platformv1.Cluster
	if err := c.Get(ctx, client.ObjectKey{Name: platformv1.ClusterName}, &cluster); err != nil {
		t.Fatal(err)
	}
	return cluster.Status.OldImages
}

func TestOldImages(t *testing.T) {
	admin, cfg := StartTestEnv(t)
	ctx := context.Background()
	bundle := testBundle(t)
	createOldImageUsers(t, ctx, admin)
	createClusterWithStatus(t, ctx, admin, platformv1.ClusterStatus{Version: bundle.Spec.Version})
	reader := operatorClient(t, ctx, admin, func(user string) client.Client { return impersonateAs(t, cfg, user, []string{"system:authenticated"}) })
	now := time.Now().Truncate(time.Second)
	old := &OldImages{Client: admin, Reader: reader, Bundle: bundle, Now: func() time.Time { return now }}
	run := func() *platformv1.OldImagesStatus {
		t.Helper()
		if err := old.Run(ctx); err != nil {
			t.Fatal(err)
		}
		return oldImagesOf(t, ctx, admin)
	}

	if got := run(); got != nil {
		t.Fatalf("no host holds old images: %+v", got)
	}

	all := []string{oldCron, oldCustom, oldDone, oldHistory, oldRunning, oldScaled, oldUnused}
	host := oldImagesHost("node-a", bundle.Spec, all...)
	createHost(t, ctx, admin, host)
	got := run()
	if got == nil || got.Message != "" || got.Release != bundle.Spec.Version || !got.CheckedAt.Time.Equal(now) {
		t.Fatalf("%+v", got)
	}
	if want := []string{oldDone, oldHistory, oldUnused}; !slices.Equal(got.Removable, want) {
		t.Fatalf("removable %v, want %v", got.Removable, want)
	}
	users := map[string]string{}
	for _, kept := range got.Kept {
		users[kept.Image] = strings.Join(kept.UsedBy, ",")
	}
	want := map[string]string{oldCron: "CronJob default/nightly", oldCustom: "DatabaseVersion.database.cloudyfolks.io valkey-9", oldRunning: "Pod default/running", oldScaled: "Deployment default/web"}
	if len(users) != len(want) {
		t.Fatalf("kept %v", users)
	}
	for image, user := range want {
		if users[image] != user {
			t.Errorf("%s used by %q, want %q", image, users[image], user)
		}
	}

	waits := func(change func(*platformv1.Host), message string) {
		t.Helper()
		var current platformv1.Host
		if err := admin.Get(ctx, client.ObjectKeyFromObject(host), &current); err != nil {
			t.Fatal(err)
		}
		before := current.DeepCopy()
		change(&current)
		status := current.Status
		if err := admin.Update(ctx, &current); err != nil {
			t.Fatal(err)
		}
		current.Status = status
		if err := admin.Status().Update(ctx, &current); err != nil {
			t.Fatal(err)
		}
		if got := run(); len(got.Removable) != 0 || !strings.Contains(got.Message, message) {
			t.Fatalf("want %q: %+v", message, got)
		}
		before.ResourceVersion = current.ResourceVersion
		status = before.Status
		if err := admin.Update(ctx, before); err != nil {
			t.Fatal(err)
		}
		before.Status = status
		if err := admin.Status().Update(ctx, before); err != nil {
			t.Fatal(err)
		}
	}
	waits(func(h *platformv1.Host) { h.Spec.Maintenance = true }, "in maintenance")
	waits(func(h *platformv1.Host) {
		h.Status.Maintenance = &platformv1.HostMaintenanceStatus{Phase: platformv1.MaintenancePhaseLeaving, StartedAt: metav1.NewTime(now)}
	}, "in maintenance")
	waits(func(h *platformv1.Host) { h.Status.AgentVersion = "v0.0.1" }, "does not run release")

	// A kind that the operator does not know keeps every image.
	crd := &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "widgets.example.io"},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: "example.io", Scope: apiextensionsv1.ClusterScoped,
			Names:    apiextensionsv1.CustomResourceDefinitionNames{Plural: "widgets", Kind: "Widget"},
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{Name: "v1", Served: true, Storage: true, Schema: &apiextensionsv1.CustomResourceValidation{OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{Type: "object"}}}},
		},
	}
	scheme := runtime.NewScheme()
	if err := apiextensionsv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	extensions, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	if err := extensions.Create(ctx, crd); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(20 * time.Second)
	for {
		got = run()
		if strings.Contains(got.Message, "Widget") && strings.Contains(got.Message, "forbidden") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%+v", got)
		}
		time.Sleep(200 * time.Millisecond)
	}
	if len(got.Removable) != 0 {
		t.Fatalf("removable %v", got.Removable)
	}
}

func TestOldImagesWaitsForTheRecordedRelease(t *testing.T) {
	admin, _ := StartTestEnv(t)
	ctx := context.Background()
	bundle := testBundle(t)
	createClusterWithStatus(t, ctx, admin, platformv1.ClusterStatus{Version: "v0.0.1"})
	createHost(t, ctx, admin, oldImagesHost("node-a", bundle.Spec, oldUnused))
	old := &OldImages{Client: admin, Reader: admin, Bundle: bundle, Now: time.Now}
	if err := old.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if got := oldImagesOf(t, ctx, admin); got != nil {
		t.Fatalf("%+v", got)
	}
}
