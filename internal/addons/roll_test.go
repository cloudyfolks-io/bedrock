package addons

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
)

const nextRelease = "v10.0.0"

func upgradeBedrock(t *testing.T, r *Reconciler, c client.Client) {
	t.Helper()
	r.Bundle.Spec.Version = nextRelease
	setClusterVersion(t, c, nextRelease)
}

func addRunningHost(t *testing.T, c client.Client, name, release string) {
	t.Helper()
	addHost(t, c, name, platformv1.RoleWorkload, boolPtr(true), true)
	setHostRelease(t, c, name, release)
}

func setHostRelease(t *testing.T, c client.Client, name, release string) {
	t.Helper()
	ctx := context.Background()
	var host platformv1.Host
	if err := c.Get(ctx, client.ObjectKey{Name: name}, &host); err != nil {
		t.Fatal(err)
	}
	host.Status.AgentVersion, host.Status.K0sVersion = release, testBundle.Spec.K0sVersion
	if err := c.Status().Update(ctx, &host); err != nil {
		t.Fatal(err)
	}
}

func setMaintenance(t *testing.T, c client.Client, name string, wanted bool) {
	t.Helper()
	ctx := context.Background()
	var host platformv1.Host
	if err := c.Get(ctx, client.ObjectKey{Name: name}, &host); err != nil {
		t.Fatal(err)
	}
	host.Spec.Maintenance = wanted
	if err := c.Update(ctx, &host); err != nil {
		t.Fatal(err)
	}
}

func setStatus(t *testing.T, c client.Client, name string, change func(*platformv1.AddonStatus)) {
	t.Helper()
	addon := getAddon(t, c, name)
	change(&addon.Status)
	if err := c.Status().Update(context.Background(), &addon); err != nil {
		t.Fatal(err)
	}
}

func setSpecVersion(t *testing.T, c client.Client, name, version string) {
	t.Helper()
	updateAddon(t, c, name, func(a *platformv1.Addon) { a.Spec.Version = version })
}

// forget removes the marker of a version, so that a later apply shows.
func forget(t *testing.T, c client.Client, version string) {
	t.Helper()
	marker := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "monitoring", Name: "loki-" + version}}
	if err := c.Delete(context.Background(), marker); err != nil {
		t.Fatal(err)
	}
}

// installedOld installs 3.6 where 3.7 is listed too.
func installedOld(t *testing.T) (*Reconciler, client.Client) {
	t.Helper()
	r, c := versionedFixture(t, "3.6", "3.7")
	createAddon(t, c, Loki, true, "")
	setSpecVersion(t, c, Loki, "3.6")
	install(t, r, c)
	checkRoll(t, c, "3.6", "")
	return r, c
}

func checkRoll(t *testing.T, c client.Client, version, target string) {
	t.Helper()
	status := getAddon(t, c, Loki).Status
	if status.Version != version || status.TargetVersion != target || (status.RollStartedAt == nil) != (target == "") {
		t.Errorf("version %q target %q started %v, want %q and %q", status.Version, status.TargetVersion, status.RollStartedAt, version, target)
	}
}

func checkReady(t *testing.T, c client.Client, status metav1.ConditionStatus, reason string) {
	t.Helper()
	if got := condition(t, c, Loki, "Ready"); got.Status != status || got.Reason != reason {
		t.Errorf("Ready %+v, want %s %s", got, status, reason)
	}
}

func define(r *Reconciler, name string, change func(*Definition)) {
	defs := slices.Clone(r.definitions())
	for i := range defs {
		if defs[i].Name == name {
			change(&defs[i])
		}
	}
	r.Definitions = defs
}

func TestARollIsRecordedUntilItsVersionIsReady(t *testing.T) {
	r, c := versionedFixture(t, "3.7")
	createAddon(t, c, Loki, true, "")
	runReconcile(t, r, Loki)
	checkRoll(t, c, "", "3.7")
	if got := getAddon(t, c, Loki).Status.ReleaseVersion; got != r.Bundle.Spec.Version {
		t.Errorf("release version %q", got)
	}
	markWorkloadsReady(t, c, Loki)
	runReconcile(t, r, Loki)
	checkRoll(t, c, "3.7", "")
}

func TestARecordedRollResumesItsTarget(t *testing.T) {
	r, c := versionedFixture(t, "3.6", "3.7")
	createAddon(t, c, Loki, true, "")
	setSpecVersion(t, c, Loki, "3.6")
	setStatus(t, c, Loki, func(s *platformv1.AddonStatus) {
		s.Version, s.TargetVersion, s.ReleaseVersion = "3.6", "3.7", r.Bundle.Spec.Version
		s.RollStartedAt = &metav1.Time{Time: time.Now()}
	})
	runReconcile(t, r, Loki)
	if !installed(c, "3.7") || installed(c, "3.6") {
		t.Fatal("the target was not applied")
	}
	checkVersionCurrent(t, c, metav1.ConditionFalse, "ChangeInProgress")
	checkVersions(t, c, "3.6", "3.7")
}

func TestAVersionThatWasNeverReadyIsNotAFirstInstall(t *testing.T) {
	r, c := versionedFixture(t, "3.7")
	createAddon(t, c, Loki, true, "")
	runReconcile(t, r, Loki)
	forget(t, c, "3.7")
	upgradeBedrock(t, r, c)
	addRunningHost(t, c, "w1", "v9.9.9")
	runReconcile(t, r, Loki)
	if installed(c, "3.7") {
		t.Fatal("applied although a host does not run the release")
	}
	checkVersionCurrent(t, c, metav1.ConditionFalse, "WaitingForHosts")
}

func TestAFirstInstallHasNoGates(t *testing.T) {
	r, c := versionedFixture(t, "3.7")
	addRunningHost(t, c, "w1", "v0.0.1")
	setMaintenance(t, c, "w1", true)
	for _, name := range []string{Loki, Kata} {
		define(r, name, func(d *Definition) { d.Required, d.BlocksMaintenance = true, true })
	}
	define(r, Loki, func(d *Definition) {
		d.Start = func(context.Context, client.Reader) (bool, string, error) { return false, "sick", nil }
	})
	createAddon(t, c, Kata, true, "")
	setStatus(t, c, Kata, func(s *platformv1.AddonStatus) { s.RollStartedAt = &metav1.Time{Time: time.Now()} })
	createAddon(t, c, Loki, true, "")
	runReconcile(t, r, Loki)
	if !installed(c, "3.7") {
		t.Fatal("the first install waited")
	}
}

func TestAPatchRollWaitsForEveryHostAndAppliesNothingUntilThen(t *testing.T) {
	r, c := versionedFixture(t, "3.7")
	addRunningHost(t, c, "w1", r.Bundle.Spec.Version)
	createAddon(t, c, Loki, true, "")
	install(t, r, c)
	forget(t, c, "3.7")
	upgradeBedrock(t, r, c)
	result := runReconcile(t, r, Loki)
	if installed(c, "3.7") {
		t.Fatal("applied although a host does not run the release")
	}
	checkRoll(t, c, "3.7", "")
	checkVersionCurrent(t, c, metav1.ConditionFalse, "WaitingForHosts")
	// The workloads that run are still ready.
	checkReady(t, c, metav1.ConditionTrue, "Ready")
	if got := condition(t, c, Loki, ConditionVersionCurrent).Message; !strings.Contains(got, "w1") || !strings.Contains(got, "bedrock node remove") {
		t.Errorf("message %q", got)
	}
	if result.RequeueAfter != r.Interval {
		t.Errorf("requeue %v", result.RequeueAfter)
	}
	setHostRelease(t, c, "w1", nextRelease)
	runReconcile(t, r, Loki)
	if !installed(c, "3.7") {
		t.Fatal("the patch roll did not run")
	}
	runReconcile(t, r, Loki)
	checkRoll(t, c, "3.7", "")
	checkVersionCurrent(t, c, metav1.ConditionTrue, "Current")
}

func TestAHostInMaintenanceBlocksTheStartOfAChange(t *testing.T) {
	r, c := installedOld(t)
	addRunningHost(t, c, "w1", r.Bundle.Spec.Version)
	setMaintenance(t, c, "w1", true)
	forget(t, c, "3.6")
	setSpecVersion(t, c, Loki, "3.7")
	runReconcile(t, r, Loki)
	if installed(c, "3.7") || !installed(c, "3.6") {
		t.Fatal("the installed version does not stay applied")
	}
	checkRoll(t, c, "3.6", "")
	checkVersionCurrent(t, c, metav1.ConditionFalse, "HostInMaintenance")
	setMaintenance(t, c, "w1", false)
	runReconcile(t, r, Loki)
	if !installed(c, "3.7") {
		t.Fatal("the change did not start")
	}
	// The workloads of both versions are the same, so the roll is over at once.
	checkRoll(t, c, "3.7", "")
}

func TestHealthGatesAChangeOfTheVersionAndNoPatchRoll(t *testing.T) {
	r, c := installedOld(t)
	define(r, Loki, func(d *Definition) {
		d.Start = func(context.Context, client.Reader) (bool, string, error) { return false, "sick", nil }
	})
	setSpecVersion(t, c, Loki, "3.7")
	runReconcile(t, r, Loki)
	if installed(c, "3.7") {
		t.Fatal("changed the version of a sick addon")
	}
	checkVersionCurrent(t, c, metav1.ConditionFalse, "WaitingForHealth")
	forget(t, c, "3.6")
	upgradeBedrock(t, r, c)
	runReconcile(t, r, Loki)
	if !installed(c, "3.6") || installed(c, "3.7") {
		t.Fatal("the patch roll of the installed version did not run")
	}
	checkRoll(t, c, "3.6", "")
	if got := getAddon(t, c, Loki).Status.ReleaseVersion; got != nextRelease {
		t.Errorf("release version %q", got)
	}
}

func TestRequiredAddonsThatBlockMaintenanceRollOneAtATime(t *testing.T) {
	r, c := installedOld(t)
	for _, name := range []string{Loki, Kata} {
		define(r, name, func(d *Definition) { d.Required, d.BlocksMaintenance = true, true })
	}
	createAddon(t, c, Kata, true, "")
	setStatus(t, c, Kata, func(s *platformv1.AddonStatus) { s.RollStartedAt = &metav1.Time{Time: time.Now()} })
	setSpecVersion(t, c, Loki, "3.7")
	runReconcile(t, r, Loki)
	if installed(c, "3.7") {
		t.Fatal("two required addons roll")
	}
	checkVersionCurrent(t, c, metav1.ConditionFalse, "WaitingForAddon")
	setStatus(t, c, Kata, func(s *platformv1.AddonStatus) { s.RollStartedAt = &metav1.Time{Time: time.Now().Add(-StallAfter)} })
	runReconcile(t, r, Loki)
	if !installed(c, "3.7") {
		t.Fatal("a stalled addon holds back another")
	}
}

func TestARollThatTakesAnHourIsStalled(t *testing.T) {
	r, c := versionedFixture(t, "3.7")
	createAddon(t, c, Loki, true, "")
	runReconcile(t, r, Loki)
	setStatus(t, c, Loki, func(s *platformv1.AddonStatus) { s.RollStartedAt = &metav1.Time{Time: time.Now().Add(-StallAfter)} })
	runReconcile(t, r, Loki)
	checkVersionCurrent(t, c, metav1.ConditionFalse, "Stalled")
	checkRoll(t, c, "", "3.7")
}

func TestARefusedVersionKeepsTheInstalledOne(t *testing.T) {
	r, c := versionedFixture(t, "3.5", "3.6", "3.7")
	createAddon(t, c, Loki, true, "")
	setSpecVersion(t, c, Loki, "3.5")
	install(t, r, c)
	for _, tc := range []struct{ wanted, reason string }{{"3.7", "SkippedVersion"}, {"3.4", "UnknownVersion"}} {
		forget(t, c, "3.5")
		setSpecVersion(t, c, Loki, tc.wanted)
		runReconcile(t, r, Loki)
		if !installed(c, "3.5") || installed(c, "3.7") {
			t.Fatalf("%s: the installed version does not stay applied", tc.wanted)
		}
		checkVersionCurrent(t, c, metav1.ConditionFalse, tc.reason)
		checkVersions(t, c, "3.5", "3.5", "3.6")
	}
	setSpecVersion(t, c, Loki, "3.6")
	install(t, r, c)
	setSpecVersion(t, c, Loki, "3.5")
	runReconcile(t, r, Loki)
	checkVersionCurrent(t, c, metav1.ConditionFalse, "Downgrade")
	checkRoll(t, c, "3.6", "")
}

func TestDoneHoldsTheRollAfterTheWorkloadsAreReady(t *testing.T) {
	r, c := versionedFixture(t, "3.7")
	done := false
	define(r, Loki, func(d *Definition) {
		d.Done = func(_ context.Context, _ client.Reader, objects []*unstructured.Unstructured) (bool, string, error) {
			return done && len(objects) > 0, "the daemons still move", nil
		}
	})
	createAddon(t, c, Loki, true, "")
	install(t, r, c)
	checkRoll(t, c, "", "3.7")
	checkReady(t, c, metav1.ConditionFalse, "Progressing")
	done = true
	runReconcile(t, r, Loki)
	checkRoll(t, c, "3.7", "")
	checkReady(t, c, metav1.ConditionTrue, "Ready")
}

func TestDisableDuringARollClearsIt(t *testing.T) {
	r, c := installedOld(t)
	setSpecVersion(t, c, Loki, "3.7")
	runReconcile(t, r, Loki)
	disable(t, c, Loki)
	runReconcile(t, r, Loki)
	checkRoll(t, c, "", "")
	if got := getAddon(t, c, Loki).Status.ReleaseVersion; got != "" {
		t.Errorf("release version %q", got)
	}
}

func TestCRDsAreEstablishedBeforeTheOtherObjectsAndStayAfterTheirVersion(t *testing.T) {
	r, c := versionedFixture(t, "3.6", "3.7")
	ctx := context.Background()
	gauge := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "roll.example.com/v1", "kind": "Gauge", "metadata": map[string]any{"namespace": "monitoring", "name": "one"}}}
	crd := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apiextensions.k8s.io/v1", "kind": "CustomResourceDefinition",
		"metadata": map[string]any{"name": "gauges.roll.example.com"},
		"spec": map[string]any{
			"group": "roll.example.com", "scope": "Namespaced",
			"names":    map[string]any{"plural": "gauges", "singular": "gauge", "kind": "Gauge", "listKind": "GaugeList"},
			"versions": []any{map[string]any{"name": "v1", "served": true, "storage": true, "schema": map[string]any{"openAPIV3Schema": map[string]any{"type": "object"}}}},
		},
	}}
	// The object comes first, so only the order of the apply saves it.
	r.Bundle.Addons[Loki]["3.6"] = append([]*unstructured.Unstructured{gauge}, append(r.Bundle.Addons[Loki]["3.6"], crd)...)
	t.Cleanup(func() {
		_ = c.Delete(context.Background(), &apiextensionsv1.CustomResourceDefinition{ObjectMeta: metav1.ObjectMeta{Name: crd.GetName()}})
	})
	createAddon(t, c, Loki, true, "")
	setSpecVersion(t, c, Loki, "3.6")
	deadline := time.Now().Add(20 * time.Second)
	for {
		runReconcile(t, r, Loki)
		if exists(c, gauge.DeepCopy(), "monitoring", "one") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("ready %+v", condition(t, c, Loki, "Ready"))
		}
		time.Sleep(200 * time.Millisecond)
	}
	markWorkloadsReady(t, c, Loki)
	runReconcile(t, r, Loki)
	setSpecVersion(t, c, Loki, "3.7")
	runReconcile(t, r, Loki)
	if exists(c, gauge.DeepCopy(), "monitoring", "one") {
		t.Error("the removed object stayed")
	}
	if err := c.Get(ctx, client.ObjectKey{Name: crd.GetName()}, &apiextensionsv1.CustomResourceDefinition{}); err != nil {
		t.Errorf("the CRD went: %v", err)
	}
	var statefulSet appsv1.StatefulSet
	if err := c.Get(ctx, client.ObjectKey{Namespace: "monitoring", Name: Loki}, &statefulSet); err != nil {
		t.Fatal(err)
	}
}

func ageRoll(t *testing.T, c client.Client) {
	t.Helper()
	setStatus(t, c, Loki, func(s *platformv1.AddonStatus) { s.RollStartedAt = &metav1.Time{Time: time.Now().Add(-48 * time.Hour)} })
}

// stuckPatchRoll has 3.6 installed, a new release whose patch of 3.6 never
// becomes ready, and spec.version 3.7.
func stuckPatchRoll(t *testing.T) (*Reconciler, client.Client) {
	t.Helper()
	r, c := installedOld(t)
	define(r, Loki, func(d *Definition) {
		d.Done = func(_ context.Context, _ client.Reader, _ []*unstructured.Unstructured) (bool, string, error) {
			return installed(c, "3.7"), "not ready", nil
		}
	})
	upgradeBedrock(t, r, c)
	setSpecVersion(t, c, Loki, "3.7")
	runReconcile(t, r, Loki)
	checkRoll(t, c, "3.6", "3.6")
	checkVersionCurrent(t, c, metav1.ConditionFalse, "ChangeInProgress")
	ageRoll(t, c)
	return r, c
}

func TestTheChangeReplacesAStalledPatchRoll(t *testing.T) {
	r, c := stuckPatchRoll(t)
	healthy := false
	define(r, Loki, func(d *Definition) {
		d.Start = func(context.Context, client.Reader) (bool, string, error) { return healthy, "sick", nil }
	})
	forget(t, c, "3.6")
	runReconcile(t, r, Loki)
	if installed(c, "3.7") || !installed(c, "3.6") {
		t.Fatal("the health gate does not hold the change on the installed version")
	}
	checkVersionCurrent(t, c, metav1.ConditionFalse, "WaitingForHealth")
	checkVersions(t, c, "3.6", "3.6", "3.7")
	healthy = true
	runReconcile(t, r, Loki)
	if !installed(c, "3.7") {
		t.Fatal("the change did not replace the stalled patch roll")
	}
}

func TestANewerReleaseRestartsAStalledPatchRollBeforeTheChange(t *testing.T) {
	r, c := stuckPatchRoll(t)
	r.Bundle.Spec.Version = "v11.0.0"
	setClusterVersion(t, c, "v11.0.0")
	runReconcile(t, r, Loki)
	if installed(c, "3.7") {
		t.Fatal("the change went before the patch roll of the newer release")
	}
	checkRoll(t, c, "3.6", "3.6")
	checkVersionCurrent(t, c, metav1.ConditionFalse, "ChangeInProgress")
}

func TestAStalledRollAnswersAnEditOfSpecVersion(t *testing.T) {
	r, c := installedOld(t)
	define(r, Loki, func(d *Definition) {
		d.Done = func(context.Context, client.Reader, []*unstructured.Unstructured) (bool, string, error) {
			return false, "not ready", nil
		}
	})
	setSpecVersion(t, c, Loki, "3.7")
	runReconcile(t, r, Loki)
	ageRoll(t, c)
	setSpecVersion(t, c, Loki, "3.6")
	runReconcile(t, r, Loki)
	checkVersionCurrent(t, c, metav1.ConditionFalse, "Stalled")
	got := condition(t, c, Loki, ConditionVersionCurrent).Message
	for _, want := range []string{"a newer Bedrock release repairs", "has to finish before version 3.6"} {
		if !strings.Contains(got, want) {
			t.Errorf("message %q lacks %q", got, want)
		}
	}
}

func TestARollTargetThatTheReleaseLacksIsNotCalledInstalled(t *testing.T) {
	r, c := versionedFixture(t, "3.7")
	createAddon(t, c, Loki, true, "")
	runReconcile(t, r, Loki)
	r.Bundle = withVersions("3.8")
	upgradeBedrock(t, r, c)
	runReconcile(t, r, Loki)
	checkVersionCurrent(t, c, metav1.ConditionFalse, "VersionNotInRelease")
	got := condition(t, c, Loki, ConditionVersionCurrent).Message
	if strings.Contains(got, "installed") || !strings.Contains(got, "roll to version 3.7 has not finished") || !strings.Contains(got, "off and on") {
		t.Errorf("message %q", got)
	}
}

// The maintenance is asked for after the gate read the Hosts and before the
// roll is recorded.
func TestAMaintenanceAskedForWhileARollStartsStopsIt(t *testing.T) {
	for name, start := range map[string]func(*testing.T, *Reconciler, client.Client){
		"change": func(t *testing.T, _ *Reconciler, c client.Client) { setSpecVersion(t, c, Loki, "3.7") },
		"patch": func(t *testing.T, r *Reconciler, c client.Client) {
			upgradeBedrock(t, r, c)
			setHostRelease(t, c, "w1", nextRelease)
		},
	} {
		t.Run(name, func(t *testing.T) {
			r, c := installedOld(t)
			addRunningHost(t, c, "w1", r.Bundle.Spec.Version)
			before := getAddon(t, c, Loki).Status
			forget(t, c, "3.6")
			start(t, r, c)
			r.Client = &writesBefore{Client: c, other: func() { setMaintenance(t, c, "w1", true) }}
			runReconcile(t, r, Loki)
			if installed(c, "3.6") || installed(c, "3.7") {
				t.Fatal("applied although a maintenance was asked for")
			}
			checkRoll(t, c, "3.6", "")
			checkVersionCurrent(t, c, metav1.ConditionFalse, "HostInMaintenance")
			if got := getAddon(t, c, Loki).Status.ReleaseVersion; got != before.ReleaseVersion {
				t.Errorf("release version %q, want %q", got, before.ReleaseVersion)
			}
		})
	}
}
