package compute

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
	storagev1 "github.com/cloudyfolks-io/bedrock/api/storage/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/images"
)

const usePopulator = "cdi.kubevirt.io/storage.usePopulator"

// encryptionTypes makes a plain and two encrypted types on the same pools.
func encryptionTypes(t *testing.T, c client.Client) {
	t.Helper()
	encrypted := map[string]string{"pool": "bedrock-block", "encrypted": "true", "encryptionKMSID": "bedrock-platform"}
	for name, parameters := range map[string]map[string]string{"enc-open": {"pool": "bedrock-block"}, "enc-one": encrypted, "enc-two": encrypted} {
		if err := c.Get(context.Background(), client.ObjectKey{Name: name}, &storagev1.VolumeType{}); apierrors.IsNotFound(err) {
			ensureVolumeType(t, c, name, metav1.ConditionTrue)
			createTypeClass(t, c, name, parameters)
		}
	}
}

// copySource points the DataSource of the catalog image at a golden snapshot
// and returns the name of the claim that an encrypted disk copies.
func copySource(t *testing.T, c client.Client) string {
	t.Helper()
	ensureNamespace(t, c, images.CatalogNamespace)
	source := &unstructured.Unstructured{Object: map[string]any{
		"metadata": map[string]any{"namespace": images.CatalogNamespace, "name": "ubuntu-24-04"},
		"spec":     map[string]any{"source": map[string]any{"snapshot": map[string]any{"namespace": images.CatalogNamespace, "name": "ubuntu-24-04-golden"}}},
	}}
	source.SetGroupVersionKind(images.DataSourceGVK)
	if err := c.Create(context.Background(), source); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatal(err)
	}
	return images.CopySourceName("ubuntu-24-04-golden")
}

func createCopySource(t *testing.T, c client.Client, name string) {
	t.Helper()
	pvc := createPVC(t, c, images.CatalogNamespace, name, 3, "block")
	pvc.Labels = map[string]string{images.LabelCopySource: "true"}
	must(t, c.Update(context.Background(), pvc))
	t.Cleanup(func() {
		pvc.Finalizers = nil
		_ = c.Update(context.Background(), pvc)
		_ = c.Delete(context.Background(), pvc)
	})
}

func requireCopyOf(t *testing.T, c client.Client, ns, name, claim string) {
	t.Helper()
	dataVolume := requirePresent(t, c, dataVolumeGVK, ns, name)
	source, _, _ := unstructured.NestedStringMap(dataVolume.Object, "spec", "source", "pvc")
	if source["namespace"] != images.CatalogNamespace || source["name"] != claim {
		t.Fatalf("source %v, want the claim %s: %+v", source, claim, dataVolume.Object["spec"])
	}
	if _, found, _ := unstructured.NestedMap(dataVolume.Object, "spec", "sourceRef"); found {
		t.Fatal("CDI would pick the class of the temporary claim itself")
	}
	if got := dataVolume.GetAnnotations()[usePopulator]; got != "false" {
		t.Fatalf("usePopulator %q: only a copy of all bytes can change the encryption", got)
	}
}

func fromImage(volumeType string, sizeGi int32) func(*storagev1.Volume) {
	return func(v *storagev1.Volume) {
		v.Spec.Type, v.Spec.SizeGi = volumeType, sizeGi
		v.Spec.Source = &storagev1.VolumeDataSource{Image: &commonv1.ImageRef{Name: "ubuntu-24.04", Scope: commonv1.ImageScopeCluster}}
	}
}

func TestEncryptedVolumeFromAnImageCopiesTheSourceClaim(t *testing.T) {
	c, _ := startEnv(t)
	ns := uniqueNamespace(t, c)
	seedCatalog(t, c)
	encryptionTypes(t, c)
	claim := copySource(t, c)

	newVolume(t, c, ns, "early", fromImage("enc-one", 10))
	r := &VolumeReconciler{Client: c}
	result, err := r.Reconcile(context.Background(), requestFor(ns, "early"))
	must(t, err)
	if result.RequeueAfter == 0 {
		t.Error("nothing tells the volume that the source claim is there")
	}
	requireVolumeReason(t, reconcileVolume(t, c, ns, "early"), ReasonSourceNotReady)
	requireAbsent(t, c, dataVolumeGVK, ns, "early")

	createCopySource(t, c, claim)
	reconcileVolume(t, c, ns, "early")
	requireCopyOf(t, c, ns, "early", claim)

	// The image has 3 GiB and the header of an encrypted disk takes part of the disk.
	newVolume(t, c, ns, "tight", fromImage("enc-one", 3))
	requireVolumeReason(t, reconcileVolume(t, c, ns, "tight"), ReasonTooSmallForEncryptedCopy)
	requireAbsent(t, c, dataVolumeGVK, ns, "tight")

	newVolume(t, c, ns, "open", fromImage("enc-open", 3))
	reconcileVolume(t, c, ns, "open")
	dataVolume := requirePresent(t, c, dataVolumeGVK, ns, "open")
	if _, found, _ := unstructured.NestedMap(dataVolume.Object, "spec", "sourceRef"); !found || dataVolume.GetAnnotations()[usePopulator] != "" {
		t.Fatalf("a plain disk no longer clones the image: %+v", dataVolume.Object)
	}
}

func TestAnEncryptedDiskWithAClaimNeedsNoSourceClaim(t *testing.T) {
	c, _ := startEnv(t)
	ns := uniqueNamespace(t, c)
	seedCatalog(t, c)
	encryptionTypes(t, c)
	createPVC(t, c, ns, "kept", 10, "vt-enc-one")
	newVolume(t, c, ns, "kept", fromImage("enc-one", 10))
	if cond := volumeReady(reconcileVolume(t, c, ns, "kept")); cond == nil || cond.Reason == ReasonSourceNotReady {
		t.Fatalf("status %+v", cond)
	}
}

func TestEncryptedRootDiskCopiesTheSourceClaim(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	encryptionTypes(t, c)
	claim := copySource(t, c)
	r := newVMReconciler(c)
	root := func(sizeGi int32) func(*computev1.VirtualMachine) {
		return func(vm *computev1.VirtualMachine) {
			vm.Spec.RootDisk.Type, vm.Spec.RootDisk.SizeGi, vm.Spec.Disks = "enc-one", sizeGi, nil
		}
	}
	createVM(t, c, ns, "early", root(40))
	if result := reconcileVM(t, r, ns, "early"); result.RequeueAfter == 0 {
		t.Error("nothing tells the VM that the source claim is there")
	}
	requireReason(t, getVM(t, c, ns, "early"), ReasonImageNotReady)
	requireAbsent(t, c, dataVolumeGVK, ns, RootClaimName("early"))

	createCopySource(t, c, claim)
	reconcileVM(t, r, ns, "early")
	requireCopyOf(t, c, ns, RootClaimName("early"), claim)

	createVM(t, c, ns, "tight", root(3))
	reconcileVM(t, r, ns, "tight")
	requireReason(t, getVM(t, c, ns, "tight"), ReasonTooSmallForEncryptedCopy)
	requireAbsent(t, c, dataVolumeGVK, ns, RootClaimName("tight"))
}

func TestCopyBetweenPlainAndEncryptedCopiesAllBytes(t *testing.T) {
	c, _ := startEnv(t)
	ns := uniqueNamespace(t, c)
	encryptionTypes(t, c)
	createPVC(t, c, ns, "plain", 5, "vt-enc-open")
	createPVC(t, c, ns, "secret", 5, "vt-enc-one")
	createPVC(t, c, ns, "busy", 5, "vt-enc-open")
	createObject(t, c, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "writer"},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "writer", Image: "writer"}},
			Volumes:    []corev1.Volume{{Name: "data", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "busy"}}}},
		},
	})
	clone := func(volumeType, source string, sizeGi int32) func(*storagev1.Volume) {
		return func(v *storagev1.Volume) {
			v.Spec.Type, v.Spec.SizeGi = volumeType, sizeGi
			v.Spec.Source = &storagev1.VolumeDataSource{VolumeRef: source}
		}
	}
	for _, tc := range []struct {
		name, volumeType, source string
		sizeGi                   int32
		populator, reason        string
	}{
		{name: "encrypt", volumeType: "enc-one", source: "plain", sizeGi: 6, populator: "false"},
		{name: "encrypt-tight", volumeType: "enc-one", source: "plain", sizeGi: 5, reason: ReasonTooSmallForEncryptedCopy},
		{name: "decrypt", volumeType: "enc-open", source: "secret", sizeGi: 5, populator: "false"},
		{name: "clone", volumeType: "enc-one", source: "secret", sizeGi: 5},
		{name: "twin", volumeType: "enc-two", source: "secret", sizeGi: 5},
		{name: "busy-copy", volumeType: "enc-one", source: "busy", sizeGi: 6, reason: ReasonSourceInUse},
	} {
		newVolume(t, c, ns, tc.name, clone(tc.volumeType, tc.source, tc.sizeGi))
		volume := reconcileVolume(t, c, ns, tc.name)
		if tc.reason != "" {
			requireVolumeReason(t, volume, tc.reason)
			requireAbsent(t, c, dataVolumeGVK, ns, tc.name)
			continue
		}
		if got := requirePresent(t, c, dataVolumeGVK, ns, tc.name).GetAnnotations()[usePopulator]; got != tc.populator {
			t.Errorf("%s: usePopulator %q, want %q", tc.name, got, tc.populator)
		}
	}
}

func ensureNamespace(t *testing.T, c client.Client, name string) {
	t.Helper()
	if err := c.Create(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatal(err)
	}
}

func requestFor(namespace, name string) ctrl.Request {
	return ctrl.Request{NamespacedName: client.ObjectKey{Namespace: namespace, Name: name}}
}
