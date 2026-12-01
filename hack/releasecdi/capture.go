// Package releasecdi captures the transient CDI objects used by fresh smoke fixtures.
package releasecdi

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic"

	"github.com/cloudyfolks-io/bedrock/api/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/compute"
	"github.com/cloudyfolks-io/bedrock/internal/images"
)

const (
	cdiGroup   = "cdi.kubevirt.io"
	cdi        = cdiGroup + "/v1beta1"
	maxRecords = 128
)

var bedrock = v1alpha1.GroupVersion.String()

type streamSpec struct {
	gvk                       schema.GroupVersionKind
	resource, namespace, name string
}

func resource(api, kind, plural, namespace, name string) streamSpec {
	return streamSpec{schema.FromAPIVersionAndKind(api, kind), plural, namespace, name}
}

func (s streamSpec) client(k dynamic.Interface) dynamic.ResourceInterface {
	r := k.Resource(s.gvk.GroupVersion().WithResource(s.resource))
	if s.namespace == "" {
		return r
	}
	return r.Namespace(s.namespace)
}

func (s streamSpec) matches(o *unstructured.Unstructured) bool {
	return o.GroupVersionKind() == s.gvk && o.GetNamespace() == s.namespace &&
		o.GetName() != "" && (s.name == "" || o.GetName() == s.name) &&
		o.GetUID() != "" && o.GetResourceVersion() != "" && o.GetResourceVersion() != "0"
}

// Record retains one native Kubernetes watch envelope and its list cursor.
type Record struct {
	ListResourceVersion string            `json:"listResourceVersion"`
	Event               metav1.WatchEvent `json:"event"`
}

// Evidence ties creation-time claim and source records to the Bedrock fixture.
// Keep serialized evidence under private custody through external signing.
// Native annotations can carry CDI clone tokens. Do not publish these records
// or put them in logs.
type Evidence struct {
	ClusterUID types.UID                  `json:"clusterUID"`
	Fixture    *unstructured.Unstructured `json:"fixture"`
	DataVolume Record                     `json:"dataVolume"`
	Claim      Record                     `json:"claim"`
	Source     Record                     `json:"source"`
}

// ExpectedSource is trusted input independent of the manifest and watch records.
// Set ImportReference (registry/repository@digest, with an optional tag)
// for a registry import, or set Clone for an image-backed VM.
type ExpectedSource struct {
	ImportReference string
	Clone           CloneSource
}

// CloneSource identifies the backing PVC or VolumeSnapshot in the source
// namespace. Name is the backing object's name, not the CDI DataSource name.
type CloneSource struct {
	Namespace, Kind, Name string
	UID                   types.UID
}

// Capture watches before creating one named registry-backed Bedrock Image,
// ClusterImage or image-backed VM. It retains each watch through the matching
// ADDED event. This proves source selection at creation, not completion.
// For clones, two reads verify the backing UID before opening watches and
// after observing the CDI source. They do not prove continuous availability.
// The caller supplies a client with fixed server and TLS settings, the expected
// kube-system UID, a fresh manifest and a deadline (capped here at 10 minutes).
// Run import and clone separately, once the imported image is ready for cloning.
// The caller owns cleanup. After a successful create, created is returned even
// if observation fails; only a non-nil Evidence is eligible for signing.
func Capture(ctx context.Context, k dynamic.Interface, clusterUID types.UID, fixture *unstructured.Unstructured, expected ExpectedSource) (created *unstructured.Unstructured, evidence *Evidence, err error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	if fixture == nil || fixture.GetAPIVersion() != bedrock || fixture.GetName() == "" ||
		fixture.GetGenerateName() != "" || fixture.GetUID() != "" || fixture.GetResourceVersion() != "" {
		return nil, nil, errors.New("expected a fresh named Bedrock fixture")
	}
	fixtureName, ns := fixture.GetName(), fixture.GetNamespace()
	var top, source, backing streamSpec
	var claimName, prefix, importPin, cloneGroup, cloneImage string
	switch fixture.GetKind() {
	case "Image", "ClusterImage":
		imageSpec, _, _ := unstructured.NestedMap(fixture.Object, "spec")
		var image v1alpha1.ImageSpec
		pin, pinErr := name.NewDigest(expected.ImportReference, name.StrictValidation)
		if pinErr != nil || expected.Clone != (CloneSource{}) {
			return nil, nil, errors.New("expected a trusted digest-pinned registry reference")
		}
		importPin = pin.Name()
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(imageSpec, &image); err != nil ||
			image.Source.Registry == nil || images.UsesCron(image) || !matchesDigest(image.Source.Registry.Image, importPin) {
			return nil, nil, errors.New("image fixture must use the expected one-time digest-pinned registry import")
		}
		if fixture.GetKind() == "ClusterImage" && ns == "" {
			top = resource(bedrock, "ClusterImage", "clusterimages", "", fixtureName)
			ns = images.CatalogNamespace
		} else if fixture.GetKind() == "Image" && ns != "" {
			top = resource(bedrock, "Image", "images", ns, fixtureName)
		} else {
			return nil, nil, errors.New("invalid image fixture scope")
		}
		claimName, prefix = images.ImportName(fixtureName), "volume-import-source-"
		source = resource(cdi, "VolumeImportSource", "volumeimportsources", ns, "")
	case "VirtualMachine":
		image, _, _ := unstructured.NestedString(fixture.Object, "spec", "image", "name")
		scope, _, _ := unstructured.NestedString(fixture.Object, "spec", "image", "scope")
		volume, _, _ := unstructured.NestedString(fixture.Object, "spec", "rootDisk", "volumeRef")
		if ns == "" || image == "" || volume != "" ||
			(scope != "" && scope != v1alpha1.ImageScopeProject && scope != v1alpha1.ImageScopeCluster) {
			return nil, nil, errors.New("expected a VM fixture with a new image-backed root claim")
		}
		cloneImage = image
		top = resource(bedrock, "VirtualMachine", "virtualmachines", ns, fixtureName)
		source = resource(cdi, "VolumeCloneSource", "volumeclonesources", ns, "")
		if scope != v1alpha1.ImageScopeProject {
			source.namespace = images.CatalogNamespace
		}
		if expected.ImportReference != "" || expected.Clone.Namespace != source.namespace || expected.Clone.UID == "" ||
			len(validation.IsDNS1123Subdomain(expected.Clone.Name)) != 0 {
			return nil, nil, errors.New("expected a trusted backing object and UID in the VM image namespace")
		}
		switch expected.Clone.Kind {
		case "VolumeSnapshot":
			cloneGroup = "snapshot.storage.k8s.io"
			backing = resource(cloneGroup+"/v1", expected.Clone.Kind, "volumesnapshots", expected.Clone.Namespace, expected.Clone.Name)
		case "PersistentVolumeClaim":
			backing = resource("v1", expected.Clone.Kind, "persistentvolumeclaims", expected.Clone.Namespace, expected.Clone.Name)
		default:
			return nil, nil, errors.New("expected backing kind VolumeSnapshot or PersistentVolumeClaim")
		}
		claimName, prefix = compute.RootClaimName(fixtureName), "volume-clone-source-"
	default:
		return nil, nil, errors.New("unsupported Bedrock fixture kind")
	}
	if err := checkCluster(ctx, k, clusterUID); err != nil {
		return nil, nil, err
	}
	if expected.Clone.UID != "" {
		if err := checkBacking(ctx, k, backing, expected.Clone.UID); err != nil {
			return nil, nil, err
		}
	}

	dv, err := start(ctx, k, resource(cdi, "DataVolume", "datavolumes", ns, claimName))
	if err != nil {
		return nil, nil, err
	}
	defer dv.watch.Stop()
	pvc, err := start(ctx, k, resource("v1", "PersistentVolumeClaim", "persistentvolumeclaims", ns, claimName))
	if err != nil {
		return nil, nil, err
	}
	defer pvc.watch.Stop()
	src, err := start(ctx, k, source)
	if err != nil {
		return nil, nil, err
	}
	defer src.watch.Stop()

	created, err = top.client(k).Create(ctx, fixture, metav1.CreateOptions{})
	if err != nil {
		return nil, nil, fmt.Errorf("create %s fixture: %w", top.gvk.Kind, err)
	}
	if !top.matches(created) || created.GetDeletionTimestamp() != nil {
		return created, nil, errors.New("Bedrock create response lacks fixture identity")
	}
	dvEvent, dvObj, err := dv.added(ctx, claimName)
	if err != nil {
		return created, nil, err
	}
	if !ownedBy(dvObj, created) {
		return created, nil, errors.New("DataVolume controller owner differs from created fixture")
	}
	sourceName := prefix + string(dvObj.GetUID())
	pvcEvent, claim, err := pvc.added(ctx, claimName)
	if err != nil {
		return created, nil, err
	}
	ref, _, _ := unstructured.NestedStringMap(claim.Object, "spec", "dataSourceRef")
	sourceNS := claim.GetAnnotations()[cdiGroup+"/dataSourceNamespace"]
	if sourceNS == "" {
		sourceNS = ns
	}
	if !ownedBy(claim, dvObj) || sourceNS != source.namespace || ref["namespace"] != "" ||
		ref["apiGroup"] != cdiGroup || ref["kind"] != source.gvk.Kind || ref["name"] != sourceName {
		return created, nil, errors.New("created PVC does not reference the expected CDI source and DataVolume")
	}
	srcEvent, sourceObj, err := src.added(ctx, sourceName)
	if err != nil {
		return created, nil, err
	}
	// CDI v1.66.1 uses this annotation in lieu of an owner reference across namespaces.
	// The UID is still pinned by the source name and the target PVC's reference.
	if source.namespace == ns {
		if !ownedBy(sourceObj, dvObj) {
			return created, nil, errors.New("CDI source controller owner differs from DataVolume")
		}
	} else if sourceObj.GetAnnotations()[cdiGroup+"/ownedByDataVolume"] != ns+"/"+claimName ||
		metav1.GetControllerOf(sourceObj) != nil {
		return created, nil, errors.New("cross-namespace CDI source owner differs from DataVolume")
	}
	if importPin != "" {
		image, _, _ := unstructured.NestedString(created.Object, "spec", "source", "registry", "image")
		if !matchesDigest(image, importPin) || !matchesRegistrySource(dvObj, importPin) || !matchesRegistrySource(sourceObj, importPin) {
			return created, nil, errors.New("CDI import chain differs from the trusted registry digest")
		}
	} else {
		dataSource, _, _ := unstructured.NestedStringMap(dvObj.Object, "spec", "sourceRef")
		if dataSource["kind"] != images.DataSourceGVK.Kind || dataSource["namespace"] != expected.Clone.Namespace ||
			dataSource["name"] != cloneImage {
			return created, nil, errors.New("CDI clone DataVolume does not reference the fixture image DataSource")
		}
		ref, _, _ := unstructured.NestedStringMap(sourceObj.Object, "spec", "source")
		group, hasGroup := ref["apiGroup"]
		if ref["name"] != expected.Clone.Name || ref["kind"] != expected.Clone.Kind || group != cloneGroup ||
			len(ref) > 3 || (len(ref) == 3 && !hasGroup) {
			return created, nil, errors.New("CDI clone backing object differs from trusted source")
		}
		if err := checkBacking(ctx, k, backing, expected.Clone.UID); err != nil {
			return created, nil, err
		}
	}
	if err := checkCluster(ctx, k, clusterUID); err != nil {
		return created, nil, err
	}
	return created, &Evidence{
		ClusterUID: clusterUID, Fixture: created.DeepCopy(), DataVolume: dvEvent, Claim: pvcEvent, Source: srcEvent,
	}, nil
}

func checkBacking(ctx context.Context, k dynamic.Interface, backing streamSpec, uid types.UID) error {
	obj, err := backing.client(k).Get(ctx, backing.name, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("read clone backing %s: %w", backing.gvk.Kind, err)
	}
	if !backing.matches(obj) || obj.GetUID() != uid || obj.GetDeletionTimestamp() != nil {
		return errors.New("clone backing object identity differs from trusted UID or is being deleted")
	}
	return nil
}

func matchesDigest(ref, expected string) bool {
	digest, err := name.NewDigest(ref, name.StrictValidation)
	return err == nil && digest.Name() == expected
}

func matchesRegistrySource(obj *unstructured.Unstructured, expected string) bool {
	source, _, _ := unstructured.NestedMap(obj.Object, "spec", "source")
	registry, _, _ := unstructured.NestedMap(source, "registry")
	url, _, _ := unstructured.NestedString(registry, "url")
	_, imageStream := registry["imageStream"]
	ref, docker := strings.CutPrefix(url, "docker://")
	return len(source) == 1 && !imageStream && docker && matchesDigest(ref, expected)
}

func checkCluster(ctx context.Context, k dynamic.Interface, uid types.UID) error {
	if uid == "" {
		return errors.New("missing pinned kube-system namespace UID")
	}
	s := resource("v1", "Namespace", "namespaces", "", "kube-system")
	obj, err := s.client(k).Get(ctx, s.name, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("read cluster identity: %w", err)
	}
	if !s.matches(obj) || obj.GetUID() != uid || obj.GetDeletionTimestamp() != nil {
		return errors.New("kube-system namespace UID differs from cluster pin")
	}
	return nil
}

func ownedBy(obj, owner *unstructured.Unstructured) bool {
	ref := metav1.GetControllerOf(obj)
	return ref != nil && ref.APIVersion == owner.GetAPIVersion() && ref.Kind == owner.GetKind() &&
		ref.Name == owner.GetName() && ref.UID == owner.GetUID()
}

type stream struct {
	spec       streamSpec
	rv         string
	priorNames map[string]bool
	watch      watch.Interface
}

func start(ctx context.Context, k dynamic.Interface, s streamSpec) (*stream, error) {
	client := s.client(k)
	var selector string
	if s.name != "" {
		selector = fields.OneTermEqualSelector("metadata.name", s.name).String()
	}
	list, err := client.List(ctx, metav1.ListOptions{FieldSelector: selector, Limit: maxRecords})
	if err != nil {
		return nil, fmt.Errorf("list %s: %w", s.gvk.Kind, err)
	}
	rv := list.GetResourceVersion()
	if list.GetAPIVersion() != s.gvk.GroupVersion().String() || list.GetKind() != s.gvk.Kind+"List" ||
		rv == "" || rv == "0" || list.GetContinue() != "" || len(list.Items) > maxRecords {
		return nil, fmt.Errorf("%s list lacks a complete baseline and resourceVersion", s.gvk.Kind)
	}
	priorNames := make(map[string]bool, len(list.Items))
	for i := range list.Items {
		obj := &list.Items[i]
		if !s.matches(obj) || s.name != "" || priorNames[obj.GetName()] {
			return nil, fmt.Errorf("%s baseline contains an existing fixture or invalid object", s.gvk.Kind)
		}
		priorNames[obj.GetName()] = true
	}
	w, err := client.Watch(ctx, metav1.ListOptions{FieldSelector: selector, ResourceVersion: rv})
	if err != nil {
		return nil, fmt.Errorf("open %s watch: %w", s.gvk.Kind, err)
	}
	return &stream{spec: s, rv: rv, priorNames: priorNames, watch: w}, nil
}

func (s *stream) added(ctx context.Context, name string) (Record, *unstructured.Unstructured, error) {
	if s.priorNames[name] {
		return Record{}, nil, fmt.Errorf("%s existed in watch baseline", s.spec.gvk.Kind)
	}
	for range maxRecords {
		select {
		case <-ctx.Done():
			return Record{}, nil, fmt.Errorf("await %s creation: %w", s.spec.gvk.Kind, ctx.Err())
		case event, open := <-s.watch.ResultChan():
			if !open || event.Type == watch.Error {
				return Record{}, nil, fmt.Errorf("%s watch interrupted before fixture creation was observed", s.spec.gvk.Kind)
			}
			obj, ok := event.Object.(*unstructured.Unstructured)
			if !ok || !s.spec.matches(obj) || obj.GetResourceVersion() == s.rv {
				return Record{}, nil, fmt.Errorf("%s watch event lacks native identity", s.spec.gvk.Kind)
			}
			switch event.Type {
			case watch.Added, watch.Modified, watch.Deleted:
			default:
				return Record{}, nil, fmt.Errorf("unexpected %s watch event type", s.spec.gvk.Kind)
			}
			if obj.GetName() != name {
				continue
			}
			if event.Type != watch.Added || obj.GetDeletionTimestamp() != nil {
				return Record{}, nil, fmt.Errorf("missing initial ADDED event for %s", s.spec.gvk.Kind)
			}
			result := metav1.WatchEvent{Type: string(event.Type)}
			result.Object.Object = obj.DeepCopy()
			return Record{ListResourceVersion: s.rv, Event: result}, obj, nil
		}
	}
	return Record{}, nil, fmt.Errorf("%s watch exceeded event limit", s.spec.gvk.Kind)
}
