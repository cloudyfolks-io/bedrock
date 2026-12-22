package compute

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
	storagev1 "github.com/cloudyfolks-io/bedrock/api/storage/v1alpha1"
)

// requireDeleted accepts a terminating object: envtest runs no controller that
// releases the protection finalizer of a claim.
func requireDeleted(t *testing.T, c client.Client, obj client.Object, ns, name string) {
	t.Helper()
	err := c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: name}, obj)
	if !apierrors.IsNotFound(err) && (err != nil || obj.GetDeletionTimestamp().IsZero()) {
		t.Fatalf("%T %s must be deleted: %v", obj, name, err)
	}
}

func requireKept(t *testing.T, c client.Client, obj client.Object, ns, name string) {
	t.Helper()
	must(t, c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: name}, obj))
	if !obj.GetDeletionTimestamp().IsZero() || len(obj.GetOwnerReferences()) != 0 {
		t.Fatalf("%T %s must be alive and have no owner: %+v", obj, name, obj)
	}
}

// ownBy gives an object the ownerReference that the controllers once set.
func ownBy(t *testing.T, c client.Client, obj client.Object, ns, name, kind string, owner metav1.Object) {
	t.Helper()
	must(t, c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: name}, obj))
	obj.SetOwnerReferences([]metav1.OwnerReference{controllerRef(kind, owner)})
	must(t, c.Update(context.Background(), obj))
}

func TestVolumeDisownsItsClaimAndDeletesItAfterTheHold(t *testing.T) {
	cases := map[string]func(t *testing.T, c client.Client, volume *storagev1.Volume){
		"held": func(*testing.T, client.Client, *storagev1.Volume) {},
		"deleted": func(t *testing.T, c client.Client, volume *storagev1.Volume) {
			must(t, c.Delete(context.Background(), volume))
		},
		"gated": func(t *testing.T, c client.Client, volume *storagev1.Volume) {
			volume.Annotations = map[string]string{AnnotationRestoreHold: "restore-1"}
			must(t, c.Update(context.Background(), volume))
		},
	}
	for name, prepare := range cases {
		t.Run(name, func(t *testing.T) {
			c, _ := startEnv(t)
			ns := seedPlatform(t, c)
			volume := reconcileVolume(t, c, ns, "data1")
			createVM(t, c, ns, "web-1", noMutation)
			pvc := &corev1.PersistentVolumeClaim{}
			must(t, c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: "data1"}, pvc))
			pvc.Labels = requirePresent(t, c, dataVolumeGVK, ns, "data1").GetLabels()
			must(t, c.Update(context.Background(), pvc))
			ownBy(t, c, emptyOf(dataVolumeGVK), ns, "data1", "Volume", &volume)
			ownBy(t, c, &corev1.PersistentVolumeClaim{}, ns, "data1", "Volume", &volume)
			must(t, c.Get(context.Background(), client.ObjectKeyFromObject(&volume), &volume))
			prepare(t, c, &volume)
			reconcileVolume(t, c, ns, "data1")
			requireKept(t, c, emptyOf(dataVolumeGVK), ns, "data1")
			requireKept(t, c, &corev1.PersistentVolumeClaim{}, ns, "data1")

			must(t, client.IgnoreNotFound(c.Delete(context.Background(), &storagev1.Volume{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "data1"}})))
			reconcileVolume(t, c, ns, "data1")
			requireKept(t, c, emptyOf(dataVolumeGVK), ns, "data1")
			requireKept(t, c, &corev1.PersistentVolumeClaim{}, ns, "data1")

			must(t, c.Delete(context.Background(), &computev1.VirtualMachine{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "web-1"}}))
			reconcileVolume(t, c, ns, "data1")
			requireDeleted(t, c, &storagev1.Volume{}, ns, "data1")
			requireDeleted(t, c, emptyOf(dataVolumeGVK), ns, "data1")
			requireDeleted(t, c, &corev1.PersistentVolumeClaim{}, ns, "data1")
		})
	}
}

func TestVolumeDeleteLeavesTheClaimOfAnotherObject(t *testing.T) {
	c, _ := startEnv(t)
	ns := uniqueNamespace(t, c)
	other := dataVolume(claimBase{Namespace: ns, Name: "data1", SizeGi: 10, Labels: commonv1.TenantLabels("VirtualMachine", "web-1", "acme", "web")}, blankSource())
	createObject(t, c, other)
	newVolume(t, c, ns, "data1", func(*storagev1.Volume) {})
	requireVolumeReason(t, reconcileVolume(t, c, ns, "data1"), ReasonNameConflict)
	must(t, c.Delete(context.Background(), &storagev1.Volume{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "data1"}}))
	reconcileVolume(t, c, ns, "data1")
	requireDeleted(t, c, &storagev1.Volume{}, ns, "data1")
	requireKept(t, c, emptyOf(dataVolumeGVK), ns, "data1")
}

func TestFileShareDisownsItsClaimAndDeletesItAfterTheHold(t *testing.T) {
	for _, deleted := range []bool{false, true} {
		c, _ := startEnv(t)
		ns := uniqueNamespace(t, c)
		createShare(t, c, ns, "data", 1)
		share, _ := reconcileShare(t, c, ns, "data")
		createObject(t, c, &computev1.Container{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "web"},
			Spec:       computev1.ContainerSpec{Image: "registry.test/web:1", Shares: []computev1.ContainerShare{{ShareRef: "data", MountPath: "/data"}}},
		})
		ownBy(t, c, &corev1.PersistentVolumeClaim{}, ns, "share-data", "FileShare", &share)
		remove := &storagev1.FileShare{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "data"}}
		if deleted {
			must(t, c.Delete(context.Background(), remove))
		}
		reconcileShare(t, c, ns, "data")
		requireKept(t, c, &corev1.PersistentVolumeClaim{}, ns, "share-data")

		must(t, client.IgnoreNotFound(c.Delete(context.Background(), remove)))
		reconcileShare(t, c, ns, "data")
		requireKept(t, c, &corev1.PersistentVolumeClaim{}, ns, "share-data")

		must(t, c.Delete(context.Background(), &computev1.Container{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "web"}}))
		reconcileShare(t, c, ns, "data")
		requireDeleted(t, c, &storagev1.FileShare{}, ns, "data")
		requireDeleted(t, c, &corev1.PersistentVolumeClaim{}, ns, "share-data")
	}
}

// terminate deletes an object that a finalizer keeps, as pvc-protection keeps a
// mounted claim.
func terminate(t *testing.T, c client.Client, obj client.Object, ns, name string) {
	t.Helper()
	ctx := context.Background()
	must(t, c.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, obj))
	obj.SetFinalizers([]string{"kubernetes.io/pvc-protection"})
	must(t, c.Update(ctx, obj))
	must(t, c.Delete(ctx, obj))
}

func TestFileShareRefusesAClaimThatIsBeingDeleted(t *testing.T) {
	c, _ := startEnv(t)
	ns := uniqueNamespace(t, c)
	createShare(t, c, ns, "data", 1)
	reconcileShare(t, c, ns, "data")
	terminate(t, c, &corev1.PersistentVolumeClaim{}, ns, "share-data")
	must(t, c.Delete(context.Background(), &storagev1.FileShare{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "data"}}))
	reconcileShare(t, c, ns, "data")
	createShare(t, c, ns, "data", 1)
	share, result := reconcileShare(t, c, ns, "data")
	requireShare(t, share, metav1.ConditionFalse, ReasonNameTaken, storagev1.FileSharePhasePending)
	if result.RequeueAfter == 0 {
		t.Fatal("the share must retry")
	}
}

func TestVolumeRefusesADiskThatIsBeingDeleted(t *testing.T) {
	cases := map[string]func(t *testing.T, c client.Client, ns string){
		"claim": func(t *testing.T, c client.Client, ns string) {
			createObject(t, c, &corev1.PersistentVolumeClaim{
				ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "data2"},
				Spec: corev1.PersistentVolumeClaimSpec{
					AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
					Resources:   corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("10Gi")}},
				},
			})
			terminate(t, c, &corev1.PersistentVolumeClaim{}, ns, "data2")
		},
		"data volume": func(t *testing.T, c client.Client, ns string) {
			reconcileVolume(t, c, ns, "data2")
			terminate(t, c, emptyOf(dataVolumeGVK), ns, "data2")
		},
	}
	for name, leave := range cases {
		t.Run(name, func(t *testing.T) {
			c, _ := startEnv(t)
			ns := seedPlatform(t, c)
			newVolume(t, c, ns, "data2", func(*storagev1.Volume) {})
			leave(t, c, ns)
			requireVolumeReason(t, reconcileVolume(t, c, ns, "data2"), ReasonNameConflict)
		})
	}
}
