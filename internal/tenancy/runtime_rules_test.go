package tenancy

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// A fresh cluster has no container.runtime-class Setting and no ConfigMap. The
// runtime policies allow every pod while their parameter is missing, so the
// reconciler must write it without waiting for an event.
func TestRuntimeRulesWrittenWithoutSetting(t *testing.T) {
	c, cfg := startEnv(t)
	mustCreate(t, c, namespaceNamed(systemNamespace, nil))
	startManager(t, cfg, func(mgr ctrl.Manager) error {
		return (&RuntimeRulesReconciler{Client: mgr.GetClient()}).SetupWithManager(mgr)
	})
	var rules corev1.ConfigMap
	waitFor(t, func() bool {
		return c.Get(context.Background(), client.ObjectKey{Namespace: systemNamespace, Name: RuntimeRulesConfigMapName}, &rules) == nil
	})
	if got := rules.Data["runtimeClass"]; got != "kata" {
		t.Fatalf("runtimeClass = %q, want the default kata", got)
	}
}
