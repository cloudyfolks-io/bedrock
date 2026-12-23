package images

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/hostruntime"
)

func TestRegistryImagesTrustTheHostedRegistry(t *testing.T) {
	ctx := context.Background()
	c := startEnv(t)
	ensureNamespace(t, c, "bedrock-system", nil)
	tenantNamespace(t, c, "acme-web")
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "bedrock-system", Name: hostruntime.RegistriesSecret},
		Data:       map[string][]byte{hostruntime.RegistriesKey: []byte(`[{"Registry":"registry.test","CA":"pem"}]`)},
	}
	if err := c.Create(ctx, secret); err != nil {
		t.Fatal(err)
	}
	registryImage := func(name, ref, pullSecret string) Subject {
		return imageSubject(computev1.ImageSpec{Type: computev1.ImageTypeDisk, Source: computev1.ImageSource{Registry: &computev1.ImageRegistrySource{Image: ref, PullSecretRef: pullSecret}}}, name)
	}
	certOf := func(obj *unstructured.Unstructured, path ...string) string {
		value, _, _ := unstructured.NestedString(obj.Object, append(path, "registry", "certConfigMap")...)
		return value
	}
	configMap := func() (corev1.ConfigMap, error) {
		var cm corev1.ConfigMap
		err := c.Get(ctx, client.ObjectKey{Namespace: "acme-web", Name: RegistryCAConfigMap}, &cm)
		return cm, err
	}

	l := &loop{t: t, c: c}
	l.pass(registryImage("public", "quay.io/containerdisks/ubuntu:24.04", ""))
	if got := certOf(fetch(t, c, DataVolumeGVK, "acme-web", "public-import"), "spec", "source"); got != "" {
		t.Fatalf("another registry got the CA %q", got)
	}
	if _, err := configMap(); !apierrors.IsNotFound(err) {
		t.Fatalf("no image of the hosted registry, no ConfigMap: %v", err)
	}

	hosted := &loop{t: t, c: c}
	hosted.pass(registryImage("hosted", "registry.test/acme-web/disks/ubuntu:1", "login"))
	if got := certOf(fetch(t, c, DataVolumeGVK, "acme-web", "hosted-import"), "spec", "source"); got != RegistryCAConfigMap {
		t.Fatalf("certConfigMap %q", got)
	}
	if cm, err := configMap(); err != nil || cm.Data[AdditionalCAKey] != "pem" {
		t.Fatalf("ConfigMap %v %v", cm.Data, err)
	}

	scheduled := registryImage("scheduled", "registry.test/acme-web/disks/ubuntu:1", "")
	scheduled.Spec.Refresh = &computev1.ImageRefresh{Schedule: "0 3 * * *"}
	cron := &loop{t: t, c: c}
	cron.pass(scheduled)
	if got := certOf(fetch(t, c, DataImportCronGVK, "acme-web", "scheduled"), "spec", "template", "spec", "source"); got != RegistryCAConfigMap {
		t.Fatalf("certConfigMap of the cron %q", got)
	}

	if err := c.Delete(ctx, secret); err != nil {
		t.Fatal(err)
	}
	hosted.pass(registryImage("hosted", "registry.test/acme-web/disks/ubuntu:1", "login"))
	if _, err := configMap(); !apierrors.IsNotFound(err) {
		t.Fatalf("the ConfigMap goes with the CA: %v", err)
	}
}
