package registry

import (
	"encoding/base64"
	"reflect"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	registryv1 "github.com/cloudyfolks-io/bedrock/api/registry/v1alpha1"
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

func TestHostRegistriesFollowTheMirrors(t *testing.T) {
	ctx := t.Context()
	ready := func(mirror *registryv1.RegistryMirror) *registryv1.RegistryMirror {
		mirror.Status.Conditions = []metav1.Condition{{Type: commonv1.ConditionReady, Status: metav1.ConditionTrue, Reason: reasonReady}}
		return mirror
	}
	open := ready(mirrorObject("public", "registry.example.com/mirrors/public", false, false))
	cluster := fakeCluster(t, nil, addon(true), setting(hostSetting, "registry.example.com"),
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: Namespace, Name: certificateSecret}, Data: map[string][]byte{"ca.crt": []byte("pem")}},
		&platformv1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: platformv1.ClusterName}, Spec: platformv1.ClusterSpec{Registry: platformv1.RegistrySpec{Mirror: "https://m.example"}}},
		ready(mirrorObject("private", "registry.example.com/mirrors/private", true, false)),
		ready(mirrorObject("team", "registry.example.com/mirrors/team", true, true)),
		mirrorObject("starting", "registry.example.com/mirrors/starting", false, false))
	reconciler := &HostConfigReconciler{Client: cluster}
	entries := func() []host.Mirror {
		t.Helper()
		if _, err := reconciler.Reconcile(ctx, ctrl.Request{}); err != nil {
			t.Fatal(err)
		}
		mirrors, err := hostruntime.Registries(ctx, cluster)
		if err != nil {
			t.Fatal(err)
		}
		return mirrors
	}
	trusted := host.Mirror{Registry: "registry.example.com", CA: "pem"}
	entry := func(name string) host.Mirror {
		return host.Mirror{
			Registry: name + ".example.com", Endpoint: "https://registry.example.com/v2/mirrors/" + name,
			Authorization: "Basic " + base64.StdEncoding.EncodeToString([]byte(MirrorHostsUser+":pw")), CA: "pem", Fallback: "https://m.example",
		}
	}
	// Without the password of the Hosts no mirror lets them in.
	if got := entries(); !reflect.DeepEqual(got, []host.Mirror{trusted}) {
		t.Fatalf("entries %+v", got)
	}
	if err := cluster.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: Namespace, Name: MirrorHostsSecret}, Data: map[string][]byte{MirrorHostsKey: []byte("pw")}}); err != nil {
		t.Fatal(err)
	}
	if err := cluster.Create(ctx, open); err != nil {
		t.Fatal(err)
	}
	if got := entries(); !reflect.DeepEqual(got, []host.Mirror{trusted, entry("public"), entry("team")}) {
		t.Fatalf("entries %+v", got)
	}
	if err := cluster.Delete(ctx, open); err != nil {
		t.Fatal(err)
	}
	if got := entries(); !reflect.DeepEqual(got, []host.Mirror{trusted, entry("team")}) {
		t.Fatalf("entries after a mirror went: %+v", got)
	}
}
