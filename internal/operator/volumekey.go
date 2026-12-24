package operator

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"slices"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/release"
)

const (
	// volumeKeyName names the Secret with the platform key in rook-ceph, and
	// the record in bedrock-system that says which key was made. ceph-csi reads
	// the Secret by the KMS in release/values/rook-csi.yaml.
	volumeKeyName      = "bedrock-volume-key"
	volumeKeyField     = "encryptionPassphrase"
	volumeKeyDigest    = "sha256"
	volumeKMSID        = "bedrock-platform"
	finalizerVolumeKey = "bedrock.cloudyfolks.io/volume-key"

	reasonKeyNotReady = "KeyNotReady"
	reasonKeyMissing  = "KeyMissing"
)

// ensureVolumeKey makes the platform key when there never was one and reports
// a key that is gone. It never writes another key over one, and nothing
// deletes it. No message and no error of it holds the key. A cluster that
// adopts Ceph makes none: the Ceph disks may need the key of the cluster
// that is gone, and nothing here says so.
func ensureVolumeKey(ctx context.Context, c client.Client) (poolWait, error) {
	var record corev1.ConfigMap
	err := c.Get(ctx, client.ObjectKey{Namespace: release.SystemNamespace, Name: volumeKeyName}, &record)
	if client.IgnoreNotFound(err) != nil {
		return poolWait{}, fmt.Errorf("read the record of the volume key: %w", err)
	}
	recorded := err == nil

	var secret corev1.Secret
	err = c.Get(ctx, client.ObjectKey{Namespace: storageNamespace, Name: volumeKeyName}, &secret)
	switch {
	case apierrors.IsNotFound(err):
		if !recorded {
			recorded, err = encryptedVolumesExist(ctx, c)
			if err != nil {
				return poolWait{}, err
			}
		}
		if recorded {
			return poolHeld(reasonKeyMissing, "the volume key is gone: bring back the Secret %s/%s, see docs/secrets-at-rest.md", storageNamespace, volumeKeyName), nil
		}
		var cluster platformv1.Cluster
		if err := c.Get(ctx, client.ObjectKey{Name: platformv1.ClusterName}, &cluster); client.IgnoreNotFound(err) != nil {
			return poolWait{}, fmt.Errorf("read the cluster: %w", err)
		}
		if cluster.Spec.Storage.Adopt != nil {
			return poolHeld(reasonKeyMissing, "the cluster adopts a Ceph cluster and makes no volume key: create the Secret %s/%s, see docs/secrets-at-rest.md", storageNamespace, volumeKeyName), nil
		}
		made, err := newVolumeKey()
		if err != nil {
			return poolWait{}, err
		}
		if err := c.Create(ctx, made); err != nil {
			// The reason only: an error of the API server can quote the object.
			return poolWait{}, fmt.Errorf("create the volume key: %s", apierrors.ReasonForError(err))
		}
		secret = *made
	case err != nil:
		return poolWait{}, fmt.Errorf("read the volume key: %s", apierrors.ReasonForError(err))
	}

	// ceph-csi takes stringData and data alike; the API server keeps data.
	passphrase := secret.Data[volumeKeyField]
	switch {
	case len(passphrase) == 0:
		return poolHeld(reasonKeyNotReady, "the Secret %s/%s has no %s", storageNamespace, volumeKeyName, volumeKeyField), nil
	case record.Data != nil && record.Data[volumeKeyDigest] != digestOf(passphrase):
		return poolHeld(reasonKeyMissing, "the Secret %s/%s holds another key than the volumes were made with, see docs/secrets-at-rest.md", storageNamespace, volumeKeyName), nil
	case !secret.DeletionTimestamp.IsZero():
		return poolHeld(reasonKeyNotReady, "the Secret %s/%s is being deleted: export the key now, see docs/secrets-at-rest.md", storageNamespace, volumeKeyName), nil
	}
	if err := protectVolumeKey(ctx, c, &secret); err != nil {
		return poolWait{}, err
	}
	if record.Data != nil {
		return poolWait{}, nil
	}
	// The record comes before the first class that uses the key, so a key that
	// protects a volume is always recorded.
	err = c.Create(ctx, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: release.SystemNamespace, Name: volumeKeyName},
		Immutable:  ptr.To(true),
		Data:       map[string]string{volumeKeyDigest: digestOf(passphrase)},
	})
	if err != nil {
		return poolWait{}, fmt.Errorf("record the volume key: %w", err)
	}
	return poolWait{}, nil
}

func newVolumeKey() (*corev1.Secret, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return nil, fmt.Errorf("make the volume key: %w", err)
	}
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: storageNamespace, Name: volumeKeyName, Finalizers: []string{finalizerVolumeKey}},
		Immutable:  ptr.To(true),
		Data:       map[string][]byte{volumeKeyField: []byte(base64.StdEncoding.EncodeToString(raw))},
	}, nil
}

// protectVolumeKey also protects a key that an administrator brought back.
func protectVolumeKey(ctx context.Context, c client.Client, secret *corev1.Secret) error {
	added := controllerutil.AddFinalizer(secret, finalizerVolumeKey)
	if !added && ptr.Deref(secret.Immutable, false) {
		return nil
	}
	secret.Immutable = ptr.To(true)
	if err := c.Update(ctx, secret); err != nil {
		return fmt.Errorf("protect the volume key: %s", apierrors.ReasonForError(err))
	}
	return nil
}

// encryptedVolumesExist finds volumes that a key protects although there is no
// record of it, as after a restore of a part of etcd.
func encryptedVolumesExist(ctx context.Context, c client.Reader) (bool, error) {
	var volumes corev1.PersistentVolumeList
	if err := c.List(ctx, &volumes); err != nil {
		return false, err
	}
	return slices.ContainsFunc(volumes.Items, func(v corev1.PersistentVolume) bool {
		return v.Spec.CSI != nil && v.Spec.CSI.VolumeAttributes["encrypted"] == "true"
	}), nil
}

func digestOf(passphrase []byte) string {
	sum := sha256.Sum256(passphrase)
	return hex.EncodeToString(sum[:])
}
