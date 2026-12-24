package operator

import (
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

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
