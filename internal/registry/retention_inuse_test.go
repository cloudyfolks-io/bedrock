package registry

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"maps"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
	registryv1 "github.com/cloudyfolks-io/bedrock/api/registry/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/registry/inventory"
	"github.com/cloudyfolks-io/bedrock/internal/testenv"
)

// workloadsNaming are one workload of every kind, each with a digest of its
// own.
func workloadsNaming(ns string) ([]client.Object, []string) {
	var digests []string
	image := func(letter string) string {
		digests = append(digests, digestOf(letter))
		return "registry.example.com/" + ns + "/images/app@" + digestOf(letter)
	}
	named := func(name string) metav1.ObjectMeta { return metav1.ObjectMeta{Namespace: ns, Name: name} }
	containers := func(image string) []corev1.Container { return []corev1.Container{{Name: "main", Image: image}} }
	labels := map[string]string{"app": "web"}
	return []client.Object{
		&corev1.Pod{ObjectMeta: named("pod"), Spec: corev1.PodSpec{InitContainers: []corev1.Container{{Name: "init", Image: image("1")}}, Containers: containers(image("2"))}},
		&appsv1.Deployment{ObjectMeta: named("web"), Spec: appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels}, Spec: corev1.PodSpec{Containers: containers(image("3"))}},
		}},
		&computev1.Container{ObjectMeta: named("app"), Spec: computev1.ContainerSpec{Image: image("4")}},
		&computev1.Image{ObjectMeta: named("disk"), Spec: computev1.ImageSpec{Source: computev1.ImageSource{
			Registry: &computev1.ImageRegistrySource{Image: "docker://" + image("5")},
		}}},
	}, digests
}

func expectUsed(t *testing.T, reconciler *RegistryReconciler, ns string, want []string) {
	t.Helper()
	used, err := reconciler.inUse(t.Context(), ns)
	if err != nil {
		t.Fatal(err)
	}
	got := slices.Sorted(maps.Keys(used))
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("in use %q, want %q", got, want)
	}
}

func TestAPIServerWorkloadsKeepWhatTheyNameByDigest(t *testing.T) {
	config := testenv.Start(t, testenv.Options{CRDPaths: testenv.CRDPaths()})
	api, err := client.New(config, client.Options{Scheme: testScheme(t)})
	if err != nil {
		t.Fatal(err)
	}
	objects, digests := workloadsNaming("inuse-acme")
	others, _ := workloadsNaming("inuse-other")
	create(t, api, namespace("inuse-acme", ""), namespace("inuse-other", ""))
	create(t, api, objects...)
	create(t, api, others[0])
	// Without KubeVirt there is no virtual machine.
	expectUsed(t, &RegistryReconciler{Client: api}, "inuse-acme", digests)
}

func TestRetentionReadsTheDisksOfVirtualMachines(t *testing.T) {
	vm := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "kubevirt.io/v1", "kind": "VirtualMachine",
		"metadata": map[string]any{"name": "vm", "namespace": "acme"},
		"spec": map[string]any{"template": map[string]any{"spec": map[string]any{"volumes": []any{
			map[string]any{"name": "root", "containerDisk": map[string]any{"image": "registry.example.com/acme/images/disk@" + digestOf("6")}},
			map[string]any{"name": "data", "emptyDisk": map[string]any{"capacity": "1Gi"}},
		}}}},
	}}
	expectUsed(t, &RegistryReconciler{Client: fakeCluster(t, nil, vm)}, "acme", []string{digestOf("6")})
}

func TestRetentionKeepsAnImageInUse(t *testing.T) {
	c, images := newCleanup(t, &registryv1.RegistryRetention{KeepLastN: number(1), Schedule: "off"})
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "acme", Name: "web"},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "registry.example.com/" + app + "@" + images["old"]}}},
	}
	if err := c.cluster.Create(t.Context(), pod); err != nil {
		t.Fatal(err)
	}
	status, _ := c.run()
	if plan := status.NextRetention; plan.Tags != 1 || plan.Manifests != 1 {
		t.Fatalf("plan %+v", plan)
	}
	c.change(func(r *registryv1.Registry) { r.Annotations = map[string]string{AnnotationRetention: "1"} })
	c.run()
	expectCalls(t, c.gate, app+" old", app+" "+images["loose"])
}

func TestRetentionRemovesNoManifestWhileItCannotListWorkloads(t *testing.T) {
	c, _ := newCleanup(t, &registryv1.RegistryRetention{KeepLastN: number(1), Schedule: "off"})
	c.run()
	broken := interceptor.NewClient(c.cluster.(client.WithWatch), interceptor.Funcs{
		List: func(ctx context.Context, under client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, ok := list.(*appsv1.DeploymentList); ok {
				return errors.New("no answer")
			}
			return under.List(ctx, list, opts...)
		},
	})
	c.reconciler.State = broken
	c.change(func(r *registryv1.Registry) { r.Annotations = map[string]string{AnnotationRetention: "1"} })
	status, condition := c.run()
	expectCalls(t, c.gate)
	if condition.Reason != reasonFailed || status.NextRetention.Request == "1" {
		t.Fatalf("condition %+v, plan %+v", condition, status.NextRetention)
	}
}

// Without the removal of manifests nothing needs to be known of workloads.
func TestRetentionOfTagsDoesNotListWorkloads(t *testing.T) {
	c, _ := newCleanup(t, &registryv1.RegistryRetention{KeepLastN: number(1), RetainUntagged: true, Schedule: "off"})
	c.reconciler.State = interceptor.NewClient(c.cluster.(client.WithWatch), interceptor.Funcs{
		List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
			return errors.New("no answer")
		},
	})
	c.run()
	c.change(func(r *registryv1.Registry) { r.Annotations = map[string]string{AnnotationRetention: "1"} })
	c.run()
	expectCalls(t, c.gate, app+" old")
}

func TestRetentionRemovesASignedImageWithItsSignature(t *testing.T) {
	seed := make([]byte, ed25519.SeedSize)
	jwks, err := trustOf(map[string][]byte{KeyCurrent: seed})
	if err != nil {
		t.Fatal(err)
	}
	object := registry("acme", "images", "reg-a")
	object.Spec.Retention = &registryv1.RegistryRetention{KeepLastN: number(1), Schedule: "off"}
	u := newUsage(t, append(platformOn(), object, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: Namespace, Name: KeysSecret}, Data: map[string][]byte{KeyCurrent: seed},
	})...)
	push := func(name string) string {
		return u.bucket.Image(app, u.bucket.Blob(app, "config of "+name), u.bucket.Blob(app, "layer of "+name))
	}
	old, signature := push("old"), push("signature")
	signatureTag := attachedTo(old, ".sig")
	u.bucket.Tag(app, "old", old)
	u.bucket.Tag(app, signatureTag, signature)
	u.bucket.Advance(48 * time.Hour)
	u.bucket.Tag(app, "new", push("new"))
	c := &cleanup{usage: u, gate: &fakeGate{t: t, bucket: u.bucket, jwks: jwks}, now: u.bucket.Now().Add(25 * time.Hour)}
	server := httptest.NewServer(c.gate)
	t.Cleanup(server.Close)
	u.reconciler.Gate = server.URL
	u.reconciler.Now = func() time.Time { return c.now }
	c.run()
	c.change(func(r *registryv1.Registry) { r.Annotations = map[string]string{AnnotationRetention: "1"} })
	status, _ := c.run()
	expectCalls(t, c.gate, app+" old", app+" "+old, app+" "+signatureTag, app+" "+signature)
	if last := status.LastRetention; last == nil || last.RemovedTags != 2 || last.RemovedManifests != 2 || last.Incomplete {
		t.Fatalf("last cleanup %+v", status.LastRetention)
	}
}

// Between two batches anything can change what stays. No image that stays may
// have lost its signature by then, and none that is gone leaves one behind.
func TestRetentionThatStopsKeepsEveryImageWithItsSignature(t *testing.T) {
	seed := make([]byte, ed25519.SeedSize)
	jwks, err := trustOf(map[string][]byte{KeyCurrent: seed})
	if err != nil {
		t.Fatal(err)
	}
	object := registry("acme", "images", "reg-a")
	object.Spec.Retention = &registryv1.RegistryRetention{KeepLastN: number(1), Schedule: "off"}
	u := newUsage(t, append(platformOn(), object, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: Namespace, Name: KeysSecret}, Data: map[string][]byte{KeyCurrent: seed},
	})...)
	push := func(name string) string {
		return u.bucket.Image(app, u.bucket.Blob(app, "config of "+name), u.bucket.Blob(app, "layer of "+name))
	}
	type signed struct{ tag, image, signature string }
	var images []signed
	for n := range 60 {
		tag := fmt.Sprintf("v%02d", n)
		image := signed{tag: tag, image: push(tag), signature: push("signature of " + tag)}
		u.bucket.Tag(app, tag, image.image)
		u.bucket.Tag(app, attachedTo(image.image, ".sig"), image.signature)
		images = append(images, image)
	}
	u.bucket.Advance(48 * time.Hour)
	u.bucket.Tag(app, "w-newest", push("newest"))
	c := &cleanup{usage: u, gate: &fakeGate{t: t, bucket: u.bucket, jwks: jwks}, now: u.bucket.Now().Add(25 * time.Hour)}
	server := httptest.NewServer(c.gate)
	t.Cleanup(server.Close)
	u.reconciler.Gate = server.URL
	u.reconciler.Now = func() time.Time { return c.now }
	c.run()
	// In the second batch, among the signed images.
	c.gate.after = func() {
		if len(c.gate.calls) == 61 {
			c.change(func(r *registryv1.Registry) { r.Spec.Retention.KeepLastN = number(100) })
		}
	}
	c.change(func(r *registryv1.Registry) { r.Annotations = map[string]string{AnnotationRetention: "1"} })
	c.run()

	there := func(key string) bool { return len(c.bucket.Keys(inventory.Repositories+app+"/_manifests/"+key)) == 1 }
	revision := func(digest string) bool {
		return there("revisions/" + strings.Replace(digest, ":", "/", 1) + "/link")
	}
	var removed, left int
	for _, image := range images {
		stays := revision(image.image)
		if stays {
			left++
		} else {
			removed++
		}
		if revision(image.signature) != stays || there("tags/"+attachedTo(image.image, ".sig")+"/current/link") != stays {
			t.Errorf("%s: the image stays %t, its signature %t, the tag of it %t", image.tag, stays, revision(image.signature), there("tags/"+attachedTo(image.image, ".sig")+"/current/link"))
		}
	}
	if removed == 0 || left == 0 {
		t.Fatalf("%d images removed and %d left: the cleanup did not stop halfway", removed, left)
	}
}
