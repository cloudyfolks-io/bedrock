package addons

import (
	"context"
	"maps"
	"slices"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/release"
	"github.com/cloudyfolks-io/bedrock/internal/ssa"
)

// withVersions lists loki in these versions. Every version installs the objects
// of loki and one ConfigMap that names it.
func withVersions(versions ...string) release.Bundle {
	objects := testBundle.AddonObjects(Loki)
	bundle := testBundle
	bundle.Addons = maps.Clone(testBundle.Addons)
	bundle.Addons[Loki] = map[string][]*unstructured.Unstructured{}
	listed := platformv1.ReleaseAddon{Name: Loki}
	for _, version := range versions {
		bundle.Addons[Loki][version] = append(slices.Clone(objects), markerOf(version))
		entry := platformv1.ReleaseAddonVersion{Version: version}
		if previous := len(listed.Versions) - 1; previous >= 0 {
			entry.From = []string{listed.Versions[previous].Version}
		}
		listed.Versions = append(listed.Versions, entry)
	}
	others := slices.DeleteFunc(slices.Clone(testBundle.Spec.Addons), func(a platformv1.ReleaseAddon) bool { return a.Name == Loki })
	bundle.Spec.Addons = append(others, listed)
	return bundle
}

func markerOf(version string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]any{"namespace": "monitoring", "name": "loki-" + version}}}
}

func installed(c client.Client, version string) bool {
	return exists(c, &corev1.ConfigMap{}, "monitoring", "loki-"+version)
}

func versionedFixture(t *testing.T, versions ...string) (*Reconciler, client.Client) {
	t.Helper()
	r, c := newFixture(t)
	r.Bundle = withVersions(versions...)
	return r, c
}

func setStatusVersion(t *testing.T, c client.Client, name, version string) {
	t.Helper()
	addon := getAddon(t, c, name)
	addon.Status.Version = version
	if err := c.Status().Update(context.Background(), &addon); err != nil {
		t.Fatal(err)
	}
}

func hasCondition(t *testing.T, c client.Client, name, conditionType string) bool {
	t.Helper()
	return slices.ContainsFunc(getAddon(t, c, name).Status.Conditions, func(found metav1.Condition) bool { return found.Type == conditionType })
}

func checkVersionCurrent(t *testing.T, c client.Client, status metav1.ConditionStatus, reason string) {
	t.Helper()
	if got := condition(t, c, Loki, ConditionVersionCurrent); got.Status != status || got.Reason != reason {
		t.Errorf("VersionCurrent %+v, want %s %s", got, status, reason)
	}
}

func checkVersions(t *testing.T, c client.Client, version string, available ...string) {
	t.Helper()
	status := getAddon(t, c, Loki).Status
	if status.Version != version || !slices.Equal(status.AvailableVersions, available) {
		t.Errorf("version %q of %v, want %q of %v", status.Version, status.AvailableVersions, version, available)
	}
}

func install(t *testing.T, r *Reconciler, c client.Client) {
	t.Helper()
	runReconcile(t, r, Loki)
	markWorkloadsReady(t, c, Loki)
	runReconcile(t, r, Loki)
}

func TestTheNewestVersionIsInstalledAndReportedOnceItIsReady(t *testing.T) {
	r, c := versionedFixture(t, "3.6", "3.7")
	createAddon(t, c, Loki, true, "")
	runReconcile(t, r, Loki)
	if !installed(c, "3.7") || installed(c, "3.6") {
		t.Fatal("the newest version was not applied")
	}
	checkVersions(t, c, "", "3.7")
	checkVersionCurrent(t, c, metav1.ConditionFalse, "Upgrading")
	markWorkloadsReady(t, c, Loki)
	for range 3 {
		runReconcile(t, r, Loki)
		checkVersions(t, c, "3.7", "3.7")
		checkVersionCurrent(t, c, metav1.ConditionTrue, "Current")
	}
}

func TestSpecVersionChoosesTheVersion(t *testing.T) {
	r, c := versionedFixture(t, "3.6", "3.7")
	createAddon(t, c, Loki, true, "")
	updateAddon(t, c, Loki, func(a *platformv1.Addon) { a.Spec.Version = "3.6" })
	install(t, r, c)
	if !installed(c, "3.6") || installed(c, "3.7") {
		t.Fatal("spec.version was not applied")
	}
	checkVersions(t, c, "3.6", "3.6", "3.7")
}

func TestTheInstalledVersionStaysWithoutSpecVersion(t *testing.T) {
	r, c := versionedFixture(t, "3.6", "3.7")
	createAddon(t, c, Loki, true, "")
	setStatusVersion(t, c, Loki, "3.6")
	runReconcile(t, r, Loki)
	if !installed(c, "3.6") || installed(c, "3.7") {
		t.Fatal("the installed version did not stay")
	}
}

func TestAnUnknownSpecVersionKeepsTheInstalledOne(t *testing.T) {
	r, c := versionedFixture(t, "3.7")
	createAddon(t, c, Loki, true, "")
	install(t, r, c)
	updateAddon(t, c, Loki, func(a *platformv1.Addon) { a.Spec.Version = "9.9" })
	if err := c.Delete(context.Background(), &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "monitoring", Name: "loki-3.7"}}); err != nil {
		t.Fatal(err)
	}
	runReconcile(t, r, Loki)
	if !installed(c, "3.7") {
		t.Fatal("the installed version is not applied any more")
	}
	checkVersions(t, c, "3.7", "3.7")
	checkVersionCurrent(t, c, metav1.ConditionFalse, "UnknownVersion")
	if got := condition(t, c, Loki, "Ready"); got.Status != metav1.ConditionTrue {
		t.Errorf("ready %+v", got)
	}
}

func TestAnUnknownSpecVersionInstallsNothing(t *testing.T) {
	r, c := versionedFixture(t, "3.7")
	createAddon(t, c, Loki, true, "")
	updateAddon(t, c, Loki, func(a *platformv1.Addon) { a.Spec.Version = "9.9" })
	runReconcile(t, r, Loki)
	if exists(c, &appsv1.StatefulSet{}, "monitoring", Loki) {
		t.Fatal("objects were applied")
	}
	checkVersionCurrent(t, c, metav1.ConditionFalse, "UnknownVersion")
	if got := condition(t, c, Loki, "Ready"); got.Status != metav1.ConditionFalse || got.Reason != "UnknownVersion" {
		t.Errorf("ready %+v", got)
	}
}

func TestAnInstalledVersionThatTheReleaseLacksIsNotTouched(t *testing.T) {
	r, c := versionedFixture(t, "3.7")
	createAddon(t, c, Loki, true, "")
	setStatusVersion(t, c, Loki, "3.5")
	ctx := context.Background()
	old := markerOf("3.5")
	if err := c.Create(ctx, old.DeepCopy()); err != nil {
		t.Fatal(err)
	}
	if err := writeInventory(ctx, c, Loki, inventoryOf([]*unstructured.Unstructured{old})); err != nil {
		t.Fatal(err)
	}
	runReconcile(t, r, Loki)
	if exists(c, &appsv1.StatefulSet{}, "monitoring", Loki) || !installed(c, "3.5") {
		t.Fatal("the objects were changed")
	}
	checkVersions(t, c, "3.5")
	checkVersionCurrent(t, c, metav1.ConditionFalse, "VersionNotInRelease")
	if got := condition(t, c, Loki, "Ready"); got.Status != metav1.ConditionFalse || got.Reason != "VersionNotInRelease" {
		t.Errorf("ready %+v", got)
	}
	disable(t, c, Loki)
	runReconcile(t, r, Loki)
	if installed(c, "3.5") {
		t.Fatal("disable did not prune from the inventory")
	}
	checkVersions(t, c, "", "3.7")
	if hasCondition(t, c, Loki, ConditionVersionCurrent) {
		t.Error("a removed addon has a version condition")
	}
}

func TestTheInstalledVersionSurvivesUnreadyWorkloadsAndTheDelete(t *testing.T) {
	r, c := versionedFixture(t, "3.7")
	createAddon(t, c, Loki, true, "")
	install(t, r, c)
	var statefulSet appsv1.StatefulSet
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: "monitoring", Name: Loki}, &statefulSet); err != nil {
		t.Fatal(err)
	}
	statefulSet.Status.ReadyReplicas, statefulSet.Status.AvailableReplicas = 0, 0
	if err := c.Status().Update(context.Background(), &statefulSet); err != nil {
		t.Fatal(err)
	}
	runReconcile(t, r, Loki)
	if got := condition(t, c, Loki, "Ready"); got.Status != metav1.ConditionFalse {
		t.Fatalf("ready %+v", got)
	}
	checkVersions(t, c, "3.7", "3.7")
	checkVersionCurrent(t, c, metav1.ConditionTrue, "Current")
	createPod(t, c, "monitoring", "loki-0", map[string]string{"app.kubernetes.io/name": Loki})
	if err := c.Delete(context.Background(), &platformv1.Addon{ObjectMeta: metav1.ObjectMeta{Name: Loki}}); err != nil {
		t.Fatal(err)
	}
	runReconcile(t, r, Loki)
	if got := condition(t, c, Loki, "Ready"); got.Reason != "Pruning" {
		t.Fatalf("ready %+v", got)
	}
	checkVersions(t, c, "3.7", "3.7")
}

func TestDisableClearsTheInstalledVersionWhenThePodsAreGone(t *testing.T) {
	r, c := versionedFixture(t, "3.7")
	createAddon(t, c, Loki, true, "")
	install(t, r, c)
	pod := createPod(t, c, "monitoring", "loki-0", map[string]string{"app.kubernetes.io/name": Loki})
	disable(t, c, Loki)
	runReconcile(t, r, Loki)
	checkVersions(t, c, "3.7", "3.7")
	if err := c.Delete(context.Background(), pod, client.GracePeriodSeconds(0)); err != nil {
		t.Fatal(err)
	}
	runReconcile(t, r, Loki)
	checkVersions(t, c, "", "3.7")
}

// The pods of an older version can carry labels that the newest one does not.
func TestPruneWaitsForThePodsOfEveryVersion(t *testing.T) {
	r, c := versionedFixture(t, "3.6", "3.7")
	old := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1", "kind": "DaemonSet",
		"metadata": map[string]any{"namespace": "monitoring", "name": "old-agent"},
		"spec": map[string]any{
			"selector": map[string]any{"matchLabels": map[string]any{"app": "old-agent"}},
			"template": map[string]any{
				"metadata": map[string]any{"labels": map[string]any{"app": "old-agent"}},
				"spec":     map[string]any{"containers": []any{map[string]any{"name": "c", "image": "example.test/c:1"}}},
			},
		},
	}}
	r.Bundle.Addons[Loki]["3.6"] = append(r.Bundle.Addons[Loki]["3.6"], old)
	createAddon(t, c, Loki, true, "")
	updateAddon(t, c, Loki, func(a *platformv1.Addon) { a.Spec.Version = "3.6" })
	runReconcile(t, r, Loki)
	createPod(t, c, "monitoring", "old-agent-1", map[string]string{"app": "old-agent"})
	disable(t, c, Loki)
	runReconcile(t, r, Loki)
	if got := condition(t, c, Loki, "Ready"); got.Reason != "Pruning" {
		t.Fatalf("ready %+v", got)
	}
}

func TestAnAddonWithoutVersionsAppliesDespiteSpecVersion(t *testing.T) {
	r, c := newFixture(t)
	bundle := withVersions()
	bundle.Addons[Loki] = map[string][]*unstructured.Unstructured{"": testBundle.AddonObjects(Loki)}
	bundle.Spec.Addons = slices.DeleteFunc(bundle.Spec.Addons, func(a platformv1.ReleaseAddon) bool { return a.Name == Loki })
	r.Bundle = bundle
	createAddon(t, c, Loki, true, "")
	install(t, r, c)
	updateAddon(t, c, Loki, func(a *platformv1.Addon) { a.Spec.Version = "3.7" })
	if err := c.Delete(context.Background(), &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Namespace: "monitoring", Name: Loki}}); err != nil {
		t.Fatal(err)
	}
	install(t, r, c)
	if got := condition(t, c, Loki, "Ready"); got.Status != metav1.ConditionTrue {
		t.Errorf("ready %+v", got)
	}
	checkVersionCurrent(t, c, metav1.ConditionFalse, "UnknownVersion")
	checkVersions(t, c, "")
	updateAddon(t, c, Loki, func(a *platformv1.Addon) { a.Spec.Version = "" })
	runReconcile(t, r, Loki)
	if hasCondition(t, c, Loki, ConditionVersionCurrent) {
		t.Error("an addon without versions has a version condition")
	}
}

func TestACorrectedSpecVersionDropsUnknownVersionWhileNothingIsApplied(t *testing.T) {
	r, c := versionedFixture(t, "3.7")
	createAddon(t, c, Loki, true, "")
	install(t, r, c)
	updateAddon(t, c, Loki, func(a *platformv1.Addon) { a.Spec.Version = "9.9" })
	runReconcile(t, r, Loki)
	setClusterVersion(t, c, "v0.0.0-other")
	runReconcile(t, r, Loki)
	checkVersionCurrent(t, c, metav1.ConditionFalse, "UnknownVersion")
	updateAddon(t, c, Loki, func(a *platformv1.Addon) { a.Spec.Version = "" })
	runReconcile(t, r, Loki)
	if got := condition(t, c, Loki, "Ready"); got.Reason != "WaitingForCluster" {
		t.Fatalf("ready %+v", got)
	}
	if hasCondition(t, c, Loki, ConditionVersionCurrent) {
		t.Errorf("stale %+v", condition(t, c, Loki, ConditionVersionCurrent))
	}
}

// staleStatus is a cache that has not seen the last status write.
type staleStatus struct{ client.Client }

func (s staleStatus) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if err := s.Client.Get(ctx, key, obj, opts...); err != nil {
		return err
	}
	if addon, ok := obj.(*platformv1.Addon); ok {
		addon.Status = platformv1.AddonStatus{}
	}
	return nil
}

func TestStatusIsWrittenOverTheLiveObject(t *testing.T) {
	r, c := versionedFixture(t, "3.7")
	createAddon(t, c, Loki, true, "")
	setStatusVersion(t, c, Loki, "3.7")
	r.Client = staleStatus{c}
	runReconcile(t, r, Loki)
	checkVersions(t, c, "3.7", "3.7")
}

// writesBefore runs another writer just before the first status write.
type writesBefore struct {
	client.Client
	other func()
}

type writesBeforeStatus struct {
	client.SubResourceWriter
	owner *writesBefore
}

func (w *writesBefore) Status() client.SubResourceWriter {
	return writesBeforeStatus{SubResourceWriter: w.Client.Status(), owner: w}
}

func (w writesBeforeStatus) write() {
	if other := w.owner.other; other != nil {
		w.owner.other = nil
		other()
	}
}

func (w writesBeforeStatus) Update(ctx context.Context, obj client.Object, opts ...client.SubResourceUpdateOption) error {
	w.write()
	return w.SubResourceWriter.Update(ctx, obj, opts...)
}

func (w writesBeforeStatus) Apply(ctx context.Context, config runtime.ApplyConfiguration, opts ...client.SubResourceApplyOption) error {
	w.write()
	return w.SubResourceWriter.Apply(ctx, config, opts...)
}

func TestStatusKeepsTheConditionsOfOtherWriters(t *testing.T) {
	r, c := newFixture(t)
	createAddon(t, c, Loki, true, "")
	runtimeReady := func(status metav1.ConditionStatus) {
		condition := metav1.Condition{Type: "RuntimeReady", Status: status, Reason: "Test", LastTransitionTime: metav1.Now()}
		addon := &platformv1.Addon{
			TypeMeta:   metav1.TypeMeta{APIVersion: platformv1.GroupVersion.String(), Kind: "Addon"},
			ObjectMeta: metav1.ObjectMeta{Name: Loki},
			Status:     platformv1.AddonStatus{CommonStatus: commonv1.CommonStatus{Conditions: []metav1.Condition{condition}}},
		}
		if err := ssa.ApplyStatus(context.Background(), c, addon, "another-writer"); err != nil {
			t.Fatal(err)
		}
	}
	runtimeReady(metav1.ConditionTrue)
	runReconcile(t, r, Loki)
	r.Client = &writesBefore{Client: c, other: func() { runtimeReady(metav1.ConditionFalse) }}
	runReconcile(t, r, Loki)
	if got := condition(t, c, Loki, "RuntimeReady"); got.Status != metav1.ConditionFalse {
		t.Fatalf("the condition of another writer is %+v", got)
	}
	if got := condition(t, c, Loki, "Ready"); got.Reason != "Progressing" {
		t.Errorf("ready %+v", got)
	}
}

func TestAFailedPreflightKeepsTheInstalledVersion(t *testing.T) {
	r, c := enabledKataFixture(t)
	markWorkloadsReady(t, c, Kata)
	runReconcile(t, r, Kata)
	installedVersion := getAddon(t, c, Kata).Status.Version
	if installedVersion == "" {
		t.Fatal("kata has no installed version")
	}
	setHostKVM(t, c, "w1", false)
	runReconcile(t, r, Kata)
	if exists(c, &appsv1.DaemonSet{}, "kube-system", "kata-deploy") {
		t.Fatal("kata stayed")
	}
	if got := getAddon(t, c, Kata).Status.Version; got != installedVersion {
		t.Errorf("version %q, want %q", got, installedVersion)
	}
	if hasCondition(t, c, Kata, ConditionVersionCurrent) {
		t.Error("a removed addon has a version condition")
	}
}
