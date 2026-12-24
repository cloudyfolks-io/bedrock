package images

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	k8sstoragev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
	storagev1 "github.com/cloudyfolks-io/bedrock/api/storage/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/testenv"
)

// goldenWorld is a ready image with one golden snapshot.
func goldenWorld(s Subject) (World, unstructured.Unstructured) {
	golden := goldenSnapshot(s, "sha256:a", true, time.Hour)
	golden.SetUID("golden-uid")
	alias := dataSourceNamed(s.Name, true)
	alias.Object["spec"] = map[string]any{"source": map[string]any{"snapshot": map[string]any{"name": golden.GetName()}}}
	return World{Snapshots: []unstructured.Unstructured{golden}, DataSources: []unstructured.Unstructured{alias}}, golden
}

func copyClaim(s Subject, snapshot string) corev1.PersistentVolumeClaim {
	labels := ownedLabels(s)
	labels[LabelCopySource] = "true"
	return corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Namespace: s.Namespace, Name: CopySourceName(snapshot), Labels: labels},
		Spec:       corev1.PersistentVolumeClaimSpec{DataSource: &corev1.TypedLocalObjectReference{Kind: "VolumeSnapshot", Name: snapshot}},
	}
}

func copyingDataVolume(s Subject, namespace, claim, phase string) unstructured.Unstructured {
	return unstructured.Unstructured{Object: map[string]any{
		"metadata": map[string]any{"namespace": namespace, "name": "disk"},
		"spec":     map[string]any{"source": map[string]any{"pvc": map[string]any{"namespace": s.Namespace, "name": claim}}},
		"status":   map[string]any{"phase": phase},
	}}
}

func TestAGoldenSnapshotGetsASourceClaimWhileATypeEncrypts(t *testing.T) {
	s := httpSubject()
	w, golden := goldenWorld(s)
	if plan := Decide(s, w, testNow); len(plan.Create) != 0 {
		t.Fatalf("a claim without an encrypted type: %v", namesAndKinds(plan.Create))
	}
	w.Encrypting = true
	plan := Decide(s, w, testNow)
	if len(plan.Create) != 1 {
		t.Fatalf("create %v", namesAndKinds(plan.Create))
	}
	made := plan.Create[0]
	want := map[string]any{
		"storageClassName": "block",
		"volumeMode":       "Block",
		"accessModes":      []any{"ReadWriteMany"},
		"dataSource":       map[string]any{"apiGroup": "snapshot.storage.k8s.io", "kind": "VolumeSnapshot", "name": golden.GetName()},
		"resources":        map[string]any{"requests": map[string]any{"storage": "10Gi"}},
	}
	if made.GetKind() != "PersistentVolumeClaim" || made.GetName() != golden.GetName()+"-source" || !reflect.DeepEqual(made.Object["spec"], want) {
		t.Fatalf("claim %+v", made.Object)
	}
	owners := made.GetOwnerReferences()
	if len(owners) != 1 || owners[0].Kind != "VolumeSnapshot" || owners[0].UID != "golden-uid" || made.GetLabels()[LabelCopySource] != "true" {
		t.Fatalf("the claim has to go with its version: %+v %v", owners, made.GetLabels())
	}
	w.Claims = []corev1.PersistentVolumeClaim{copyClaim(s, golden.GetName())}
	if plan := Decide(s, w, testNow); len(plan.Create) != 0 || len(plan.Delete) != 0 {
		t.Fatalf("plan %v %v", namesAndKinds(plan.Create), namesAndKinds(plan.Delete))
	}
}

func TestASourceClaimGoesWithTheLastEncryptedType(t *testing.T) {
	s := httpSubject()
	w, golden := goldenWorld(s)
	claim := copyClaim(s, golden.GetName())
	w.Claims = []corev1.PersistentVolumeClaim{claim}
	w.DataVolumes = []unstructured.Unstructured{copyingDataVolume(s, s.Namespace, claim.Name, "CloneInProgress")}
	if plan := Decide(s, w, testNow); len(plan.Delete) != 0 {
		t.Fatalf("deleted under a copy: %v", namesAndKinds(plan.Delete))
	}
	w.DataVolumes = []unstructured.Unstructured{copyingDataVolume(s, s.Namespace, claim.Name, "Succeeded")}
	plan := Decide(s, w, testNow)
	if got := namesAndKinds(plan.Delete); !slices.Equal(got, []string{"PersistentVolumeClaim/" + claim.Name}) {
		t.Fatalf("delete %v", got)
	}
}

func TestASourceClaimKeepsNoVersionButACopyDoes(t *testing.T) {
	s := httpSubject()
	s.Spec.Refresh = &computev1.ImageRefresh{Keep: 1}
	w, current := goldenWorld(s)
	old := goldenSnapshot(s, "sha256:old", true, 2*time.Hour)
	w.Snapshots = append(w.Snapshots, old)
	w.Encrypting = true
	claim := copyClaim(s, old.GetName())
	w.Claims = []corev1.PersistentVolumeClaim{claim, copyClaim(s, current.GetName())}

	w.DataVolumes = []unstructured.Unstructured{copyingDataVolume(s, s.Namespace, claim.Name, "CloneInProgress")}
	if plan := Decide(s, w, testNow); len(plan.Delete) != 0 || plan.Requeue != pruneRetry {
		t.Fatalf("pruned under a copy: %v %v", namesAndKinds(plan.Delete), plan.Requeue)
	}
	w.DataVolumes = []unstructured.Unstructured{copyingDataVolume(s, s.Namespace, claim.Name, "Succeeded")}
	plan := Decide(s, w, testNow)
	got := namesAndKinds(plan.Delete)
	slices.Sort(got)
	if !slices.Equal(got, []string{"PersistentVolumeClaim/" + claim.Name, "VolumeSnapshot/" + old.GetName()}) {
		t.Fatalf("delete %v", got)
	}
}

func TestOnlyTheCurrentSnapshotKeepsASourceClaim(t *testing.T) {
	s := httpSubject()
	w, current := goldenWorld(s)
	old := goldenSnapshot(s, "sha256:old", true, 2*time.Hour)
	w.Snapshots = append(w.Snapshots, old)
	w.Encrypting = true
	stale := copyClaim(s, old.GetName())
	w.Claims = []corev1.PersistentVolumeClaim{stale}

	// The old claim goes although its version stays, and also when the new
	// claim is not there yet: the quota may need the room.
	plan := Decide(s, w, testNow)
	if got := namesAndKinds(plan.Delete); !slices.Equal(got, []string{"PersistentVolumeClaim/" + stale.Name}) {
		t.Fatalf("delete %v", got)
	}
	if len(plan.Create) != 1 || plan.Create[0].GetName() != CopySourceName(current.GetName()) {
		t.Fatalf("create %v", namesAndKinds(plan.Create))
	}
	w.DataVolumes = []unstructured.Unstructured{copyingDataVolume(s, s.Namespace, stale.Name, "CloneInProgress")}
	if plan := Decide(s, w, testNow); len(plan.Delete) != 0 || plan.Requeue != pruneRetry {
		t.Fatalf("deleted under a copy: %v %v", namesAndKinds(plan.Delete), plan.Requeue)
	}
}

func TestAnImageFromAnEncryptedVolumeIsRefused(t *testing.T) {
	s := ubuntuSubject(computev1.ImageSpec{Source: computev1.ImageSource{VolumeRef: &computev1.ImageVolumeSource{Name: "secret"}}})
	plan := Decide(s, World{SourceClaim: claim("a", "10Gi"), SourceEncrypted: true}, testNow)
	if plan.Result.Phase != computev1.ImagePhaseFailed || plan.Result.Reason != ReasonEncryptedSource || len(plan.Apply) != 0 {
		t.Fatalf("plan %+v", plan)
	}
}

func TestReconcileMakesTheSourceClaimOfAnEncryptedType(t *testing.T) {
	c := startEnv(t)
	ctx := context.Background()
	tenantNamespace(t, c, "acme-web")
	s := imageSubject(httpSpec("https://example.com/rocky.qcow2"), "rocky")
	l := &loop{t: t, c: c}
	l.pass(s)
	imported := simulateImportSucceeded(t, c, "acme-web", "rocky-import")
	l.pass(s)
	golden := goldenNameOf(s, "uid:"+string(imported.UID))
	markSnapshotReady(t, c, "acme-web", golden, "10Gi")
	l.pass(s)

	volumeType := &storagev1.VolumeType{
		ObjectMeta: metav1.ObjectMeta{Name: "secret"},
		Spec:       storagev1.VolumeTypeSpec{Encryption: &storagev1.VolumeEncryption{Key: storagev1.EncryptionKeyPlatform}},
	}
	if err := c.Create(ctx, volumeType); err != nil {
		t.Fatal(err)
	}
	l.pass(s)
	var made corev1.PersistentVolumeClaim
	if err := c.Get(ctx, client.ObjectKey{Namespace: "acme-web", Name: CopySourceName(golden)}, &made); err != nil {
		t.Fatal(err)
	}
	l.pass(s)

	// The claim of an encrypted volume is not the source of an image.
	class := "vt-secret"
	if err := c.Create(ctx, &k8sstoragev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: class}, Provisioner: "x.rbd.csi.ceph.com", Parameters: map[string]string{"encrypted": "true"}}); err != nil {
		t.Fatal(err)
	}
	if err := c.Create(ctx, &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "private", Namespace: "acme-web"},
		Spec: corev1.PersistentVolumeClaimSpec{
			StorageClassName: &class,
			AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources:        corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("10Gi")}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	copied := imageSubject(computev1.ImageSpec{Source: computev1.ImageSource{VolumeRef: &computev1.ImageVolumeSource{Name: "private"}}}, "copied")
	refused := (&loop{t: t, c: c}).pass(copied)
	if refused.Result.Reason != ReasonEncryptedSource {
		t.Fatalf("result %+v", refused.Result)
	}
}

func refusingClaims(t *testing.T, cfg *rest.Config) client.Client {
	t.Helper()
	watching, err := client.NewWithWatch(cfg, client.Options{Scheme: testScheme(t)})
	if err != nil {
		t.Fatal(err)
	}
	return interceptor.NewClient(watching, interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if obj.GetLabels()[LabelCopySource] == "true" {
				return errors.New("exceeded quota")
			}
			return c.Create(ctx, obj, opts...)
		},
	})
}

// The image stays ready when the claim cannot be made, as with a full quota.
func TestARefusedSourceClaimDoesNotFailTheImage(t *testing.T) {
	c, cfg := startEnvWithCRDs(t, testenv.CRDPaths())
	tenantNamespace(t, c, "acme-web")
	s := imageSubject(httpSpec("https://example.com/rocky.qcow2"), "rocky")
	l := &loop{t: t, c: refusingClaims(t, cfg)}
	l.pass(s)
	imported := simulateImportSucceeded(t, c, "acme-web", "rocky-import")
	l.pass(s)
	golden := goldenNameOf(s, "uid:"+string(imported.UID))
	markSnapshotReady(t, c, "acme-web", golden, "10Gi")
	if err := c.Create(context.Background(), &storagev1.VolumeType{
		ObjectMeta: metav1.ObjectMeta{Name: "secret"},
		Spec:       storagev1.VolumeTypeSpec{Encryption: &storagev1.VolumeEncryption{Key: storagev1.EncryptionKeyPlatform}},
	}); err != nil {
		t.Fatal(err)
	}
	l.pass(s)
	markDataSourceReady(t, c, "acme-web", "rocky")
	plan := l.pass(s)
	if plan.Result.Phase != computev1.ImagePhaseReady || plan.Requeue != pruneRetry {
		t.Fatalf("result %+v requeue %v", plan.Result, plan.Requeue)
	}
}
