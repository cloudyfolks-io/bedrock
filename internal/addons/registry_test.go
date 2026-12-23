package addons

import (
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
)

// The registry manifests hold no workload, so the add-on is ready only when
// the registry controller says that the ones it renders are.
func TestRegistryIsDoneOnlyWhenItsControllerSaysSo(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := platformv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	condition := func(status metav1.ConditionStatus, generation int64) []metav1.Condition {
		return []metav1.Condition{{Type: registryRuntime, Status: status, Reason: "Test", Message: "registry-gate 0/2 replicas", ObservedGeneration: generation}}
	}
	for name, test := range map[string]struct {
		conditions []metav1.Condition
		done       bool
	}{
		"no condition":           {nil, false},
		"a roll that is pending": {condition(metav1.ConditionFalse, 2), false},
		"an old generation":      {condition(metav1.ConditionTrue, 1), false},
		"ready":                  {condition(metav1.ConditionTrue, 2), true},
	} {
		addon := &platformv1.Addon{ObjectMeta: metav1.ObjectMeta{Name: Registry, Generation: 2}}
		addon.Status.Conditions = test.conditions
		def, _ := Lookup(Registry)
		done, message, err := def.Done(t.Context(), fake.NewClientBuilder().WithScheme(scheme).WithObjects(addon).Build(), nil)
		if err != nil || done != test.done || (!done && message == "") {
			t.Errorf("%s: done %t, message %q: %v", name, done, message, err)
		}
	}
}
