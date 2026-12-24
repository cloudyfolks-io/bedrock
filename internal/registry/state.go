package registry

import (
	"context"
	"encoding/json"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	ktypes "k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Beside the marks, the state holds where the garbage collection is, and
// whether the gate refuses writes. No key can be a UID.
const (
	collectionKey = "collection"
	writesKey     = "writes"
	writesBlocked = "blocked"
	// capKey is the quota that the bucket got last.
	capKey = "cap"
)

func patchState(ctx context.Context, c client.Client, uid ktypes.UID, value any) error {
	return mergeState(ctx, c, map[string]any{string(uid): value})
}

// mergeState sets keys of the state; a nil value removes its key.
func mergeState(ctx context.Context, c client.Client, data map[string]any) error {
	patch, err := json.Marshal(map[string]any{"data": data})
	if err != nil {
		return err
	}
	state := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: Namespace, Name: StateConfigMap}}
	return c.Patch(ctx, state, client.RawPatch(ktypes.MergePatchType, patch))
}

// MarkWritten records a write to a Registry, so the operator reads it again.
// It writes no object of a tenant.
func MarkWritten(c client.Client) func(context.Context, ktypes.UID) error {
	return func(ctx context.Context, uid ktypes.UID) error {
		return patchState(ctx, c, uid, time.Now().UTC().Format(time.RFC3339Nano))
	}
}

// WritesBlocked says whether the gate refuses writes now.
func WritesBlocked(c client.Reader) func(context.Context) (bool, error) {
	return func(ctx context.Context) (bool, error) {
		var state corev1.ConfigMap
		if err := c.Get(ctx, client.ObjectKey{Namespace: Namespace, Name: StateConfigMap}, &state); err != nil {
			return false, client.IgnoreNotFound(err)
		}
		return state.Data[writesKey] == writesBlocked, nil
	}
}

// GateCache is what the gate keeps of the registry namespace: its Secrets, and
// of its ConfigMaps only the state, which is all that it may read.
func GateCache() map[client.Object]cache.ByObject {
	return map[client.Object]cache.ByObject{
		&corev1.Secret{}: {Namespaces: map[string]cache.Config{Namespace: {}}},
		&corev1.ConfigMap{}: {Namespaces: map[string]cache.Config{Namespace: {
			FieldSelector: fields.OneTermEqualSelector("metadata.name", StateConfigMap),
		}}},
	}
}

// forgetChange removes the mark of a Registry that goes.
func forgetChange(ctx context.Context, c client.Client, uid ktypes.UID) error {
	return client.IgnoreNotFound(patchState(ctx, c, uid, nil))
}
