package addons

import (
	"context"
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/release"
)

// virtualizationPart is one of the three operators of the addon and the
// resource that it reports its version on.
type virtualizationPart struct {
	operator client.ObjectKey
	// versionEnv of the operator Deployment names the version that it installs.
	versionEnv string
	resource   schema.GroupVersionKind
	key        client.ObjectKey
	// observed is the status field with the version that is installed.
	observed string
	healthy  release.Gate
}

func virtualizationParts() []virtualizationPart {
	return []virtualizationPart{
		{
			operator: client.ObjectKey{Namespace: "kubevirt", Name: "virt-operator"}, versionEnv: "KUBEVIRT_VERSION",
			resource: schema.GroupVersionKind{Group: "kubevirt.io", Version: "v1", Kind: "KubeVirt"}, key: client.ObjectKey{Namespace: "kubevirt", Name: "kubevirt"},
			observed: "observedKubeVirtVersion", healthy: release.ConditionGate("Available"),
		},
		{
			operator: client.ObjectKey{Namespace: "cdi", Name: "cdi-operator"}, versionEnv: "OPERATOR_VERSION",
			resource: schema.GroupVersionKind{Group: "cdi.kubevirt.io", Version: "v1beta1", Kind: "CDI"}, key: client.ObjectKey{Name: "cdi"},
			observed: "observedVersion", healthy: release.PhaseGate("Deployed"),
		},
		{
			operator: client.ObjectKey{Namespace: "aaq", Name: "aaq-operator"}, versionEnv: "OPERATOR_VERSION",
			resource: schema.GroupVersionKind{Group: "aaq.kubevirt.io", Version: "v1alpha1", Kind: "AAQ"}, key: client.ObjectKey{Name: "aaq"},
			observed: "observedVersion", healthy: release.PhaseGate("Deployed"),
		},
	}
}

func kubevirtDefinition() Definition {
	return Definition{Name: KubeVirt, Required: true, BlocksMaintenance: true, After: []string{Rook}, Start: virtualizationHealthy, Done: virtualizationDeployed}
}

// virtualizationHealthy is what a change of the KubeVirt version waits for.
func virtualizationHealthy(ctx context.Context, c client.Reader) (bool, string, error) {
	var cluster platformv1.Cluster
	if err := c.Get(ctx, client.ObjectKey{Name: platformv1.ClusterName}, &cluster); err != nil {
		return false, "", err
	}
	if !meta.IsStatusConditionTrue(cluster.Status.Conditions, platformv1.ConditionVirtualizationReady) {
		message := "waiting for VirtualizationReady"
		if condition := meta.FindStatusCondition(cluster.Status.Conditions, platformv1.ConditionVirtualizationReady); condition != nil {
			message += ": " + condition.Message
		}
		return false, message, nil
	}
	return NoOutdatedLaunchers(ctx, c)
}

// virtualizationDeployed says that KubeVirt, CDI and AAQ run the versions of
// the applied operators. A VM on an old launcher does not count.
func virtualizationDeployed(ctx context.Context, c client.Reader, objects []*unstructured.Unstructured) (bool, string, error) {
	for _, part := range virtualizationParts() {
		want, err := operatorEnv(objects, part.operator, part.versionEnv)
		if err != nil {
			return false, "", err
		}
		live := &unstructured.Unstructured{}
		live.SetGroupVersionKind(part.resource)
		if err := c.Get(ctx, part.key, live); err != nil {
			return false, "", fmt.Errorf("waiting for the %s object: %w", part.resource.Kind, err)
		}
		observed, _, _ := unstructured.NestedString(live.Object, "status", part.observed)
		if observed != want {
			return false, fmt.Sprintf("waiting for %s %s, it reports %q", part.resource.Kind, want, observed), nil
		}
		if readiness := part.healthy(live); !readiness.Ready {
			return false, "waiting for " + part.resource.Kind + ": " + readiness.Message, nil
		}
	}
	return true, "", nil
}

func operatorEnv(objects []*unstructured.Unstructured, operator client.ObjectKey, name string) (string, error) {
	for _, obj := range objects {
		if obj.GetKind() != "Deployment" || client.ObjectKeyFromObject(obj) != operator {
			continue
		}
		var deployment appsv1.Deployment
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(obj.Object, &deployment); err != nil {
			return "", err
		}
		for _, container := range deployment.Spec.Template.Spec.Containers {
			for _, env := range container.Env {
				if env.Name == name && env.Value != "" {
					return env.Value, nil
				}
			}
		}
	}
	return "", fmt.Errorf("the release has no Deployment %s with %s", operator, name)
}
