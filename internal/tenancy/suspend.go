package tenancy

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
)

// A workload without an owner has no controller of Bedrock that stops it. The
// annotations keep what it ran before the suspension.
const (
	suspendedReplicas    = "bedrock.cloudyfolks.io/suspended-replicas"
	suspendedRunStrategy = "bedrock.cloudyfolks.io/suspended-run-strategy"
	runStrategyHalted    = "Halted"
)

// runField is the field of a kind that says how much of it runs. A tenant
// writes Deployments. ReplicaSets and KubeVirt VMs lose their owner when the
// owner is deleted with the orphan policy.
type runField struct {
	kind       schema.GroupVersionKind
	field      string
	annotation string
	// stopped is the value that runs nothing, unset the meaning of no value.
	stopped, unset string
	parse          func(string) (any, error)
}

func replicasField(kind string) runField {
	return runField{
		kind: appsv1.SchemeGroupVersion.WithKind(kind), field: "replicas", annotation: suspendedReplicas, stopped: "0", unset: "1",
		parse: func(value string) (any, error) { return strconv.ParseInt(value, 10, 32) },
	}
}

var runFields = []runField{
	replicasField("Deployment"),
	replicasField("ReplicaSet"),
	{
		kind:  schema.GroupVersionKind{Group: "kubevirt.io", Version: "v1", Kind: "VirtualMachine"},
		field: "runStrategy", annotation: suspendedRunStrategy, stopped: runStrategyHalted,
		parse: func(value string) (any, error) { return value, nil },
	},
}

// ensureWorkloads stops the bare workloads of a suspended project and gives
// them back what they ran when it is resumed.
func (r *ProjectReconciler) ensureWorkloads(ctx context.Context, namespace string, suspended bool) error {
	failed := []error{}
	for _, field := range runFields {
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(field.kind.GroupVersion().WithKind(field.kind.Kind + "List"))
		if err := r.Reader.List(ctx, list, client.InNamespace(namespace)); err != nil {
			if !meta.IsNoMatchError(err) {
				failed = append(failed, err)
			}
			continue
		}
		for index := range list.Items {
			if err := r.ensureRunField(ctx, &list.Items[index], field, suspended); err != nil {
				failed = append(failed, fmt.Errorf("%s %s: %w", field.kind.Kind, list.Items[index].GetName(), err))
			}
		}
	}
	if suspended {
		failed = append(failed, r.deleteBarePods(ctx, namespace))
	}
	return errors.Join(failed...)
}

func (r *ProjectReconciler) ensureRunField(ctx context.Context, obj *unstructured.Unstructured, field runField, suspended bool) error {
	if len(obj.GetOwnerReferences()) > 0 {
		return nil
	}
	current := field.unset
	if value, found, err := unstructured.NestedFieldNoCopy(obj.Object, "spec", field.field); err != nil {
		return err
	} else if found {
		current = fmt.Sprint(value)
	}
	annotations := obj.GetAnnotations()
	kept, halted := annotations[field.annotation]
	base := obj.DeepCopy()
	switch {
	case suspended && current != field.stopped:
		if annotations == nil {
			annotations = map[string]string{}
		}
		annotations[field.annotation] = current
		if err := setRunField(obj, field, field.stopped); err != nil {
			return err
		}
	case !suspended && halted:
		delete(annotations, field.annotation)
		// A value that an administrator wrote in the meantime stays.
		if current == field.stopped {
			if err := setRunField(obj, field, kept); err != nil {
				return err
			}
		}
	default:
		return nil
	}
	obj.SetAnnotations(annotations)
	return r.Client.Patch(ctx, obj, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}), client.FieldOwner(iamv1.TenancyFieldManager))
}

func setRunField(obj *unstructured.Unstructured, field runField, value string) error {
	if value == "" {
		unstructured.RemoveNestedField(obj.Object, "spec", field.field)
		return nil
	}
	parsed, err := field.parse(value)
	if err != nil {
		return err
	}
	return unstructured.SetNestedField(obj.Object, parsed, "spec", field.field)
}

func (r *ProjectReconciler) deleteBarePods(ctx context.Context, namespace string) error {
	var pods corev1.PodList
	if err := r.Reader.List(ctx, &pods, client.InNamespace(namespace)); err != nil {
		return err
	}
	failed := []error{}
	for index := range pods.Items {
		pod := &pods.Items[index]
		if len(pod.OwnerReferences) == 0 && pod.DeletionTimestamp.IsZero() {
			failed = append(failed, client.IgnoreNotFound(r.Client.Delete(ctx, pod)))
		}
	}
	return errors.Join(failed...)
}

var bare = predicate.NewPredicateFuncs(func(obj client.Object) bool { return len(obj.GetOwnerReferences()) == 0 })

// projectOfWorkload maps a bare workload of a suspended project to the project.
func (r *ProjectReconciler) projectOfWorkload(ctx context.Context, obj client.Object) []reconcile.Request {
	var namespace corev1.Namespace
	if err := r.Client.Get(ctx, client.ObjectKey{Name: obj.GetNamespace()}, &namespace); err != nil || !commonv1.Suspended(&namespace) {
		return nil
	}
	return []reconcile.Request{{NamespacedName: client.ObjectKey{Name: namespace.Labels[commonv1.LabelProject]}}}
}
