package addons

import (
	"context"
	"crypto/rand"
	"fmt"
	"slices"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/release"
)

// metrics-server and Prometheus feed autoscaling and billing, so monitoring is
// part of the platform: it is never pruned. It holds back nothing else.
func monitoringDefinition() Definition {
	return Definition{Name: Monitoring, Required: true, Prepare: prepareMonitoring, Complete: completeMonitoring, Done: monitoringDeployed}
}

// Grafana reads its password from a Secret that no version of the addon holds,
// so no roll replaces or prunes it.
func prepareMonitoring(ctx context.Context, c client.Client) error {
	if err := EnsureMonitoringNamespace(ctx, c); err != nil {
		return err
	}
	return EnsureGrafanaAdmin(ctx, c, rand.Reader)
}

// completeMonitoring refuses a version without Prometheus or Alertmanager, as a
// moved chart or a missing part file gives. The release of the kind cluster
// installs metrics-server alone, in the one part that has the name of the addon.
func completeMonitoring(version platformv1.ReleaseAddonVersion, objects []*unstructured.Unstructured) error {
	if len(version.Parts) == 1 && version.Parts[0].Name == Monitoring {
		return nil
	}
	for _, kind := range []string{release.KindPrometheus, release.KindAlertmanager} {
		if !slices.ContainsFunc(objects, func(obj *unstructured.Unstructured) bool { return obj.GetKind() == kind }) {
			return fmt.Errorf("version %s of addon %s renders no %s", version.Version, Monitoring, kind)
		}
	}
	return nil
}

// monitoringDeployed says that the StatefulSets of Prometheus and Alertmanager
// run the images of the applied objects and are ready. The Prometheus operator
// makes them, so they are not among the applied workloads.
func monitoringDeployed(ctx context.Context, c client.Reader, objects []*unstructured.Unstructured) (bool, string, error) {
	// The operator names a StatefulSet and its container after the kind.
	containers := map[string]string{release.KindPrometheus: "prometheus", release.KindAlertmanager: "alertmanager"}
	for _, obj := range objects {
		container, ok := containers[obj.GetKind()]
		if !ok {
			continue
		}
		image, _, _ := unstructured.NestedString(obj.Object, "spec", "image")
		var set appsv1.StatefulSet
		key := client.ObjectKey{Namespace: obj.GetNamespace(), Name: container + "-" + obj.GetName()}
		if err := c.Get(ctx, key, &set); err != nil {
			return false, "", fmt.Errorf("waiting for the StatefulSet %s of the %s: %w", key.Name, obj.GetKind(), err)
		}
		if !slices.ContainsFunc(set.Spec.Template.Spec.Containers, func(c corev1.Container) bool { return c.Name == container && c.Image == image }) {
			return false, fmt.Sprintf("waiting for %s to run %s", key.Name, image), nil
		}
		content, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&set)
		if err != nil {
			return false, "", err
		}
		live := &unstructured.Unstructured{Object: content}
		live.SetGroupVersionKind(appsv1.SchemeGroupVersion.WithKind("StatefulSet"))
		if readiness := release.DefaultGate(live); !readiness.Ready {
			return false, "waiting for " + readiness.Message, nil
		}
	}
	return true, "", nil
}
