package operator

import (
	"context"
	"maps"
	"path/filepath"
	"testing"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	bedrockstoragev1 "github.com/cloudyfolks-io/bedrock/api/storage/v1alpha1"
)

const openToTenantsLabel = "storage.bedrock.cloudyfolks.io/open-to-tenants"

func reconcileVolumeType(t *testing.T, c client.Client, name string) bedrockstoragev1.VolumeType {
	t.Helper()
	r := &VolumeTypeReconciler{Client: c}
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKey{Name: name}}); err != nil {
		t.Fatal(err)
	}
	var volumeType bedrockstoragev1.VolumeType
	if err := c.Get(context.Background(), client.ObjectKey{Name: name}, &volumeType); client.IgnoreNotFound(err) != nil {
		t.Fatal(err)
	}
	return volumeType
}

func requireTypeReason(t *testing.T, volumeType bedrockstoragev1.VolumeType, reason string) {
	t.Helper()
	cond := meta.FindStatusCondition(volumeType.Status.Conditions, commonv1.ConditionReady)
	if cond == nil || cond.Reason != reason {
		t.Fatalf("%s: Ready %+v, want %s", volumeType.Name, cond, reason)
	}
}

func createObjects(t *testing.T, c client.Client, objects ...client.Object) {
	t.Helper()
	for _, obj := range objects {
		if err := c.Create(context.Background(), obj); err != nil {
			t.Fatal(err)
		}
	}
}

func addOnBlockClass() *storagev1.StorageClass {
	return &storagev1.StorageClass{
		ObjectMeta:  metav1.ObjectMeta{Name: "block"},
		Provisioner: "bedrock-storage.rbd.csi.ceph.com",
		Parameters:  map[string]string{"pool": "bedrock-block", "clusterID": "bedrock-storage"},
	}
}

func TestVolumeTypeBlockIsSeededOnceAndOwnsNoClass(t *testing.T) {
	c, _ := StartTestEnv(t)
	ctx := context.Background()
	seeded := reconcileVolumeType(t, c, "block")
	if seeded.Name != "block" || len(seeded.Finalizers) != 0 {
		t.Fatalf("seeded %+v", seeded.ObjectMeta)
	}
	requireTypeReason(t, reconcileVolumeType(t, c, "block"), "StorageNotReady")
	seeded = reconcileVolumeType(t, c, "block")
	seeded.Spec.Description = "ours"
	if err := c.Update(ctx, &seeded); err != nil {
		t.Fatal(err)
	}
	createObjects(t, c, addOnBlockClass())
	ready := reconcileVolumeType(t, c, "block")
	requireTypeReason(t, ready, "Ready")
	if ready.Spec.Description != "ours" {
		t.Fatalf("the description was overwritten: %q", ready.Spec.Description)
	}
	var class storagev1.StorageClass
	if err := c.Get(ctx, client.ObjectKey{Name: "block"}, &class); err != nil || len(class.ManagedFields) > 1 || class.Labels[openToTenantsLabel] != "" {
		t.Fatalf("the class of the add-on changed: %v %+v", err, class.ObjectMeta)
	}
}

func TestVolumeTypeGetsAClassLikeTheDefault(t *testing.T) {
	c, _ := StartTestEnv(t)
	ctx := context.Background()
	createObjects(t, c, &bedrockstoragev1.VolumeType{ObjectMeta: metav1.ObjectMeta{Name: "fast"}})
	requireTypeReason(t, reconcileVolumeType(t, c, "fast"), "StorageNotReady")
	createObjects(t, c, addOnBlockClass())
	requireTypeReason(t, reconcileVolumeType(t, c, "fast"), "Ready")
	var class storagev1.StorageClass
	if err := c.Get(ctx, client.ObjectKey{Name: "vt-fast"}, &class); err != nil {
		t.Fatal(err)
	}
	if class.Provisioner != addOnBlockClass().Provisioner || !maps.Equal(class.Parameters, addOnBlockClass().Parameters) ||
		*class.ReclaimPolicy != corev1.PersistentVolumeReclaimDelete || !*class.AllowVolumeExpansion || class.Labels[openToTenantsLabel] != "true" {
		t.Fatalf("class %+v", class)
	}
	class.Labels[openToTenantsLabel] = "false"
	if err := c.Update(ctx, &class, client.FieldOwner("kubectl-label")); err != nil {
		t.Fatal(err)
	}
	reconcileVolumeType(t, c, "fast")
	if err := c.Get(ctx, client.ObjectKey{Name: "vt-fast"}, &class); err != nil || class.Labels[openToTenantsLabel] != "false" {
		t.Fatalf("the choice of the administrator is gone: %v %+v", err, class.Labels)
	}
}

func TestVolumeTypeStaysWhileItIsUsed(t *testing.T) {
	c, _ := StartTestEnv(t)
	ctx := context.Background()
	volumeType := &bedrockstoragev1.VolumeType{ObjectMeta: metav1.ObjectMeta{Name: "used"}}
	createObjects(t, c, addOnBlockClass(), volumeType)
	reconcileVolumeType(t, c, "used")

	class := "vt-used"
	size := corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")}
	claim := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "disk", Namespace: "default"},
		Spec:       corev1.PersistentVolumeClaimSpec{StorageClassName: &class, AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}, Resources: corev1.VolumeResourceRequirements{Requests: size}},
	}
	volume := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pv-used"},
		Spec: corev1.PersistentVolumeSpec{
			StorageClassName:       class,
			Capacity:               size,
			AccessModes:            []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			PersistentVolumeSource: corev1.PersistentVolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/tmp/pv-used"}},
		},
	}
	snapshot := &bedrockstoragev1.VolumeSnapshot{ObjectMeta: metav1.ObjectMeta{Name: "snap", Namespace: "default"}, Spec: bedrockstoragev1.VolumeSnapshotSpec{VolumeRef: "disk"}}
	setting := &platformv1.Setting{ObjectMeta: metav1.ObjectMeta{Name: "storage.default-volume-type"}, Spec: platformv1.SettingSpec{Value: "used"}}
	createObjects(t, c, claim, volume, snapshot, setting)
	snapshot.Status.VolumeType = "used"
	if err := c.Status().Update(ctx, snapshot); err != nil {
		t.Fatal(err)
	}
	if err := c.Delete(ctx, volumeType); err != nil {
		t.Fatal(err)
	}

	// In the order of the search. Every signed-in user reads the status, so it
	// names no object of a project.
	for _, held := range []struct {
		user client.Object
		by   string
	}{{setting, "the setting storage.default-volume-type"}, {volume, "a persistent volume"}, {claim, "a claim"}, {snapshot, "a snapshot"}} {
		user := held.user
		status := reconcileVolumeType(t, c, "used")
		requireTypeReason(t, status, "InUse")
		if message := meta.FindStatusCondition(status.Status.Conditions, commonv1.ConditionReady).Message; message != held.by+" uses the volume type" {
			t.Fatalf("message %q, want %s", message, held.by)
		}
		if err := c.Delete(ctx, user); err != nil {
			t.Fatal(err)
		}
		// No controller runs here to release what the API server protects.
		if err := c.Get(ctx, client.ObjectKeyFromObject(user), user); err == nil {
			user.SetFinalizers(nil)
			if err := c.Update(ctx, user); client.IgnoreNotFound(err) != nil {
				t.Fatal(err)
			}
		}
	}
	reconcileVolumeType(t, c, "used")
	for _, gone := range []client.Object{&storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: class}}, volumeType} {
		if err := c.Get(ctx, client.ObjectKeyFromObject(gone), gone); !apierrors.IsNotFound(err) {
			t.Fatalf("%T %s is still there: %v", gone, gone.GetName(), err)
		}
	}
}

func TestVolumeTypeStaysWhileADataVolumeWaitsForItsClaim(t *testing.T) {
	c, _ := startTestEnvWithCRDs(t, filepath.Join("..", "..", "test", "crds", "cdi"))
	ctx := context.Background()
	volumeType := &bedrockstoragev1.VolumeType{ObjectMeta: metav1.ObjectMeta{Name: "awaited"}}
	createObjects(t, c, addOnBlockClass(), volumeType)
	reconcileVolumeType(t, c, "awaited")
	var waiting []client.Object
	for _, field := range []string{"storage", "pvc"} {
		dataVolume := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{
			"source": map[string]any{"blank": map[string]any{}},
			field:    map[string]any{"storageClassName": "vt-awaited"},
		}}}
		dataVolume.SetGroupVersionKind(schema.GroupVersionKind{Group: "cdi.kubevirt.io", Version: "v1beta1", Kind: "DataVolume"})
		dataVolume.SetNamespace("default")
		dataVolume.SetName("awaited-" + field)
		waiting = append(waiting, dataVolume)
	}
	createObjects(t, c, waiting...)
	if err := c.Delete(ctx, volumeType); err != nil {
		t.Fatal(err)
	}
	for _, dataVolume := range waiting {
		requireTypeReason(t, reconcileVolumeType(t, c, "awaited"), "InUse")
		if err := c.Delete(ctx, dataVolume); err != nil {
			t.Fatal(err)
		}
	}
	reconcileVolumeType(t, c, "awaited")
	if err := c.Get(ctx, client.ObjectKey{Name: "awaited"}, volumeType); !apierrors.IsNotFound(err) {
		t.Fatalf("the type is still there: %v", err)
	}
}

func TestOperatorRoleCoversVolumeTypes(t *testing.T) {
	role, err := OperatorRole(rbacBundle(t))
	if err != nil {
		t.Fatal(err)
	}
	for resource, verbs := range map[[2]string][]string{
		{"storage.cloudyfolks.io", "volumetypes"}:        {"create", "get", "list", "update", "watch"},
		{"storage.cloudyfolks.io", "volumetypes/status"}: {"update"},
		{"storage.k8s.io", "storageclasses"}:             {"create", "delete", "get", "list", "patch", "watch"},
		{"", "persistentvolumes"}:                        {"list", "watch"},
		{"cdi.kubevirt.io", "datavolumes"}:               {"list"},
	} {
		for _, verb := range verbs {
			if !allows(role, resource[0], resource[1], verb) {
				t.Errorf("missing %s on %v", verb, resource)
			}
		}
	}
}

func TestVolumeTypeLimitsHaveFloorsAndCanChange(t *testing.T) {
	c, _ := StartTestEnv(t)
	ctx := context.Background()
	quantity := func(value string) *resource.Quantity { q := resource.MustParse(value); return &q }
	for name, limits := range map[string]bedrockstoragev1.VolumeLimits{
		"few-reads":   {ReadIOPS: ptr.To(int64(99))},
		"few-writes":  {WriteIOPS: ptr.To(int64(0))},
		"slow-reads":  {ReadBytesPerSecond: quantity("1023Ki")},
		"slow-writes": {WriteBytesPerSecond: quantity("1M")},
	} {
		err := c.Create(ctx, &bedrockstoragev1.VolumeType{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: bedrockstoragev1.VolumeTypeSpec{Limits: &limits}})
		if !apierrors.IsInvalid(err) {
			t.Errorf("%s: %v", name, err)
		}
	}
	createObjects(t, c, &bedrockstoragev1.VolumeType{ObjectMeta: metav1.ObjectMeta{Name: "limited"}})
	for _, limits := range []*bedrockstoragev1.VolumeLimits{
		{ReadIOPS: ptr.To(int64(100)), WriteIOPS: ptr.To(int64(100)), ReadBytesPerSecond: quantity("1Mi"), WriteBytesPerSecond: quantity("2097152")},
		{ReadIOPS: ptr.To(int64(5000))},
		nil,
	} {
		var volumeType bedrockstoragev1.VolumeType
		if err := c.Get(ctx, client.ObjectKey{Name: "limited"}, &volumeType); err != nil {
			t.Fatal(err)
		}
		volumeType.Spec.Limits = limits
		if err := c.Update(ctx, &volumeType); err != nil {
			t.Fatalf("%+v: %v", limits, err)
		}
	}
}
