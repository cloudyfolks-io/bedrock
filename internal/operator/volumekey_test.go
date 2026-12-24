package operator

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"

	bedrockstoragev1 "github.com/cloudyfolks-io/bedrock/api/storage/v1alpha1"
)

func encryptedType(name string) *bedrockstoragev1.VolumeType {
	return &bedrockstoragev1.VolumeType{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       bedrockstoragev1.VolumeTypeSpec{Encryption: &bedrockstoragev1.VolumeEncryption{Key: bedrockstoragev1.EncryptionKeyPlatform}},
	}
}

func TestVolumeTypeEncryptionCannotChange(t *testing.T) {
	c, _ := StartTestEnv(t)
	ctx := t.Context()
	plain := &bedrockstoragev1.VolumeType{ObjectMeta: metav1.ObjectMeta{Name: "enc-plain"}}
	secret := encryptedType("enc-secret")
	createObjects(t, c, plain, secret)
	plain.Spec.Encryption = &bedrockstoragev1.VolumeEncryption{Key: bedrockstoragev1.EncryptionKeyPlatform}
	if err := c.Update(ctx, plain); !apierrors.IsInvalid(err) {
		t.Errorf("adding encryption: %v", err)
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(secret), secret); err != nil {
		t.Fatal(err)
	}
	secret.Spec.Encryption = nil
	if err := c.Update(ctx, secret); !apierrors.IsInvalid(err) {
		t.Errorf("removing encryption: %v", err)
	}
	createInvalid(t, c, encryptedType("block"), "takes no device class")
	other := encryptedType("enc-other")
	other.Spec.Encryption.Key = "Mine"
	createInvalid(t, c, other, "Platform")
}

var (
	keyObject       = client.ObjectKey{Namespace: "rook-ceph", Name: "bedrock-volume-key"}
	keyRecordObject = client.ObjectKey{Namespace: "bedrock-system", Name: "bedrock-volume-key"}
)

func keyEnv(t *testing.T) client.Client {
	t.Helper()
	c, _ := StartTestEnv(t)
	for _, name := range []string{"rook-ceph", "bedrock-system"} {
		if err := c.Create(t.Context(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}); err != nil && !apierrors.IsAlreadyExists(err) {
			t.Fatal(err)
		}
	}
	createObjects(t, c, addOnBlockClass())
	return c
}

func volumeKey(t *testing.T, c client.Client) corev1.Secret {
	t.Helper()
	var secret corev1.Secret
	if err := c.Get(context.Background(), keyObject, &secret); err != nil {
		t.Fatal(err)
	}
	return secret
}

func deleteVolumeKey(t *testing.T, c client.Client) {
	t.Helper()
	secret := volumeKey(t, c)
	secret.Finalizers = nil
	if err := c.Update(context.Background(), &secret); err != nil {
		t.Fatal(err)
	}
	if err := c.Delete(context.Background(), &secret); err != nil {
		t.Fatal(err)
	}
}

func requireNoVolumeKey(t *testing.T, c client.Client) {
	t.Helper()
	if err := c.Get(context.Background(), keyObject, &corev1.Secret{}); !apierrors.IsNotFound(err) {
		t.Fatalf("there is a volume key: %v", err)
	}
}

func requireNoClass(t *testing.T, c client.Client, name string) {
	t.Helper()
	if err := c.Get(context.Background(), client.ObjectKey{Name: name}, &storagev1.StorageClass{}); !apierrors.IsNotFound(err) {
		t.Fatalf("there is a class %s: %v", name, err)
	}
}

func TestAnUnencryptedTypeMakesNoVolumeKey(t *testing.T) {
	c := keyEnv(t)
	createObjects(t, c, &bedrockstoragev1.VolumeType{ObjectMeta: metav1.ObjectMeta{Name: "open"}})
	requireTypeReason(t, reconcileVolumeType(t, c, "open"), "Ready")
	requireNoVolumeKey(t, c)
}

func TestTheVolumeKeyIsMadeOnce(t *testing.T) {
	c := keyEnv(t)
	createObjects(t, c, encryptedType("secret-a"), encryptedType("secret-b"))
	ready := reconcileVolumeType(t, c, "secret-a")
	requireTypeReason(t, ready, "Ready")

	key := volumeKey(t, c)
	passphrase := string(key.Data["encryptionPassphrase"])
	raw, err := base64.StdEncoding.DecodeString(passphrase)
	if err != nil || len(raw) != 32 {
		t.Fatalf("the passphrase is not 32 random bytes: %v", err)
	}
	if key.Immutable == nil || !*key.Immutable || len(key.Finalizers) != 1 || len(key.OwnerReferences) != 0 {
		t.Fatalf("the key is not protected: immutable %v finalizers %v owners %v", key.Immutable, key.Finalizers, key.OwnerReferences)
	}
	var record corev1.ConfigMap
	if err := c.Get(t.Context(), keyRecordObject, &record); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(passphrase))
	if record.Data["sha256"] != hex.EncodeToString(sum[:]) || record.Immutable == nil || !*record.Immutable {
		t.Fatalf("record %v immutable %v", record.Data, record.Immutable)
	}
	for _, text := range []string{ready.Status.Conditions[0].Message, record.Data["sha256"]} {
		if strings.Contains(text, passphrase) {
			t.Fatal("the key is outside its Secret")
		}
	}
	var class storagev1.StorageClass
	if err := c.Get(t.Context(), client.ObjectKey{Name: "vt-secret-a"}, &class); err != nil {
		t.Fatal(err)
	}
	if class.Parameters["encrypted"] != "true" || class.Parameters["encryptionKMSID"] != "bedrock-platform" || class.Parameters["pool"] != "bedrock-block" {
		t.Fatalf("parameters %v", class.Parameters)
	}

	requireTypeReason(t, reconcileVolumeType(t, c, "secret-b"), "Ready")
	reconcileVolumeType(t, c, "secret-a")
	if again := volumeKey(t, c); again.ResourceVersion != key.ResourceVersion {
		t.Fatal("the key was written again")
	}
}

func TestALostVolumeKeyIsReportedAndNotReplaced(t *testing.T) {
	c := keyEnv(t)
	createObjects(t, c, encryptedType("lost"))
	requireTypeReason(t, reconcileVolumeType(t, c, "lost"), "Ready")
	passphrase := volumeKey(t, c).Data["encryptionPassphrase"]
	deleteVolumeKey(t, c)

	status := reconcileVolumeType(t, c, "lost")
	requireTypeReason(t, status, "KeyMissing")
	if meta.IsStatusConditionTrue(status.Status.Conditions, commonv1.ConditionReady) {
		t.Fatal("a type without its key is ready")
	}
	requireNoVolumeKey(t, c)
	createObjects(t, c, encryptedType("late"))
	requireTypeReason(t, reconcileVolumeType(t, c, "late"), "KeyMissing")
	requireNoClass(t, c, "vt-late")
	requireNoVolumeKey(t, c)

	other := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: keyObject.Namespace, Name: keyObject.Name}, StringData: map[string]string{"encryptionPassphrase": "another"}}
	createObjects(t, c, other)
	requireTypeReason(t, reconcileVolumeType(t, c, "lost"), "KeyMissing")
	if key := volumeKey(t, c); len(key.Finalizers) != 0 {
		t.Fatal("the wrong key is protected")
	}
	if err := c.Delete(t.Context(), other); err != nil {
		t.Fatal(err)
	}

	createObjects(t, c, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: keyObject.Namespace, Name: keyObject.Name}, Data: map[string][]byte{"encryptionPassphrase": passphrase}})
	requireTypeReason(t, reconcileVolumeType(t, c, "lost"), "Ready")
	if back := volumeKey(t, c); back.Immutable == nil || !*back.Immutable || len(back.Finalizers) != 1 {
		t.Fatal("the key that came back is not protected")
	}
}

func TestEncryptedVolumesWithoutKeyOrRecordGetNoNewKey(t *testing.T) {
	c := keyEnv(t)
	size := corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")}
	createObjects(t, c, &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pv-restored"},
		Spec: corev1.PersistentVolumeSpec{
			Capacity: size, AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			PersistentVolumeSource: corev1.PersistentVolumeSource{CSI: &corev1.CSIPersistentVolumeSource{Driver: "rook-ceph.rbd.csi.ceph.com", VolumeHandle: "h", VolumeAttributes: map[string]string{"encrypted": "true"}}},
		},
	}, encryptedType("restored"))
	requireTypeReason(t, reconcileVolumeType(t, c, "restored"), "KeyMissing")
	requireNoVolumeKey(t, c)
}

// The disks of the adopted Ceph cluster open only with the key that they were
// made with, and nothing in the new cluster says that there is one.
func TestAClusterThatAdoptsCephMakesNoVolumeKey(t *testing.T) {
	c := keyEnv(t)
	createObjects(t, c, &platformv1.Cluster{
		ObjectMeta: metav1.ObjectMeta{Name: platformv1.ClusterName},
		Spec:       platformv1.ClusterSpec{API: platformv1.APISpec{VIP: "10.0.0.250"}, Storage: platformv1.ClusterStorageSpec{Adopt: adoptSpec()}},
	}, encryptedType("adopted"))
	requireTypeReason(t, reconcileVolumeType(t, c, "adopted"), "KeyMissing")
	requireNoVolumeKey(t, c)
	requireNoClass(t, c, "vt-adopted")

	createObjects(t, c, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: keyObject.Namespace, Name: keyObject.Name}, Data: map[string][]byte{"encryptionPassphrase": []byte("brought-back")}})
	requireTypeReason(t, reconcileVolumeType(t, c, "adopted"), "Ready")
}

func TestTheKeyOfTheAdministratorIsKept(t *testing.T) {
	c := keyEnv(t)
	createObjects(t, c, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: keyObject.Namespace, Name: keyObject.Name}, StringData: map[string]string{"other": "x"}}, encryptedType("mine"))
	requireTypeReason(t, reconcileVolumeType(t, c, "mine"), "KeyNotReady")
	requireNoClass(t, c, "vt-mine")
}

func TestTheVolumeKeyStays(t *testing.T) {
	c := keyEnv(t)
	ctx := t.Context()
	createObjects(t, c, encryptedType("guarded"))
	reconcileVolumeType(t, c, "guarded")
	applyManifest(t, ctx, c, filepath.Join("..", "..", "manifests", "90-bedrock", "volume-key-policy.yaml"))
	key := volumeKey(t, c)
	// The API server takes a moment to enforce a new policy.
	waitFor(t, func() bool { return apierrors.IsForbidden(c.Delete(ctx, key.DeepCopy(), client.DryRunAll)) })
	if err := c.Delete(ctx, key.DeepCopy()); !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), "docs/secrets-at-rest.md") {
		t.Errorf("an admin deletes the volume key: %v", err)
	}
	// A request for a collection has no name.
	if err := c.DeleteAllOf(ctx, &corev1.Secret{}, client.InNamespace(key.Namespace)); err == nil || !strings.Contains(err.Error(), "docs/secrets-at-rest.md") {
		t.Errorf("an admin deletes every Secret of the namespace: %v", err)
	}
	createObjects(t, c, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: "other", Labels: map[string]string{"group": "others"}}})
	if err := c.DeleteAllOf(ctx, &corev1.Secret{}, client.InNamespace(key.Namespace), client.MatchingLabels{"group": "others"}); err != nil {
		t.Errorf("an admin deletes other Secrets of the namespace: %v", err)
	}
	if live := volumeKey(t, c); !live.DeletionTimestamp.IsZero() {
		t.Error("the volume key is being deleted")
	}
	unprotected := key.DeepCopy()
	unprotected.Finalizers = nil
	if err := c.Update(ctx, unprotected); !apierrors.IsForbidden(err) {
		t.Errorf("an admin removes the finalizer of the volume key: %v", err)
	}
	labelled := key.DeepCopy()
	labelled.Labels = map[string]string{"mine": "yes"}
	if err := c.Update(ctx, labelled); err != nil {
		t.Errorf("an admin labels the volume key: %v", err)
	}
	wrong := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "bedrock-system", Name: keyObject.Name}}
	createObjects(t, c, wrong)
	if err := c.Delete(ctx, wrong); err != nil {
		t.Errorf("an admin deletes another Secret: %v", err)
	}
}

// The KMS that the classes name has to point ceph-csi at the Secret that the
// operator makes.
func TestCephCSIReadsTheVolumeKey(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "release", "values", "rook-csi.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var values struct {
		Drivers struct {
			RBD struct {
				Encryption struct {
					ConfigMapRef struct {
						Name string `json:"name"`
					} `json:"configMapRef"`
				} `json:"encryption"`
			} `json:"rbd"`
		} `json:"drivers"`
		ExtraDeploy []struct {
			Kind     string            `json:"kind"`
			Metadata metav1.ObjectMeta `json:"metadata"`
			Data     map[string]string `json:"data"`
		} `json:"extraDeploy"`
	}
	if err := yaml.Unmarshal(raw, &values); err != nil {
		t.Fatal(err)
	}
	name := values.Drivers.RBD.Encryption.ConfigMapRef.Name
	for _, object := range values.ExtraDeploy {
		if object.Kind != "ConfigMap" || object.Metadata.Name != name || object.Metadata.Namespace != "rook-ceph" {
			continue
		}
		var config map[string]map[string]string
		if err := json.Unmarshal([]byte(object.Data["config.json"]), &config); err != nil {
			t.Fatal(err)
		}
		want := map[string]string{"encryptionKMSType": "metadata", "secretName": "bedrock-volume-key", "secretNamespace": "rook-ceph"}
		if !maps.Equal(config["bedrock-platform"], want) {
			t.Fatalf("KMS %v", config)
		}
		return
	}
	t.Fatalf("no ConfigMap %q in the release", name)
}

func TestEncryptedTypeClassGolden(t *testing.T) {
	spec := encryptedType("secure").Spec
	spec.ErasureCoded = &bedrockstoragev1.ErasureCoding{DataChunks: 2, CodingChunks: 2}
	golden(t, "class-encrypted.yaml", []*unstructured.Unstructured{typeClass("secure", spec, *addOnBlockClass())})
}
