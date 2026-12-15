package operator

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/cloudyfolks-io/bedrock/api/v1alpha1"
)

// The operator of this release is the old operator of the upgrade to the
// next release: it runs Preflight, Backup, Preload, the switch to the new
// operator and the cleanup of an abort before the switch, and its code
// cannot change after the tag (docs/upgrade.md, "Upgrade to the next
// release"). bedrock upgrade of the next release applies its own Release
// CRD before it creates the Release object, so this operator reads a
// Release with fields it does not know. These tests give it such a
// Release, with new images, a new component and a newer k0s.

const (
	futureK0s   = "v1.37.1+k0s.0"
	futureImage = "ghcr.io/cloudyfolks-io/future:v2@sha256:2222222222222222222222222222222222222222222222222222222222222222"
)

var crdGVK = schema.GroupVersionKind{Group: "apiextensions.k8s.io", Version: "v1", Kind: "CustomResourceDefinition"}

// applyFutureReleaseCRD adds fields of a future release to the Release
// CRD: a spec field, an object with unknown content, a field of a
// component and a status field.
func applyFutureReleaseCRD(t *testing.T, ctx context.Context, c client.Client) {
	t.Helper()
	crd := &unstructured.Unstructured{}
	crd.SetGroupVersionKind(crdGVK)
	if err := c.Get(ctx, client.ObjectKey{Name: "releases." + v1alpha1.GroupVersion.Group}, crd); err != nil {
		t.Fatal(err)
	}
	versions, _, err := unstructured.NestedSlice(crd.Object, "spec", "versions")
	if err != nil || len(versions) != 1 {
		t.Fatalf("release CRD versions %v: %v", versions, err)
	}
	version := versions[0].(map[string]any)
	properties := []string{"schema", "openAPIV3Schema", "properties"}
	set := func(value any, path ...string) {
		t.Helper()
		if err := unstructured.SetNestedField(version, value, append(slices.Clone(properties), path...)...); err != nil {
			t.Fatal(err)
		}
	}
	set(map[string]any{"type": "string"}, "spec", "properties", "futureField")
	set(map[string]any{"type": "object", "x-kubernetes-preserve-unknown-fields": true}, "spec", "properties", "rollout")
	set(map[string]any{"type": "string"}, "spec", "properties", "components", "items", "properties", "digest")
	set(map[string]any{"type": "string"}, "status", "properties", "futureStatus")
	versions[0] = version
	if err := unstructured.SetNestedSlice(crd.Object, versions, "spec", "versions"); err != nil {
		t.Fatal(err)
	}
	if err := c.Update(ctx, crd); err != nil {
		t.Fatal(err)
	}
}

// futureReleaseSpec is the spec of Release v2 of the next release: the spec of the test
// bundle with a newer k0s, a new image and component, and fields that this
// release does not know.
func futureReleaseSpec(t *testing.T) map[string]any {
	t.Helper()
	spec := flowBundle(t, "v2", newImage, []string{"v1"}).Spec
	spec.K0sVersion = futureK0s
	spec.Images = append(spec.Images, futureImage)
	spec.Components = append(spec.Components, v1alpha1.ReleaseComponent{Name: "future-product", Version: "1.0.0", Image: futureImage})
	raw, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&spec)
	if err != nil {
		t.Fatal(err)
	}
	raw["futureField"] = "set by the next release"
	raw["rollout"] = map[string]any{"hostPacing": "Manual", "soakSeconds": int64(300)}
	components := raw["components"].([]any)
	last := components[len(components)-1].(map[string]any)
	last["digest"] = "sha256:" + strings.Repeat("2", 64)
	return raw
}

// replaceWithFutureRelease deletes Release v2 of the world, applies the
// future Release CRD, and creates Release v2 of the next release. It
// retries until the API server keeps the new fields, because a CRD
// update reaches the schema of the API server a moment later.
func replaceWithFutureRelease(t *testing.T, w upgradeWorld) {
	t.Helper()
	target := &v1alpha1.Release{ObjectMeta: metav1.ObjectMeta{Name: "v2"}}
	if err := w.client.Delete(w.ctx, target); err != nil {
		t.Fatal(err)
	}
	applyFutureReleaseCRD(t, w.ctx, w.client)
	spec := futureReleaseSpec(t)
	deadline := time.Now().Add(30 * time.Second)
	for {
		object := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": v1alpha1.GroupVersion.String(), "kind": "Release",
			"metadata": map[string]any{"name": "v2", "labels": map[string]any{v1alpha1.LabelKind: "Release", v1alpha1.LabelName: "v2"}},
			"spec":     runtime.DeepCopyJSON(spec),
		}}
		err := w.client.Create(w.ctx, object)
		if err == nil && keepsFutureFields(t, w) {
			return
		}
		if err == nil {
			if err := w.client.Delete(w.ctx, object); err != nil {
				t.Fatal(err)
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("the API server does not keep the fields of the future Release: %v", err)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func readRelease(t *testing.T, w upgradeWorld, name string) *unstructured.Unstructured {
	t.Helper()
	object := &unstructured.Unstructured{}
	object.SetGroupVersionKind(v1alpha1.GroupVersion.WithKind("Release"))
	if err := w.client.Get(w.ctx, client.ObjectKey{Name: name}, object); err != nil {
		t.Fatal(err)
	}
	return object
}

func keepsFutureFields(t *testing.T, w upgradeWorld) bool {
	t.Helper()
	object := readRelease(t, w, "v2")
	field, _, _ := unstructured.NestedString(object.Object, "spec", "futureField")
	pacing, _, _ := unstructured.NestedString(object.Object, "spec", "rollout", "hostPacing")
	components, _, _ := unstructured.NestedSlice(object.Object, "spec", "components")
	digest := ""
	if len(components) > 0 {
		digest, _, _ = unstructured.NestedString(components[len(components)-1].(map[string]any), "digest")
	}
	return field != "" && pacing == "Manual" && digest != ""
}

func switched(t *testing.T, w upgradeWorld) func(v1alpha1.Cluster) bool {
	return func(v1alpha1.Cluster) bool {
		owner, _ := runningOperator(t, w)
		return owner == "new"
	}
}

func TestOldOperatorRunsItsPhasesWithAFutureRelease(t *testing.T) {
	w := newUpgradeWorld(t)
	replaceWithFutureRelease(t, w)

	end := runFlow(t, w, 0, switched(t, w), func(v1alpha1.Cluster) {})

	if want := []string{v1alpha1.PhasePreflight, v1alpha1.PhaseBackup, v1alpha1.PhasePreload}; !slices.Equal(end.phases, want) {
		t.Fatalf("phases %v, want %v", end.phases, want)
	}
	for _, phase := range end.phases {
		if !slices.Equal(end.owners[phase], []string{"old"}) {
			t.Fatalf("%s ran on %v, want the old operator only", phase, end.owners[phase])
		}
	}
	if got := operatorImage(t, w.ctx, w.client).Spec.Template.Spec.Containers[1].Image; got != newImage {
		t.Fatalf("operator image %s, want %s", got, newImage)
	}
	if end.cluster.Status.Upgrade == nil || end.cluster.Status.Upgrade.To != "v2" || len(end.cluster.Status.Backups) != 1 {
		t.Fatalf("status %+v upgrade %+v", end.cluster.Status, end.cluster.Status.Upgrade)
	}
	upgrades, err := listNodeUpgrades(w.ctx, w.client, "v2")
	if err != nil || len(upgrades) != 2 {
		t.Fatalf("node upgrades %d %v", len(upgrades), err)
	}
	for _, upgrade := range upgrades {
		if currentStep(upgrade, v1alpha1.StepPreload).State != v1alpha1.StepSucceeded {
			t.Fatalf("%s steps %+v", upgrade.Name, upgrade.Status.Steps)
		}
	}
	if !keepsFutureFields(t, w) {
		t.Fatalf("the old operator changed the future Release: %v", readRelease(t, w, "v2").Object)
	}
	var running v1alpha1.Release
	if err := w.client.Get(w.ctx, client.ObjectKey{Name: "v1"}, &running); err != nil {
		t.Fatal(err)
	}
	if ready := meta.FindStatusCondition(running.Status.Conditions, v1alpha1.ConditionReady); ready == nil || ready.Status != metav1.ConditionTrue {
		t.Fatalf("Release/v1 conditions %+v under the future CRD", running.Status.Conditions)
	}
}

func TestOldOperatorAbortsAFutureReleaseBeforeTheSwitch(t *testing.T) {
	for _, phase := range []string{v1alpha1.PhasePreflight, v1alpha1.PhaseBackup, v1alpha1.PhasePreload} {
		t.Run(phase, func(t *testing.T) {
			w := newUpgradeWorld(t)
			replaceWithFutureRelease(t, w)

			end := runFlow(t, w, 0, func(cluster v1alpha1.Cluster) bool {
				return aborted(cluster) || cluster.Status.Phase == v1alpha1.PhaseFailed || upgraded(cluster)
			}, abortIn(t, w, phase, false))

			if !aborted(end.cluster) {
				t.Fatalf("phases %v status %+v upgrade %+v", end.phases, end.cluster.Status, end.cluster.Status.Upgrade)
			}
			for _, ran := range end.phases {
				if ran != v1alpha1.PhaseIdle && !slices.Equal(end.owners[ran], []string{"old"}) {
					t.Fatalf("%s ran on %v, want the old operator only", ran, end.owners[ran])
				}
			}
			if end.cluster.Status.Version != "v1" || end.cluster.Spec.DesiredVersion != "v1" || end.cluster.Spec.Upgrade.Action != "" {
				t.Fatalf("spec %+v status %+v", end.cluster.Spec, end.cluster.Status)
			}
			if owner, _ := runningOperator(t, w); owner != "old" {
				t.Fatal("operator v1 must run after the abort")
			}
			if upgrades, err := listNodeUpgrades(w.ctx, w.client, "v2"); err != nil || len(upgrades) != 0 {
				t.Fatalf("node upgrades left: %d %v", len(upgrades), err)
			}
			if !keepsFutureFields(t, w) {
				t.Fatalf("the abort changed the future Release: %v", readRelease(t, w, "v2").Object)
			}
		})
	}
}
