package backup

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
)

const virtualMachineKind = "VirtualMachine"

type vmSnapshotMetadata struct {
	Name        string            `json:"name"`
	Namespace   string            `json:"namespace,omitempty"`
	Labels      map[string]string `json:"labels,omitempty"`
	Annotations map[string]string `json:"annotations,omitempty"`
}

type vmSnapshot struct {
	APIVersion string                       `json:"apiVersion"`
	Kind       string                       `json:"kind"`
	Metadata   vmSnapshotMetadata           `json:"metadata"`
	Spec       computev1.VirtualMachineSpec `json:"spec"`
}

var ownedKeys = []string{BackupVMLabel, ExcludeFromBackup}

func owned(entries map[string]string) map[string]string {
	kept := map[string]string{}
	for _, key := range ownedKeys {
		if value, found := entries[key]; found {
			kept[key] = value
		}
	}
	if len(kept) == 0 {
		return nil
	}
	return kept
}

func SnapshotOf(vm computev1.VirtualMachine) (string, error) {
	var body bytes.Buffer
	encoder := json.NewEncoder(&body)
	encoder.SetEscapeHTML(false)
	err := encoder.Encode(vmSnapshot{
		APIVersion: computev1.GroupVersion.String(),
		Kind:       virtualMachineKind,
		Metadata:   vmSnapshotMetadata{Name: vm.Name, Namespace: vm.Namespace, Labels: owned(vm.Labels), Annotations: owned(vm.Annotations)},
		Spec:       vm.Spec,
	})
	return strings.TrimSuffix(body.String(), "\n"), err
}

func SnapshotProblem(size int) *metav1.Condition {
	if size <= MaxSnapshotBytes {
		return nil
	}
	return &metav1.Condition{
		Type:    ConditionSpecCopied,
		Status:  metav1.ConditionFalse,
		Reason:  ReasonSpecTooLarge,
		Message: fmt.Sprintf("the VM spec is %d bytes and the limit is %d; backups go on without the copy, so they cannot restore a deleted VM", size, MaxSnapshotBytes),
	}
}

func VMFromSnapshot(raw, namespace, name string) (computev1.VirtualMachine, error) {
	var parsed vmSnapshot
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return computev1.VirtualMachine{}, fmt.Errorf("the VM snapshot is not valid JSON: %w", err)
	}
	if parsed.APIVersion != computev1.GroupVersion.String() || parsed.Kind != virtualMachineKind {
		return computev1.VirtualMachine{}, fmt.Errorf("the VM snapshot holds a %s of %s, not a %s of %s", parsed.Kind, parsed.APIVersion, virtualMachineKind, computev1.GroupVersion)
	}
	if parsed.Metadata.Name != name || parsed.Metadata.Namespace != namespace {
		return computev1.VirtualMachine{}, fmt.Errorf("the VM snapshot is for the VM %q in %q, not %q in %q", parsed.Metadata.Name, parsed.Metadata.Namespace, name, namespace)
	}
	return computev1.VirtualMachine{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Labels: owned(parsed.Metadata.Labels), Annotations: owned(parsed.Metadata.Annotations)},
		Spec:       parsed.Spec,
	}, nil
}

func WithSnapshot(obj *unstructured.Unstructured, snapshot string) *unstructured.Unstructured {
	return withAnnotation(obj, VMSnapshotAnnotation, snapshot)
}

func withAnnotation(obj *unstructured.Unstructured, key, value string) *unstructured.Unstructured {
	annotations := map[string]string{}
	maps.Copy(annotations, obj.GetAnnotations())
	annotations[key] = value
	annotated := obj.DeepCopy()
	annotated.SetAnnotations(annotations)
	return annotated
}
