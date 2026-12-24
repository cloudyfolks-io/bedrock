package release

import (
	"context"
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/cloudyfolks-io/bedrock/internal/ssa"
)

type Applier struct {
	Client client.Client
}

func (a Applier) Apply(ctx context.Context, group Group) error {
	for _, obj := range group.Objects {
		if err := a.applyObject(ctx, obj); err != nil {
			return fmt.Errorf("apply %s %s/%s: %w", obj.GetKind(), obj.GetNamespace(), obj.GetName(), err)
		}
	}
	return nil
}

func (a Applier) applyObject(ctx context.Context, obj *unstructured.Unstructured) error {
	err := ssa.Apply(ctx, a.Client, obj, FieldManager)
	if !immutableJob(obj, err) {
		return err
	}
	if err := a.Client.Delete(ctx, obj, client.PropagationPolicy(metav1.DeletePropagationBackground)); err != nil && !errors.IsNotFound(err) {
		return err
	}
	return ssa.Apply(ctx, a.Client, obj, FieldManager)
}

func immutableJob(obj *unstructured.Unstructured, err error) bool {
	return err != nil && obj.GroupVersionKind().GroupKind() == (schema.GroupKind{Group: "batch", Kind: "Job"}) && errors.IsInvalid(err) && strings.Contains(err.Error(), "immutable")
}

func (a Applier) Prune(ctx context.Context, previous, current Inventory) error {
	kept := Inventory{}
	for ref := range current {
		kept[groupRef(ref)] = struct{}{}
	}
	for _, ref := range previous.sorted() {
		if _, keep := kept[groupRef(ref)]; keep || neverPrune(ref) {
			continue
		}
		obj := &unstructured.Unstructured{}
		obj.SetAPIVersion(ref.APIVersion)
		obj.SetKind(ref.Kind)
		obj.SetNamespace(ref.Namespace)
		obj.SetName(ref.Name)
		if err := a.Client.Delete(ctx, obj); err != nil && !errors.IsNotFound(err) && !meta.IsNoMatchError(err) {
			return fmt.Errorf("prune %s %s/%s: %w", ref.Kind, ref.Namespace, ref.Name, err)
		}
	}
	return nil
}

// groupRef drops the version, because an object that moves to another version of its group is the same live object.
func groupRef(ref ObjectRef) ObjectRef {
	ref.APIVersion = schema.FromAPIVersionAndKind(ref.APIVersion, ref.Kind).Group
	return ref
}

func neverPrune(ref ObjectRef) bool {
	// The deletion of the AAQ object uninstalls AAQ, which holds the quotas.
	aaq := ref.Kind == "AAQ" && groupRef(ref).APIVersion == "aaq.kubevirt.io"
	// The deletion of one of these objects deletes its StatefulSet, which holds
	// the metrics that billing reads.
	stack := (ref.Kind == KindPrometheus || ref.Kind == KindAlertmanager) && groupRef(ref).APIVersion == "monitoring.coreos.com"
	return aaq || stack || ref.Kind == "Namespace" || ref.Kind == "CustomResourceDefinition"
}
