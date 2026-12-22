package operator

import (
	"context"
	"fmt"
	"slices"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	bedrockapi "github.com/cloudyfolks-io/bedrock/api"
	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/database"
	"github.com/cloudyfolks-io/bedrock/internal/release"
)

const (
	oldImagesInterval = 5 * time.Minute
	oldImagesPage     = 500
)

// podMakers are the kinds of Kubernetes itself that name images. Custom
// resources are read from the CRDs of the cluster.
var podMakers = []schema.GroupVersionKind{
	{Version: "v1", Kind: "Pod"},
	{Version: "v1", Kind: "PodTemplate"},
	{Version: "v1", Kind: "ReplicationController"},
	{Version: "v1", Kind: "ConfigMap"},
	{Group: "apps", Version: "v1", Kind: "Deployment"},
	{Group: "apps", Version: "v1", Kind: "StatefulSet"},
	{Group: "apps", Version: "v1", Kind: "DaemonSet"},
	{Group: "apps", Version: "v1", Kind: "ReplicaSet"},
	{Group: "apps", Version: "v1", Kind: "ControllerRevision"},
	{Group: "batch", Version: "v1", Kind: "Job"},
	{Group: "batch", Version: "v1", Kind: "CronJob"},
}

// autopilotGroup holds the plans of k0s updates. They name no image, and the
// operator does not read them.
const autopilotGroup = "autopilot.k0sproject.io"

var crdKind = schema.GroupVersionKind{Group: "apiextensions.k8s.io", Version: "v1", Kind: "CustomResourceDefinition"}

// OldImages works out which images of older releases the cluster can still
// need, and publishes the answer in status.oldImages of the Cluster. The
// agents remove the others. A kind that it cannot read keeps every image.
type OldImages struct {
	Client client.Client
	Reader client.Reader
	Bundle release.Bundle
	Now    func() time.Time
}

func (o *OldImages) Start(ctx context.Context) error {
	ticker := time.NewTicker(oldImagesInterval)
	defer ticker.Stop()
	for {
		if err := o.Run(ctx); err != nil && ctx.Err() == nil {
			ctrl.LoggerFrom(ctx).Error(err, "old images")
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

func (o *OldImages) Run(ctx context.Context) error {
	var cluster platformv1.Cluster
	if err := o.Reader.Get(ctx, client.ObjectKey{Name: platformv1.ClusterName}, &cluster); err != nil {
		return client.IgnoreNotFound(err)
	}
	if !release.Settled(cluster, o.Bundle.Spec.Version) {
		return nil
	}
	var hosts platformv1.HostList
	if err := o.Reader.List(ctx, &hosts); err != nil {
		return err
	}
	answer := o.answer(ctx, hosts.Items)
	return writeClusterStatus(ctx, o.Client, func(s *platformv1.ClusterStatus) { s.OldImages = answer })
}

// answer is nil when no host holds an image of an older release.
func (o *OldImages) answer(ctx context.Context, hosts []platformv1.Host) *platformv1.OldImagesStatus {
	var candidates []string
	for _, host := range hosts {
		candidates = append(candidates, host.Status.OlderImages...)
	}
	if len(candidates) == 0 {
		return nil
	}
	answer := &platformv1.OldImagesStatus{Release: o.Bundle.Spec.Version, CheckedAt: metav1.NewTime(o.Now())}
	if reason := hostsNotReady(hosts, o.Bundle.Spec); reason != "" {
		answer.Message = reason
		return answer
	}
	uses := newImageUses(candidates)
	if err := o.read(ctx, uses); err != nil {
		answer.Message = err.Error()
		return answer
	}
	answer.Removable, answer.Kept = uses.answer()
	return answer
}

// hostsNotReady says why a host can still need what the cluster does not show.
func hostsNotReady(hosts []platformv1.Host, spec platformv1.ReleaseSpec) string {
	for _, host := range hosts {
		switch {
		case host.Spec.Maintenance || host.Status.Maintenance != nil:
			return fmt.Sprintf("no image is removed while host %s is in maintenance", host.Name)
		case host.Status.AgentVersion != spec.Version:
			return fmt.Sprintf("no image is removed while host %s does not run release %s", host.Name, spec.Version)
		case spec.K0sVersion != "" && host.Status.K0sVersion != spec.K0sVersion:
			return fmt.Sprintf("no image is removed while host %s does not run k0s %s", host.Name, spec.K0sVersion)
		}
	}
	return ""
}

func (o *OldImages) read(ctx context.Context, uses imageUses) error {
	platform := platformNamespaces(o.Bundle)
	for _, kind := range podMakers {
		err := o.each(ctx, kind, func(obj unstructured.Unstructured) {
			if !finished(obj) && !rollbackHistory(obj, platform) {
				uses.add(obj)
			}
		})
		if err != nil {
			return err
		}
	}
	var customs []schema.GroupVersionKind
	err := o.each(ctx, crdKind, func(crd unstructured.Unstructured) {
		if kind := servedKind(crd); kind.Group != autopilotGroup {
			customs = append(customs, kind)
		}
	})
	if err != nil {
		return err
	}
	for _, kind := range customs {
		err := o.each(ctx, kind, func(obj unstructured.Unstructured) {
			uses.add(withoutOwnAnswer(obj))
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func (o *OldImages) each(ctx context.Context, kind schema.GroupVersionKind, visit func(unstructured.Unstructured)) error {
	next := ""
	for {
		var list unstructured.UnstructuredList
		list.SetGroupVersionKind(kind.GroupVersion().WithKind(kind.Kind + "List"))
		if err := o.Reader.List(ctx, &list, client.Limit(oldImagesPage), client.Continue(next)); err != nil {
			return fmt.Errorf("no image is removed while the %s objects of %s cannot be read: %w", kind.Kind, kind.GroupVersion(), err)
		}
		for _, item := range list.Items {
			item.SetGroupVersionKind(kind)
			item.SetManagedFields(nil)
			visit(item)
		}
		if next = list.GetContinue(); next == "" {
			return nil
		}
	}
}

// servedKind is the kind of a CRD in its stored version, or else in a served
// one. A CRD that serves none gives no version, and its list fails.
func servedKind(crd unstructured.Unstructured) schema.GroupVersionKind {
	group, _, _ := unstructured.NestedString(crd.Object, "spec", "group")
	kind, _, _ := unstructured.NestedString(crd.Object, "spec", "names", "kind")
	versions, _, _ := unstructured.NestedSlice(crd.Object, "spec", "versions")
	out := schema.GroupVersionKind{Group: group, Kind: kind}
	for _, item := range versions {
		version, _ := item.(map[string]any)
		if served, _ := version["served"].(bool); !served {
			continue
		}
		name, _ := version["name"].(string)
		if storage, _ := version["storage"].(bool); storage || out.Version == "" {
			out.Version = name
		}
	}
	return out
}

// withoutOwnAnswer drops the status that lists the candidates themselves.
func withoutOwnAnswer(obj unstructured.Unstructured) unstructured.Unstructured {
	gvk := obj.GroupVersionKind()
	if bedrockapi.Serves(gvk.Group) && (gvk.Kind == "Cluster" || gvk.Kind == "Host") {
		unstructured.RemoveNestedField(obj.Object, "status")
	}
	return obj
}

// finished says that a Pod or a Job starts no container again.
func finished(obj unstructured.Unstructured) bool {
	switch obj.GetKind() {
	case "Pod":
		phase, _, _ := unstructured.NestedString(obj.Object, "status", "phase")
		return phase == "Succeeded" || phase == "Failed"
	case "Job":
		conditions, _, _ := unstructured.NestedSlice(obj.Object, "status", "conditions")
		return slices.ContainsFunc(conditions, func(item any) bool {
			condition, _ := item.(map[string]any)
			return (condition["type"] == "Complete" || condition["type"] == "Failed") && condition["status"] == "True"
		})
	}
	return false
}

// rollbackHistory says that an object only keeps an earlier template of a
// component. Bedrock does not roll its components back, so no pod comes from
// it. The history of the workloads of a project counts.
func rollbackHistory(obj unstructured.Unstructured, platform map[string]bool) bool {
	if !platform[obj.GetNamespace()] {
		return false
	}
	switch obj.GetKind() {
	case "ControllerRevision":
		return true
	case "ReplicaSet":
		replicas, found, _ := unstructured.NestedInt64(obj.Object, "spec", "replicas")
		return found && replicas == 0 && slices.ContainsFunc(obj.GetOwnerReferences(), func(owner metav1.OwnerReference) bool { return owner.Kind == "Deployment" })
	}
	return false
}

func platformNamespaces(bundle release.Bundle) map[string]bool {
	namespaces := map[string]bool{"kube-system": true, release.SystemNamespace: true, database.PlatformNamespace: true}
	for _, obj := range slices.Concat(releaseObjects(bundle), addonObjects(bundle)) {
		if obj.GetKind() == "Namespace" {
			namespaces[obj.GetName()] = true
		}
		if obj.GetNamespace() != "" {
			namespaces[obj.GetNamespace()] = true
		}
	}
	return namespaces
}

func addonObjects(bundle release.Bundle) []*unstructured.Unstructured {
	var objects []*unstructured.Unstructured
	for name := range bundle.Addons {
		objects = append(objects, bundle.AddonObjects(name)...)
	}
	return objects
}
