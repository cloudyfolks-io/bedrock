package registry

import (
	"reflect"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/cloudyfolks-io/bedrock/internal/host"
	"github.com/cloudyfolks-io/bedrock/internal/hostruntime"
)

func TestHostRegistriesFollowTheCertificate(t *testing.T) {
	ctx := t.Context()
	certificate := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: Namespace, Name: certificateSecret},
		Data:       map[string][]byte{"ca.crt": []byte("pem"), "tls.key": []byte("key")},
	}
	enabled := addon(true)
	cluster := fakeCluster(t, nil, enabled, setting(hostSetting, "registry.example.com"))
	reconciler := &HostConfigReconciler{Client: cluster}
	entries := func(wantRequeue bool) []host.Mirror {
		t.Helper()
		result, err := reconciler.Reconcile(ctx, ctrl.Request{})
		if err != nil {
			t.Fatal(err)
		}
		if got := result.RequeueAfter == pendingRequeue; got != wantRequeue {
			t.Fatalf("requeue after %s", result.RequeueAfter)
		}
		mirrors, err := hostruntime.Registries(ctx, cluster)
		if err != nil {
			t.Fatal(err)
		}
		return mirrors
	}
	if got := entries(true); len(got) != 0 {
		t.Fatalf("no certificate yet: %v", got)
	}
	if err := cluster.Create(ctx, certificate); err != nil {
		t.Fatal(err)
	}
	want := []host.Mirror{{Registry: "registry.example.com", CA: "pem"}}
	if got := entries(false); !reflect.DeepEqual(got, want) {
		t.Fatalf("entries %v", got)
	}

	// Let's Encrypt gives a certificate without ca.crt: nothing to trust.
	mode := setting("platform.tls-mode", "LetsEncrypt")
	if err := cluster.Create(ctx, mode); err != nil {
		t.Fatal(err)
	}
	delete(certificate.Data, "ca.crt")
	if err := cluster.Update(ctx, certificate); err != nil {
		t.Fatal(err)
	}
	if got := entries(false); len(got) != 0 {
		t.Fatalf("a public certificate needs no entry: %v", got)
	}
	if err := cluster.Delete(ctx, mode); err != nil {
		t.Fatal(err)
	}
	certificate.Data["ca.crt"] = []byte("pem")
	if err := cluster.Update(ctx, certificate); err != nil {
		t.Fatal(err)
	}
	if got := entries(false); !reflect.DeepEqual(got, want) {
		t.Fatalf("entries %v", got)
	}

	if err := cluster.Get(ctx, client.ObjectKeyFromObject(enabled), enabled); err != nil {
		t.Fatal(err)
	}
	enabled.Spec.Enabled = false
	if err := cluster.Update(ctx, enabled); err != nil {
		t.Fatal(err)
	}
	if got := entries(false); len(got) != 0 {
		t.Fatalf("a registry that is off gives no entry: %v", got)
	}
}
