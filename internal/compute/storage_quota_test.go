package compute

import (
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
	storagev1 "github.com/cloudyfolks-io/bedrock/api/storage/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/storagequota"
)

const typeRefusal = `is forbidden: exceeded quota: project-quota, requested: vt-quota-fast.storageclass.storage.k8s.io/requests.storage=10Gi, used: vt-quota-fast.storageclass.storage.k8s.io/requests.storage=5Gi, limited: vt-quota-fast.storageclass.storage.k8s.io/requests.storage=12Gi`

const typeSentence = `the quota of the project for the volume type "quota-fast" is too small: 10Gi more are requested and 5Gi of 12Gi are used`

func refuseDataVolume(t *testing.T, c client.Client, ns, name, message string) {
	t.Helper()
	dataVolume := requirePresent(t, c, dataVolumeGVK, ns, name)
	dataVolume.Object["status"] = map[string]any{"phase": "Pending", "conditions": []any{
		map[string]any{"type": "Bound", "status": "False", "reason": "ErrExceededQuota", "message": message},
	}}
	must(t, c.Status().Update(context.Background(), dataVolume))
}

// limitType leaves a project no room for more claims of the type: the API server enforces it.
func limitType(t *testing.T, c client.Client, ns, volumeType, used string) {
	t.Helper()
	limit := corev1.ResourceList{storagequota.Key(volumeType): resource.MustParse(used)}
	quota := &corev1.ResourceQuota{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "project-quota"}, Spec: corev1.ResourceQuotaSpec{Hard: limit}}
	createObject(t, c, quota)
	updateStatus(t, c, quota, func(q *corev1.ResourceQuota) { q.Status = corev1.ResourceQuotaStatus{Hard: limit, Used: limit} })
}

func requireQuotaMessage(t *testing.T, condition *metav1.Condition, status metav1.ConditionStatus, message string) {
	t.Helper()
	if condition == nil || condition.Reason != ReasonQuotaExceeded || condition.Status != status || !strings.HasPrefix(condition.Message, message) {
		t.Fatalf("Ready %+v, want %s %s %q", condition, status, ReasonQuotaExceeded, message)
	}
}

func TestVolumeShowsTheRefusalOfItsClaim(t *testing.T) {
	c, _ := startEnv(t)
	ns := uniqueNamespace(t, c)
	ensureVolumeType(t, c, "quota-fast", metav1.ConditionTrue)
	newVolume(t, c, ns, "data", typedVolume("quota-fast"))
	reconcileVolume(t, c, ns, "data")
	refuseDataVolume(t, c, ns, "data", typeRefusal)
	volume := reconcileVolume(t, c, ns, "data")
	requireQuotaMessage(t, volumeReady(volume), metav1.ConditionFalse, typeSentence)
	if volume.Status.Phase != computev1.VolumePhasePending {
		t.Fatalf("phase %s", volume.Status.Phase)
	}
}

func TestVolumeShowsTheRefusalOfATemporaryClaim(t *testing.T) {
	c, _ := startEnv(t)
	ns := uniqueNamespace(t, c)
	ensureVolumeType(t, c, "quota-prime", metav1.ConditionTrue)
	newVolume(t, c, ns, "data", typedVolume("quota-prime"))
	reconcileVolume(t, c, ns, "data")
	setDataVolumePhase(t, c, ns, "data", "PendingPopulation")
	pvc := createPVC(t, c, ns, "data", 10, "vt-quota-prime")
	updateStatus(t, c, pvc, func(p *corev1.PersistentVolumeClaim) {
		p.Status = corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimPending}
	})
	createObject(t, c, &corev1.Event{
		ObjectMeta:     metav1.ObjectMeta{Namespace: ns, Name: "data.refused"},
		InvolvedObject: corev1.ObjectReference{Kind: "PersistentVolumeClaim", Namespace: ns, Name: "data", UID: pvc.UID},
		Type:           corev1.EventTypeWarning,
		Reason:         "ErrCreatingPVCPrime",
		Message:        `persistentvolumeclaims "prime-x" ` + strings.ReplaceAll(typeRefusal, "quota-fast", "quota-prime"),
	})
	volume := reconcileVolume(t, c, ns, "data")
	requireQuotaMessage(t, volumeReady(volume), metav1.ConditionFalse, strings.ReplaceAll(typeSentence, "quota-fast", "quota-prime"))
}

func TestVolumeThatCannotGrowStaysReady(t *testing.T) {
	c, _ := startEnv(t)
	ns := uniqueNamespace(t, c)
	ensureVolumeType(t, c, "quota-grow", metav1.ConditionTrue)
	newVolume(t, c, ns, "data", typedVolume("quota-grow"))
	reconcileVolume(t, c, ns, "data")
	setDataVolumePhase(t, c, ns, "data", "Succeeded")
	createPVC(t, c, ns, "data", 10, "vt-quota-grow")
	limitType(t, c, ns, "quota-grow", "10Gi")
	var volume storagev1.Volume
	must(t, c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: "data"}, &volume))
	volume.Spec.SizeGi = 20
	must(t, c.Update(context.Background(), &volume))
	volume = reconcileVolume(t, c, ns, "data")
	requireQuotaMessage(t, volumeReady(volume), metav1.ConditionTrue, `the quota of the project for the volume type "quota-grow" is too small: 10Gi more are requested and 10Gi of 10Gi are used`)
	if volume.Status.Phase != computev1.VolumePhaseAvailable || volume.Status.ActualSizeGi != 10 {
		t.Fatalf("status %+v", volume.Status)
	}
}

func TestVMShowsTheRefusalOfItsRootDisk(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	createVM(t, c, ns, "web-1", noMutation)
	r := newVMReconciler(c)
	reconcileVM(t, r, ns, "web-1")
	refuseDataVolume(t, c, ns, "web-1-root", typeRefusal)
	result := reconcileVM(t, r, ns, "web-1")
	requireQuotaMessage(t, readyOf(getVM(t, c, ns, "web-1")), metav1.ConditionFalse, typeSentence)
	if result.RequeueAfter == 0 {
		t.Fatal("the VM does not look again")
	}
}

func TestVMShowsThatItsRootDiskCannotGrow(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	createVM(t, c, ns, "web-1", noMutation)
	r := newVMReconciler(c)
	reconcileVM(t, r, ns, "web-1")
	setDataVolumePhase(t, c, ns, "web-1-root", "Succeeded")
	createPVC(t, c, ns, "web-1-root", 40, "block")
	limitType(t, c, ns, "block", "40Gi")
	vm := getVM(t, c, ns, "web-1")
	vm.Spec.RootDisk.SizeGi = 80
	must(t, c.Update(context.Background(), &vm))
	const refused = `the quota of the project for the volume type "block" is too small: 40Gi more are requested and 40Gi of 40Gi are used`
	reconcileVM(t, r, ns, "web-1")
	vm = getVM(t, c, ns, "web-1")
	requireQuotaMessage(t, readyOf(vm), metav1.ConditionFalse, refused)
	requireNetworkReady(t, vm)
	setKubeVirtStatus(t, c, ns, "web-1", map[string]any{"printableStatus": "Running"})
	reconcileVM(t, r, ns, "web-1")
	vm = getVM(t, c, ns, "web-1")
	requireQuotaMessage(t, readyOf(vm), metav1.ConditionTrue, refused)
	requireNetworkReady(t, vm)
}

func requireNetworkReady(t *testing.T, vm computev1.VirtualMachine) {
	t.Helper()
	if network := condition(vm.Status.Conditions, ConditionNetworkReady); network == nil || network.Status != metav1.ConditionTrue {
		t.Fatalf("NetworkReady %+v", network)
	}
}
