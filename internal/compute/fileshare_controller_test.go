package compute

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
	storagev1 "github.com/cloudyfolks-io/bedrock/api/storage/v1alpha1"
)

const fileShareCapacityKey = "filesystem.storageclass.storage.k8s.io/requests.storage"

func createShare(t *testing.T, c client.Client, ns, name string, sizeGi int32) {
	t.Helper()
	createObject(t, c, &storagev1.FileShare{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
		Spec:       storagev1.FileShareSpec{SizeGi: sizeGi},
	})
}

func reconcileShare(t *testing.T, c client.Client, ns, name string) (storagev1.FileShare, ctrl.Result) {
	t.Helper()
	r := &FileShareReconciler{Client: c}
	result, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKey{Namespace: ns, Name: name}})
	must(t, err)
	var share storagev1.FileShare
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: name}, &share); err != nil && !apierrors.IsNotFound(err) {
		t.Fatal(err)
	}
	return share, result
}

func requireShare(t *testing.T, share storagev1.FileShare, status metav1.ConditionStatus, reason, phase string) {
	t.Helper()
	cond := meta.FindStatusCondition(share.Status.Conditions, commonv1.ConditionReady)
	if cond == nil || cond.Status != status || cond.Reason != reason || share.Status.Phase != phase {
		t.Fatalf("Ready %+v phase %q, want %s %s %s", cond, share.Status.Phase, status, reason, phase)
	}
}

func getClaim(t *testing.T, c client.Client, ns, name string) corev1.PersistentVolumeClaim {
	t.Helper()
	var claim corev1.PersistentVolumeClaim
	must(t, c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: name}, &claim))
	return claim
}

func bindClaim(t *testing.T, c client.Client, ns, name string, gi int64) {
	t.Helper()
	claim := getClaim(t, c, ns, name)
	if claim.Spec.VolumeName == "" {
		claim.Spec.VolumeName = "pv-" + ns + "-" + name
		must(t, c.Update(context.Background(), &claim))
	}
	updateStatus(t, c, &claim, func(p *corev1.PersistentVolumeClaim) {
		p.Status.Phase = corev1.ClaimBound
		p.Status.Capacity = corev1.ResourceList{corev1.ResourceStorage: *resource.NewQuantity(gi<<30, resource.BinarySI)}
	})
}

// limitFileShares stands for the quota controller, which envtest does not run:
// the API server enforces the status of a ResourceQuota.
func limitFileShares(t *testing.T, c client.Client, ns, hard, used string) {
	t.Helper()
	limit := corev1.ResourceList{fileShareCapacityKey: resource.MustParse(hard)}
	quota := &corev1.ResourceQuota{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "limit"}, Spec: corev1.ResourceQuotaSpec{Hard: limit}}
	createObject(t, c, quota)
	updateStatus(t, c, quota, func(q *corev1.ResourceQuota) {
		q.Status = corev1.ResourceQuotaStatus{Hard: limit, Used: corev1.ResourceList{fileShareCapacityKey: resource.MustParse(used)}}
	})
}

func otherClaim(ns, name, class string) *corev1.PersistentVolumeClaim {
	return &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources:        corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")}},
			StorageClassName: &class,
		},
	}
}

func TestFileShareCreatesItsClaim(t *testing.T) {
	c, _ := startEnv(t)
	ns := uniqueNamespace(t, c)
	createShare(t, c, ns, "data", 10)
	share, _ := reconcileShare(t, c, ns, "data")
	requireShare(t, share, metav1.ConditionFalse, storagev1.FileSharePhasePending, storagev1.FileSharePhasePending)
	claim := getClaim(t, c, ns, "share-data")
	if !reflect.DeepEqual(claim.Spec.AccessModes, []corev1.PersistentVolumeAccessMode{corev1.ReadWriteMany}) ||
		claim.Spec.VolumeMode == nil || *claim.Spec.VolumeMode != corev1.PersistentVolumeFilesystem ||
		claim.Spec.StorageClassName == nil || *claim.Spec.StorageClassName != "filesystem" ||
		claim.Spec.Resources.Requests.Storage().String() != "10Gi" {
		t.Fatalf("claim %+v", claim.Spec)
	}
	want := commonv1.TenantLabels("FileShare", "data", "acme", "web")
	want["velero.io/exclude-from-backup"] = "true"
	if !reflect.DeepEqual(claim.Labels, want) {
		t.Fatalf("labels %v", claim.Labels)
	}
	if owner := metav1.GetControllerOf(&claim); owner == nil || owner.Kind != "FileShare" || owner.UID != share.UID {
		t.Fatalf("owner %+v", claim.OwnerReferences)
	}
	if !containsString(share.Finalizers, FinalizerShareInUse) {
		t.Fatalf("finalizers %v", share.Finalizers)
	}
	bindClaim(t, c, ns, "share-data", 10)
	share, result := reconcileShare(t, c, ns, "data")
	requireShare(t, share, metav1.ConditionTrue, "Bound", storagev1.FileSharePhaseAvailable)
	if share.Status.ActualSizeGi != 10 || share.Status.ObservedGeneration != share.Generation || result.RequeueAfter != 0 {
		t.Fatalf("status %+v result %+v", share.Status, result)
	}
}

func TestFileShareGrowsItsClaim(t *testing.T) {
	c, _ := startEnv(t)
	ensureStorageClass(t, c, "filesystem", cephfsProvisioner, true)
	ns := uniqueNamespace(t, c)
	createShare(t, c, ns, "data", 10)
	reconcileShare(t, c, ns, "data")
	bindClaim(t, c, ns, "share-data", 10)
	share, _ := reconcileShare(t, c, ns, "data")
	share.Spec.SizeGi = 20
	must(t, c.Update(context.Background(), &share))
	share, _ = reconcileShare(t, c, ns, "data")
	requireShare(t, share, metav1.ConditionTrue, "Bound", storagev1.FileSharePhaseResizing)
	if claim := getClaim(t, c, ns, "share-data"); claim.Spec.Resources.Requests.Storage().String() != "20Gi" {
		t.Fatalf("claim %+v", claim.Spec.Resources)
	}
	bindClaim(t, c, ns, "share-data", 20)
	share, _ = reconcileShare(t, c, ns, "data")
	requireShare(t, share, metav1.ConditionTrue, "Bound", storagev1.FileSharePhaseAvailable)
	if share.Status.ActualSizeGi != 20 {
		t.Fatalf("status %+v", share.Status)
	}
}

func TestFileShareRefusesATakenName(t *testing.T) {
	c, _ := startEnv(t)
	ns := uniqueNamespace(t, c)
	createObject(t, c, otherClaim(ns, "share-claimed", "block"))
	createShare(t, c, ns, "claimed", 1)
	share, result := reconcileShare(t, c, ns, "claimed")
	requireShare(t, share, metav1.ConditionFalse, ReasonNameTaken, storagev1.FileSharePhasePending)
	if claim := getClaim(t, c, ns, "share-claimed"); len(claim.Labels) != 0 || len(claim.OwnerReferences) != 0 || result.RequeueAfter == 0 {
		t.Fatalf("the claim of another owner changed: %+v", claim.ObjectMeta)
	}

	// A DataVolume of that name would adopt the claim of the share.
	newVolume(t, c, ns, "share-volume", func(*storagev1.Volume) {})
	reconcileVolume(t, c, ns, "share-volume")
	createShare(t, c, ns, "volume", 1)
	share, _ = reconcileShare(t, c, ns, "volume")
	requireShare(t, share, metav1.ConditionFalse, ReasonNameTaken, storagev1.FileSharePhasePending)
	err := c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: "share-volume"}, &corev1.PersistentVolumeClaim{})
	if !apierrors.IsNotFound(err) {
		t.Fatalf("no claim for a taken name: %v", err)
	}
}

func TestNoDataVolumeTakesTheClaimOfAShare(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	createShare(t, c, ns, "data", 1)
	reconcileShare(t, c, ns, "data")
	before := getClaim(t, c, ns, "share-data")

	newVolume(t, c, ns, "share-data", func(*storagev1.Volume) {})
	volume := reconcileVolume(t, c, ns, "share-data")
	requireVolumeReason(t, volume, ReasonNameConflict)
	requireAbsent(t, c, dataVolumeGVK, ns, "share-data")
	if after := getClaim(t, c, ns, "share-data"); !reflect.DeepEqual(after.Labels, before.Labels) {
		t.Fatalf("the volume changed the claim of the share: %v", after.Labels)
	}

	// The root claim of the machine "share-web" has the name of the claim of the share "web-root".
	createShare(t, c, ns, "web-root", 1)
	reconcileShare(t, c, ns, "web-root")
	createVM(t, c, ns, "share-web", func(vm *computev1.VirtualMachine) { vm.Spec.Disks = nil })
	reconcileVM(t, newVMReconciler(c), ns, "share-web")
	requireReason(t, getVM(t, c, ns, "share-web"), ReasonNameConflict)
	requireAbsent(t, c, dataVolumeGVK, ns, "share-web-root")
}

func TestVolumeCloneRefusesAClaimThatIsNotABlockDisk(t *testing.T) {
	c, _ := startEnv(t)
	ensureStorageClass(t, c, "filesystem", cephfsProvisioner, true)
	ns := uniqueNamespace(t, c)
	createShare(t, c, ns, "data", 1)
	reconcileShare(t, c, ns, "data")
	createObject(t, c, otherClaim(ns, "old-files", "filesystem"))
	for _, source := range []string{"share-data", "old-files"} {
		newVolume(t, c, ns, "from-"+source, func(v *storagev1.Volume) { v.Spec.Source = &storagev1.VolumeDataSource{VolumeRef: source} })
		volume := reconcileVolume(t, c, ns, "from-"+source)
		requireVolumeReason(t, volume, ReasonSourceNotReady)
		if message := volumeReady(volume).Message; !strings.Contains(message, "block disk") {
			t.Fatalf("message %q", message)
		}
		requireAbsent(t, c, dataVolumeGVK, ns, "from-"+source)
	}
}

func TestFileShareDeleteWaitsForTheContainers(t *testing.T) {
	c, _ := startEnv(t)
	ns := uniqueNamespace(t, c)
	createShare(t, c, ns, "data", 1)
	reconcileShare(t, c, ns, "data")
	for _, name := range []string{"web", "worker"} {
		createObject(t, c, &computev1.Container{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
			Spec:       computev1.ContainerSpec{Image: "registry.test/web:1", Shares: []computev1.ContainerShare{{ShareRef: "data", MountPath: "/data"}}},
		})
	}
	remove := func(name string) {
		must(t, c.Delete(context.Background(), &computev1.Container{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name}}))
	}
	must(t, c.Delete(context.Background(), &storagev1.FileShare{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "data"}}))
	share, _ := reconcileShare(t, c, ns, "data")
	requireShare(t, share, metav1.ConditionFalse, ReasonInUse, storagev1.FileSharePhasePending)
	if message := meta.FindStatusCondition(share.Status.Conditions, commonv1.ConditionReady).Message; !strings.Contains(message, `"web"`) || !strings.Contains(message, `"worker"`) {
		t.Fatalf("message %q", message)
	}
	remove("web")
	share, _ = reconcileShare(t, c, ns, "data")
	requireShare(t, share, metav1.ConditionFalse, ReasonInUse, storagev1.FileSharePhasePending)
	remove("worker")
	reconcileShare(t, c, ns, "data")
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: "data"}, &storagev1.FileShare{}); !apierrors.IsNotFound(err) {
		t.Fatalf("the share must be gone once no container names it: %v", err)
	}
}

func TestFileShareReportsTheFileStorageQuota(t *testing.T) {
	c, _ := startEnv(t)
	ensureStorageClass(t, c, "filesystem", cephfsProvisioner, true)
	ns := uniqueNamespace(t, c)
	createShare(t, c, ns, "grown", 1)
	reconcileShare(t, c, ns, "grown")
	bindClaim(t, c, ns, "share-grown", 1)
	limitFileShares(t, c, ns, "1Gi", "1Gi")

	var share storagev1.FileShare
	must(t, c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: "grown"}, &share))
	share.Spec.SizeGi = 2
	must(t, c.Update(context.Background(), &share))
	// The API server learns of a new quota through a watch.
	must(t, wait.PollUntilContextTimeout(context.Background(), 200*time.Millisecond, 30*time.Second, true, func(context.Context) (bool, error) {
		probe := otherClaim(ns, "probe", "filesystem")
		return apierrors.IsForbidden(c.Create(context.Background(), probe, client.DryRunAll)), nil
	}))

	share, result := reconcileShare(t, c, ns, "grown")
	requireShare(t, share, metav1.ConditionTrue, ReasonQuotaExceeded, storagev1.FileSharePhaseResizing)
	if result.RequeueAfter == 0 {
		t.Fatal("a quota change wakes no share: the reconcile must run again")
	}
	createShare(t, c, ns, "new", 1)
	share, _ = reconcileShare(t, c, ns, "new")
	requireShare(t, share, metav1.ConditionFalse, ReasonQuotaExceeded, storagev1.FileSharePhasePending)
	// The state claim of a VM with a persistent TPM is not file storage.
	createObject(t, c, otherClaim(ns, "vm-state", "vm-state"))
}
