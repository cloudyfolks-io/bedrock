package images

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
)

const annotationPopulator = "cdi.kubevirt.io/storage.usePopulator"

func createClass(t *testing.T, c client.Client, name, pool string) {
	t.Helper()
	class := &storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: name}, Provisioner: "rook-ceph.rbd.csi.ceph.com", Parameters: map[string]string{"pool": pool}}
	if err := c.Create(context.Background(), class); err != nil {
		t.Fatal(err)
	}
}

func createClassedClaim(t *testing.T, c client.Client, namespace, name, class string) {
	t.Helper()
	claim := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: corev1.PersistentVolumeClaimSpec{
			StorageClassName: &class,
			AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources:        corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("12Gi")}},
		},
	}
	if err := c.Create(context.Background(), claim); err != nil {
		t.Fatal(err)
	}
}

func volumeImage(volume string) Subject {
	return imageSubject(computev1.ImageSpec{Source: computev1.ImageSource{VolumeRef: &computev1.ImageVolumeSource{Name: volume}}}, "golden")
}

func TestVolumeRefImageCopiesAllBytesOfAVolumeOfOtherPools(t *testing.T) {
	c := startEnv(t)
	createClass(t, c, StorageClass, "bedrock-block")
	createClass(t, c, "block-retain", "bedrock-block")
	createClass(t, c, "vt-quick", "bedrock-class-ssd")
	for namespace, tc := range map[string]struct{ class, populator string }{
		"same-class": {StorageClass, ""},
		"same-pool":  {"block-retain", ""},
		"other-pool": {"vt-quick", "false"},
	} {
		tenantNamespace(t, c, namespace)
		createClassedClaim(t, c, namespace, "web-root", tc.class)
		s := volumeImage("web-root")
		s.Namespace = namespace
		(&loop{t: t, c: c}).pass(s)
		dv := fetch(t, c, DataVolumeGVK, namespace, "golden-import")
		if got := dv.GetAnnotations()[annotationPopulator]; got != tc.populator {
			t.Errorf("%s: usePopulator %q, want %q", namespace, got, tc.populator)
		}
	}
}

func TestVolumeRefImageWaitsForAVolumeThatIsInUse(t *testing.T) {
	c := startEnv(t)
	ctx := context.Background()
	createClass(t, c, StorageClass, "bedrock-block")
	createClass(t, c, "vt-quick", "bedrock-class-ssd")
	tenantNamespace(t, c, "acme-web")
	createClassedClaim(t, c, "acme-web", "web-root", "vt-quick")
	vm := &computev1.VirtualMachine{
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "acme-web"},
		Spec: computev1.VirtualMachineSpec{
			InstanceType: "small",
			RootDisk:     computev1.VMRootDisk{VolumeRef: "web-root"},
		},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "reader", Namespace: "acme-web"},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "main", Image: "busybox"}},
			Volumes:    []corev1.Volume{{Name: "data", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "web-root"}}}},
		},
	}
	s := volumeImage("web-root")
	l := &loop{t: t, c: c}
	for _, tc := range []struct {
		holder  client.Object
		message string
	}{
		{vm, `detach the volume "web-root" from "web" to copy it to other pools`},
		{pod, `the pod "reader" uses the volume "web-root", which must be detached to copy it to other pools`},
	} {
		if err := c.Create(ctx, tc.holder); err != nil {
			t.Fatal(err)
		}
		plan := l.pass(s)
		if plan.Result.Reason != ReasonSourceInUse || plan.Result.Message != tc.message || plan.Requeue == 0 {
			t.Fatalf("plan %+v", plan.Result)
		}
		if !isGone(c, DataVolumeGVK, "acme-web", "golden-import") {
			t.Fatal("a volume in use is copied")
		}
		if err := c.Delete(ctx, tc.holder, client.GracePeriodSeconds(0)); err != nil {
			t.Fatal(err)
		}
	}
	l.pass(s)
	fetch(t, c, DataVolumeGVK, "acme-web", "golden-import")
}
