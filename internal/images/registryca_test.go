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
	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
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

	if err := c.Delete(ctx, secret); err != nil {
		t.Fatal(err)
	}
	hosted.pass(registryImage("hosted", "registry.test/acme-web/disks/ubuntu:1", "login"))
	if _, err := configMap(); !apierrors.IsNotFound(err) {
		t.Fatalf("the ConfigMap goes with the CA: %v", err)
	}
}

// CDI takes no change of a DataVolume, so an import that started without the
// CA, or with one that is gone, is made again.
func TestAnUnfinishedImportFollowsTheRegistryCA(t *testing.T) {
	ctx := context.Background()
	c := startEnv(t)
	tenantNamespace(t, c, "acme-late")
	if err := client.IgnoreAlreadyExists(c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "bedrock-system"}})); err != nil {
		t.Fatal(err)
	}
	s := imageSubject(computev1.ImageSpec{Type: computev1.ImageTypeDisk, Source: computev1.ImageSource{Registry: &computev1.ImageRegistrySource{Image: "registry.test/acme-late/disks/ubuntu:1", PullSecretRef: "login"}}}, "late")
	s.Namespace = "acme-late"
	l := &loop{t: t, c: c}
	cert := func() string {
		l.pass(s)
		value, _, _ := unstructured.NestedString(fetch(t, c, DataVolumeGVK, "acme-late", "late-import").Object, "spec", "source", "registry", "certConfigMap")
		return value
	}
	replaced := func() {
		if plan := l.pass(s); plan.Result.Reason != ReasonSourceChanged || !isGone(c, DataVolumeGVK, "acme-late", "late-import") {
			t.Fatalf("the import stays: %+v", plan.Result)
		}
	}
	if got := cert(); got != "" {
		t.Fatalf("certConfigMap %q", got)
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "bedrock-system", Name: hostruntime.RegistriesSecret},
		Data:       map[string][]byte{hostruntime.RegistriesKey: []byte(`[{"Registry":"registry.test","CA":"pem"}]`)},
	}
	if err := c.Create(ctx, secret); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Delete(ctx, secret) })
	replaced()
	if got := cert(); got != RegistryCAConfigMap {
		t.Fatalf("certConfigMap %q", got)
	}
	if err := c.Delete(ctx, secret); err != nil {
		t.Fatal(err)
	}
	replaced()
	if got := cert(); got != "" {
		t.Fatalf("certConfigMap %q", got)
	}
}

func TestAScheduledImageOfTheHostedRegistryIsRefused(t *testing.T) {
	ctx := context.Background()
	c := startEnv(t)
	tenantNamespace(t, c, "acme-cron")
	setting := &platformv1.Setting{ObjectMeta: metav1.ObjectMeta{Name: "registry.host"}, Spec: platformv1.SettingSpec{Value: "registry.test"}}
	s := imageSubject(computev1.ImageSpec{
		Type:    computev1.ImageTypeDisk,
		Source:  computev1.ImageSource{Registry: &computev1.ImageRegistrySource{Image: "registry.test/acme-cron/disks/ubuntu:1", PullSecretRef: "login"}},
		Refresh: &computev1.ImageRefresh{Schedule: "0 3 * * *"},
	}, "nightly")
	s.Namespace = "acme-cron"
	l := &loop{t: t, c: c}
	l.pass(s)
	fetch(t, c, DataImportCronGVK, "acme-cron", "nightly")
	if err := c.Create(ctx, setting); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Delete(ctx, setting) })
	plan := l.pass(s)
	if plan.Result.Phase != computev1.ImagePhaseFailed || plan.Result.Reason != ReasonScheduleNotSupported || !isGone(c, DataImportCronGVK, "acme-cron", "nightly") {
		t.Fatalf("plan %+v", plan.Result)
	}
}

func TestADataImportCronNamesNoRegistryCA(t *testing.T) {
	s := imageSubject(computev1.ImageSpec{
		Type:    computev1.ImageTypeDisk,
		Source:  computev1.ImageSource{Registry: &computev1.ImageRegistrySource{Image: "registry.test/a/b:1"}},
		Refresh: &computev1.ImageRefresh{Schedule: "0 3 * * *"},
	}, "nightly")
	s.RegistryCA = true
	if value, found, _ := unstructured.NestedString(DataImportCron(s).Object, "spec", "template", "spec", "source", "registry", "certConfigMap"); found {
		t.Fatalf("certConfigMap %q", value)
	}
}
