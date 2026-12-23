package release

import (
	"path"
	"reflect"
	"slices"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/cloudyfolks-io/bedrock/internal/authn/factor"
)

func TestAuthnHasAClientCertificateForFactorProviders(t *testing.T) {
	certificate := findObject(t, authnManifest(t, "60-certificate.yaml"), "Certificate", "bedrock-authn-factor-client")
	spec, _, _ := unstructured.NestedMap(certificate.Object, "spec")
	if got := stringsOf(spec["usages"]); !slices.Equal(got, []string{"digital signature", "client auth"}) {
		t.Errorf("usages %v", got)
	}
	if got := stringsOf(spec["dnsNames"]); !slices.Equal(got, []string{"factor-client.bedrock-authn.bedrock-system.svc"}) {
		t.Errorf("dnsNames %v", got)
	}
	issuer, _, _ := unstructured.NestedString(certificate.Object, "spec", "issuerRef", "name")
	secret, _, _ := unstructured.NestedString(certificate.Object, "spec", "secretName")
	if issuer != "bedrock-ca" || secret != "bedrock-authn-factor-client" {
		t.Errorf("issuer %q, secret %q", issuer, secret)
	}

	var deployment appsv1.Deployment
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(authnManifest(t, "30-deployment.yaml")[0].Object, &deployment); err != nil {
		t.Fatal(err)
	}
	pod := deployment.Spec.Template.Spec
	optional := true
	want := corev1.Volume{Name: "factor-client", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: secret, Optional: &optional}}}
	if !slices.ContainsFunc(pod.Volumes, func(v corev1.Volume) bool { return reflect.DeepEqual(v, want) }) {
		t.Errorf("no optional volume of %s: authn must start without the certificate", secret)
	}
	// A subPath mount never sees a renewed certificate.
	mount := corev1.VolumeMount{Name: "factor-client", MountPath: path.Clean(factor.CertDir), ReadOnly: true}
	if !slices.ContainsFunc(pod.Containers[0].VolumeMounts, func(m corev1.VolumeMount) bool { return reflect.DeepEqual(m, mount) }) {
		t.Errorf("no mount at %s", factor.CertDir)
	}
}

func TestAuthnReadsFactorProvidersAndNothingMore(t *testing.T) {
	var verbs []string
	for _, obj := range authnManifest(t, "10-rbac.yaml") {
		for _, rule := range rulesOf(obj) {
			if slices.Contains(rule.resources, "factorproviders") {
				if obj.GetKind() != "Role" {
					t.Errorf("%s grants factorproviders outside bedrock-system", obj.GetKind())
				}
				verbs = append(verbs, rule.verbs...)
			}
		}
	}
	if !slices.Equal(verbs, []string{"get", "list", "watch"}) {
		t.Errorf("verbs on factorproviders: %v", verbs)
	}
}
