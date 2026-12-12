package release

import (
	"io/fs"
	"os"
	"path"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
)

// operatorScaled are Deployments without spec.replicas in the manifest whose
// replicas the operator sets to more than one (internal/operator/dns.go).
var operatorScaled = map[string]bool{"kube-system/coredns": true}

// Every Deployment of the Bedrock manifests that runs more than one replica
// prefers one replica per host and has a PodDisruptionBudget that lets a
// drain, or the spread of the operator, evict one replica at a time.
func TestMultiReplicaDeploymentsSpreadOverHostsAndHaveBudgets(t *testing.T) {
	root := os.DirFS("../..")
	var objects []*unstructured.Unstructured
	err := fs.WalkDir(root, "manifests", func(dir string, entry fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case !entry.IsDir():
			return nil
		case dir == "manifests/00-crds" || dir == "manifests/legacy":
			return fs.SkipDir
		}
		loaded, err := loadObjects(root, dir, path.Base(dir))
		objects = append(objects, loaded...)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	var budgets []policyv1.PodDisruptionBudget
	for _, obj := range objects {
		if obj.GetKind() == "PodDisruptionBudget" {
			var budget policyv1.PodDisruptionBudget
			if err := runtime.DefaultUnstructuredConverter.FromUnstructured(obj.Object, &budget); err != nil {
				t.Fatal(err)
			}
			budgets = append(budgets, budget)
		}
	}
	checked := 0
	for _, obj := range objects {
		if obj.GetKind() != "Deployment" {
			continue
		}
		var deployment appsv1.Deployment
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(obj.Object, &deployment); err != nil {
			t.Fatal(err)
		}
		key := deployment.Namespace + "/" + deployment.Name
		multi := deployment.Spec.Replicas != nil && *deployment.Spec.Replicas > 1
		if !multi && !operatorScaled[key] {
			continue
		}
		checked++
		podLabels := labels.Set(deployment.Spec.Template.Labels)
		if !prefersOnePerHost(deployment.Spec.Template.Spec, podLabels) {
			t.Errorf("%s runs more than one replica without a hostname anti-affinity or spread constraint", key)
		}
		covered := false
		for _, budget := range budgets {
			selector, err := metav1.LabelSelectorAsSelector(budget.Spec.Selector)
			if err == nil && budget.Namespace == deployment.Namespace && selector.Matches(podLabels) && budget.Spec.MaxUnavailable != nil && budget.Spec.MaxUnavailable.IntValue() == 1 {
				covered = true
			}
		}
		if !covered {
			t.Errorf("%s runs more than one replica without a PodDisruptionBudget of maxUnavailable 1", key)
		}
	}
	if checked < 4 {
		t.Fatalf("checked %d Deployments: the walk missed the manifests", checked)
	}
}

func prefersOnePerHost(spec corev1.PodSpec, podLabels labels.Set) bool {
	for _, constraint := range spec.TopologySpreadConstraints {
		if selector, err := metav1.LabelSelectorAsSelector(constraint.LabelSelector); err == nil && constraint.TopologyKey == corev1.LabelHostname && selector.Matches(podLabels) {
			return true
		}
	}
	if spec.Affinity == nil || spec.Affinity.PodAntiAffinity == nil {
		return false
	}
	terms := spec.Affinity.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution
	for _, weighted := range spec.Affinity.PodAntiAffinity.PreferredDuringSchedulingIgnoredDuringExecution {
		terms = append(terms, weighted.PodAffinityTerm)
	}
	for _, term := range terms {
		if selector, err := metav1.LabelSelectorAsSelector(term.LabelSelector); err == nil && term.TopologyKey == corev1.LabelHostname && selector.Matches(podLabels) {
			return true
		}
	}
	return false
}
