package operator

import (
	"context"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/authn/apiserver"
	"github.com/cloudyfolks-io/bedrock/internal/release"
)

var bearerNow = time.Date(2027, 3, 1, 3, 0, 0, 0, time.UTC)

func rotationFiles(bearer string) map[string][]byte {
	return map[string][]byte{
		apiserver.AuthenticationFile: []byte("authentication"),
		apiserver.WebhookFile:        []byte("kubeconfig"),
		apiserver.TokenFile:          []byte(bearer),
	}
}

func rotationObjects(tokenData map[string][]byte, distributed string, hosts ...*platformv1.Host) []client.Object {
	meta := func(name string) metav1.ObjectMeta {
		return metav1.ObjectMeta{Namespace: release.SystemNamespace, Name: name, CreationTimestamp: metav1.NewTime(bearerNow.Add(-300 * 24 * time.Hour))}
	}
	files := rotationFiles(distributed)
	objects := []client.Object{
		&corev1.Secret{ObjectMeta: meta(apiserver.TokenSecretName), Data: tokenData},
		&corev1.ConfigMap{ObjectMeta: meta(apiserver.ConfigMapName), Data: map[string]string{apiserver.AuthenticationFile: "authentication"}},
		&corev1.Secret{ObjectMeta: meta(apiserver.SecretName), Data: map[string][]byte{apiserver.WebhookFile: files[apiserver.WebhookFile], apiserver.TokenFile: files[apiserver.TokenFile]}},
	}
	for _, host := range hosts {
		objects = append(objects, host)
	}
	return objects
}

func controllerHost(name, bearer string, written time.Duration) *platformv1.Host {
	at := metav1.NewTime(bearerNow.Add(-written))
	return &platformv1.Host{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       platformv1.HostSpec{Roles: []string{platformv1.RoleControlPlane}},
		Status:     platformv1.HostStatus{Authn: &platformv1.AuthnFilesStatus{Hash: apiserver.Hash(rotationFiles(bearer)), WrittenAt: &at}},
	}
}

func reconciledToken(t *testing.T, objects []client.Object) (corev1.Secret, time.Duration) {
	t.Helper()
	c := fake.NewClientBuilder().WithScheme(newTestScheme(t)).WithObjects(objects...).Build()
	r := &HostReconciler{Client: c, APIReader: c}
	requeue, err := r.reconcileWebhookToken(context.Background(), bearerNow)
	if err != nil {
		t.Fatal(err)
	}
	var secret corev1.Secret
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: release.SystemNamespace, Name: apiserver.TokenSecretName}, &secret); err != nil {
		t.Fatal(err)
	}
	return secret, requeue
}

func TestWebhookTokenChangesWithACertificateGrant(t *testing.T) {
	granted := controllerHost("a", "old-bearer", time.Hour)
	granted.Annotations = map[string]string{platformv1.AnnotationCertificateRenew: bearerNow.Format(time.RFC3339)}
	secret, requeue := reconciledToken(t, rotationObjects(map[string][]byte{WebhookTokenKey: []byte("old-bearer")}, "old-bearer", granted))
	if string(secret.Data[WebhookPreviousTokenKey]) != "old-bearer" || len(secret.Data[WebhookTokenKey]) != webhookTokenLength || string(secret.Data[WebhookTokenKey]) == "old-bearer" || requeue == 0 {
		t.Fatalf("token %q previous %q requeue %s", secret.Data[WebhookTokenKey], secret.Data[WebhookPreviousTokenKey], requeue)
	}
	if secret.Annotations[annotationWebhookTokenChanged] != bearerNow.Format(time.RFC3339) {
		t.Fatalf("annotations %v", secret.Annotations)
	}
}

func TestWebhookTokenStaysWithoutAGrantAndWithinAMonth(t *testing.T) {
	granted := controllerHost("a", "old-bearer", time.Hour)
	granted.Annotations = map[string]string{platformv1.AnnotationCertificateRenew: bearerNow.Format(time.RFC3339)}
	recent := rotationObjects(map[string][]byte{WebhookTokenKey: []byte("old-bearer")}, "old-bearer", granted)
	recent[0].SetAnnotations(map[string]string{annotationWebhookTokenChanged: bearerNow.Add(-48 * time.Hour).Format(time.RFC3339)})
	for name, objects := range map[string][]client.Object{
		"no grant":             rotationObjects(map[string][]byte{WebhookTokenKey: []byte("old-bearer")}, "old-bearer", controllerHost("a", "old-bearer", time.Hour)),
		"changed two days ago": recent,
	} {
		secret, _ := reconciledToken(t, objects)
		if string(secret.Data[WebhookTokenKey]) != "old-bearer" || len(secret.Data[WebhookPreviousTokenKey]) != 0 {
			t.Fatalf("%s: %v", name, secret.Data)
		}
	}
}

func TestPreviousWebhookTokenStaysUntilEveryControllerHoldsTheNewOne(t *testing.T) {
	changing := func() map[string][]byte {
		return map[string][]byte{WebhookTokenKey: []byte("new-bearer"), WebhookPreviousTokenKey: []byte("old-bearer")}
	}
	done := controllerHost("a", "new-bearer", 10*time.Minute)
	pending := controllerHost("b", "new-bearer", 10*time.Minute)
	pending.Status.Authn.WebhookRestartPending = true
	silent := controllerHost("b", "new-bearer", 10*time.Minute)
	silent.Status.Authn = nil
	cases := []struct {
		name        string
		distributed string
		hosts       []*platformv1.Host
		retired     bool
	}{
		{"every controller holds it", "new-bearer", []*platformv1.Host{done, controllerHost("b", "new-bearer", 6*time.Minute)}, true},
		{"one still holds the old file", "new-bearer", []*platformv1.Host{done, controllerHost("b", "old-bearer", time.Hour)}, false},
		{"one wrote it just now", "new-bearer", []*platformv1.Host{done, controllerHost("b", "new-bearer", time.Minute)}, false},
		{"one waits for a restart", "new-bearer", []*platformv1.Host{done, pending}, false},
		{"one reports nothing", "new-bearer", []*platformv1.Host{done, silent}, false},
		{"not distributed yet", "old-bearer", []*platformv1.Host{controllerHost("a", "old-bearer", time.Hour)}, false},
		{"no controller", "new-bearer", nil, false},
	}
	for _, tc := range cases {
		hosts := make([]*platformv1.Host, 0, len(tc.hosts))
		for _, host := range tc.hosts {
			hosts = append(hosts, host.DeepCopy())
		}
		secret, requeue := reconciledToken(t, rotationObjects(changing(), tc.distributed, hosts...))
		if retired := len(secret.Data[WebhookPreviousTokenKey]) == 0; retired != tc.retired {
			t.Errorf("%s: retired %v", tc.name, retired)
		}
		if !tc.retired && requeue == 0 {
			t.Errorf("%s: a change in progress must be checked again", tc.name)
		}
	}
}
