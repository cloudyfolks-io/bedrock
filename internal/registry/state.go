package registry

import (
	"context"
	"encoding/json"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ktypes "k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func patchState(ctx context.Context, c client.Client, uid ktypes.UID, value any) error {
	patch, err := json.Marshal(map[string]any{"data": map[ktypes.UID]any{uid: value}})
	if err != nil {
		return err
	}
	state := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: Namespace, Name: StateConfigMap}}
	return c.Patch(ctx, state, client.RawPatch(ktypes.MergePatchType, patch))
}

// forgetChange removes the mark of a Registry that goes.
func forgetChange(ctx context.Context, c client.Client, uid ktypes.UID) error {
	return client.IgnoreNotFound(patchState(ctx, c, uid, nil))
}
