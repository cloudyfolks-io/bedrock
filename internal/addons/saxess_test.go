package addons

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	sigyaml "sigs.k8s.io/yaml"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
)

func saxessFacts(settings map[string]string) Facts {
	values := map[string]string{"platform.host": "cloud.example.com", "platform.tls-mode": "SelfSigned"}
	for key, value := range settings {
		values[key] = value
	}
	return Facts{Settings: values, CertManagerReady: true}
}

func TestSAxessCheck(t *testing.T) {
	long := strings.Repeat("a", 60) + "." + strings.Repeat("b", 60) + ".example.com"
	for name, test := range map[string]struct {
		settings map[string]string
		reason   string
	}{
		"default address":               {nil, "Passed"},
		"own address":                   {map[string]string{"saxess.host": "phone.example.org"}, "Passed"},
		"no platform host":              {map[string]string{"platform.host": ""}, "HostNotSet"},
		"the platform host":             {map[string]string{"saxess.host": "cloud.example.com"}, "HostNotAllowed"},
		"the sign-in host":              {map[string]string{"saxess.host": "sso.cloud.example.com"}, "HostNotAllowed"},
		"the console host":              {map[string]string{"saxess.host": "console.cloud.example.com"}, "HostNotAllowed"},
		"the API host":                  {map[string]string{"saxess.host": "api.cloud.example.com"}, "HostNotAllowed"},
		"the upload host":               {map[string]string{"saxess.host": "upload.cloud.example.com"}, "HostNotAllowed"},
		"the registry host":             {map[string]string{"registry.host": "r.example.com", "saxess.host": "r.example.com"}, "HostNotAllowed"},
		"the cache host":                {map[string]string{"registry.cache-host": "c.example.com", "saxess.host": "c.example.com"}, "HostNotAllowed"},
		"the object storage host":       {map[string]string{"objectstorage.public-host": "s3.example.com", "saxess.host": "s3.example.com"}, "HostNotAllowed"},
		"a bucket name of the store":    {map[string]string{"objectstorage.public-aliases": "a.example.com, s3.example.com", "saxess.host": "x.s3.example.com"}, "HostNotAllowed"},
		"the default below the store":   {map[string]string{"objectstorage.public-host": "saxess.cloud.example.com"}, "HostNotAllowed"},
		"too long for the account page": {map[string]string{"saxess.host": long}, "HostNotAllowed"},
		"upper case":                    {map[string]string{"saxess.host": "SSO.cloud.example.com"}, "HostNotAllowed"},
		"trailing dot":                  {map[string]string{"saxess.host": "sso.cloud.example.com."}, "HostNotAllowed"},
		"a URL":                         {map[string]string{"saxess.host": "https://phone.example.com"}, "HostNotAllowed"},
		"a path":                        {map[string]string{"saxess.host": "phone.example.com/app"}, "HostNotAllowed"},
		"a port":                        {map[string]string{"saxess.host": "phone.example.com:8444"}, "HostNotAllowed"},
	} {
		verdict := SAxessCheck(saxessFacts(test.settings))
		if verdict.Reason != test.reason || verdict.Message == "" {
			t.Errorf("%s: %+v", name, verdict)
		}
		// A bad setting changes nothing: the add-on of yesterday keeps running.
		if passed := test.reason == "Passed"; (verdict.State == VerdictPassed) != passed || verdict.State == VerdictFailed {
			t.Errorf("%s: state %s", name, verdict.State)
		}
	}
	facts := saxessFacts(nil)
	facts.CertManagerReady = false
	if verdict := SAxessCheck(facts); verdict.Reason != "CertManagerNotReady" || verdict.State != VerdictUnknown {
		t.Errorf("without cert-manager: %+v", verdict)
	}
}

func renderedSAxess(t *testing.T, settings map[string]string) []*unstructured.Unstructured {
	t.Helper()
	def, ok := Lookup(SAxess)
	if !ok {
		t.Fatal("no saxess definition")
	}
	values := saxessFacts(settings).Settings
	vars, err := def.Vars(nil, values)
	if err != nil {
		t.Fatal(err)
	}
	objects, err := Render(SAxess, testBundle.AddonObjects(SAxess), vars)
	if err != nil {
		t.Fatal(err)
	}
	return def.Adjust(values, objects)
}

func TestSAxessRendersTheAddressAndTheIssuer(t *testing.T) {
	for name, test := range map[string]struct {
		settings     map[string]string
		host, issuer string
	}{
		"default":     {nil, "saxess.cloud.example.com", "bedrock-ca"},
		"own address": {map[string]string{"saxess.host": "phone.example.org", "platform.tls-mode": "LetsEncrypt"}, "phone.example.org", "letsencrypt"},
	} {
		objects := renderedSAxess(t, test.settings)
		certificate := find(t, objects, "Certificate", "saxess-public")
		hosts, _, _ := unstructured.NestedStringSlice(certificate.Object, "spec", "dnsNames")
		issuer, _, _ := unstructured.NestedString(certificate.Object, "spec", "issuerRef", "name")
		if len(hosts) != 1 || hosts[0] != test.host || issuer != test.issuer {
			t.Errorf("%s: certificate %v of %s", name, hosts, issuer)
		}
		route := find(t, objects, "IngressRoute", "saxess")
		routes, _, _ := unstructured.NestedSlice(route.Object, "spec", "routes")
		if match := routes[0].(map[string]any)["match"].(string); !strings.HasPrefix(match, "Host(`"+test.host+"`) && (") {
			t.Errorf("%s: match %s", name, match)
		}
		if secret, _, _ := unstructured.NestedString(route.Object, "spec", "tls", "secretName"); secret != "saxess-public-tls" {
			t.Errorf("%s: route secret %q", name, secret)
		}
		args := firstContainer(t, find(t, objects, "Deployment", "saxess"))["args"].([]any)
		if args[2] != "--public-url=https://"+test.host {
			t.Errorf("%s: args %v", name, args)
		}
	}
}

func TestSAxessUsesThePlatformCertificateInCustomMode(t *testing.T) {
	objects := renderedSAxess(t, map[string]string{"platform.tls-mode": "Custom"})
	for _, obj := range objects {
		if obj.GetKind() == "Certificate" && obj.GetName() == "saxess-public" {
			t.Error("the public certificate stays in Custom mode")
		}
	}
	find(t, objects, "Certificate", "saxess-tls")
	tls, found, _ := unstructured.NestedMap(find(t, objects, "IngressRoute", "saxess").Object, "spec", "tls")
	if !found || len(tls) != 0 {
		t.Errorf("route tls %v", tls)
	}
}

func certManagerReady(t *testing.T, c client.Client) {
	t.Helper()
	ctx := context.Background()
	if err := c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "cert-manager"}}); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatal(err)
	}
	for _, name := range []string{"cert-manager", "cert-manager-webhook"} {
		labels := map[string]string{"app": name}
		deployment := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Namespace: "cert-manager", Name: name},
			Spec: appsv1.DeploymentSpec{Selector: &metav1.LabelSelector{MatchLabels: labels}, Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: name, Image: "x"}}},
			}},
		}
		if err := c.Create(ctx, deployment); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Delete(ctx, deployment) })
		deployment.Status = appsv1.DeploymentStatus{ObservedGeneration: deployment.Generation, Replicas: 1, ReadyReplicas: 1, UpdatedReplicas: 1, AvailableReplicas: 1,
			Conditions: []appsv1.DeploymentCondition{{Type: appsv1.DeploymentAvailable, Status: corev1.ConditionTrue}}}
		if err := c.Status().Update(ctx, deployment); err != nil {
			t.Fatal(err)
		}
	}
}

// operatorClient has the rights of the committed role of the operator only.
func operatorClient(t *testing.T) client.Client {
	t.Helper()
	ctx := context.Background()
	admin := newClient(t)
	raw, err := os.ReadFile(filepath.Join("..", "..", "manifests", "90-bedrock", "operator-rbac.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var role rbacv1.ClusterRole
	if err := sigyaml.Unmarshal(raw, &role); err != nil {
		t.Fatal(err)
	}
	role.ObjectMeta = metav1.ObjectMeta{Name: "addons-test-operator"}
	binding := &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: role.Name},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: role.Name},
		Subjects:   []rbacv1.Subject{{Kind: "User", APIGroup: rbacv1.GroupName, Name: role.Name}},
	}
	for _, obj := range []client.Object{&role, binding} {
		if err := admin.Create(ctx, obj); err != nil && !apierrors.IsAlreadyExists(err) {
			t.Fatal(err)
		}
	}
	return impersonate(t, role.Name)
}

func impersonate(t *testing.T, user string) client.Client {
	t.Helper()
	cfg := rest.CopyConfig(testConfig)
	cfg.Impersonate = rest.ImpersonationConfig{UserName: user}
	c, err := client.New(cfg, client.Options{Scheme: testScheme})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestSAxessEnableAppliesAndDisableKeepsTheState(t *testing.T) {
	r, admin := newFixture(t)
	ctx := context.Background()
	operator := operatorClient(t)
	r.Client, r.Reader = operator, operator
	certManagerReady(t, admin)
	setSetting(t, admin, "platform.host", "cloud.example.com")
	createAddon(t, admin, SAxess, true, "")

	// The role of the operator covers every object of the add-on.
	runReconcile(t, r, SAxess)
	if ready := condition(t, admin, SAxess, conditionReady); ready.Reason != "Progressing" {
		t.Fatalf("after enable: %+v", ready)
	}
	for _, obj := range testBundle.AddonObjects(SAxess) {
		live := &unstructured.Unstructured{}
		live.SetGroupVersionKind(obj.GroupVersionKind())
		if err := admin.Get(ctx, client.ObjectKeyFromObject(obj), live); err != nil {
			t.Errorf("%s %s is not applied: %v", obj.GetKind(), obj.GetName(), err)
		}
	}

	in := client.InNamespace(SAxessNamespace)
	var deployment appsv1.Deployment
	if err := admin.Get(ctx, client.ObjectKey{Namespace: SAxessNamespace, Name: "saxess"}, &deployment); err != nil {
		t.Fatal(err)
	}
	state := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: SAxessNamespace, Name: "saxess-state"}}
	other := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: SAxessNamespace, Name: "saxess-tls"}}
	addon := impersonate(t, "system:serviceaccount:saxess:saxess")
	for _, secret := range []*corev1.Secret{state, other} {
		_ = admin.Delete(ctx, secret)
		if err := addon.Create(ctx, secret.DeepCopy()); err != nil {
			t.Fatalf("the add-on creates %s: %v", secret.Name, err)
		}
	}
	t.Cleanup(func() { _ = admin.DeleteAllOf(ctx, &corev1.Secret{}, in) })
	var read corev1.Secret
	if err := addon.Get(ctx, client.ObjectKeyFromObject(state), &read); err != nil {
		t.Errorf("the add-on reads its state: %v", err)
	}
	read.Data = map[string][]byte{"state.json": []byte("{}")}
	if err := addon.Update(ctx, &read); err != nil {
		t.Errorf("the add-on writes its state: %v", err)
	}
	if err := addon.Get(ctx, client.ObjectKeyFromObject(other), &corev1.Secret{}); !apierrors.IsForbidden(err) {
		t.Errorf("the add-on reads another Secret: %v", err)
	}
	if err := addon.List(ctx, &corev1.SecretList{}, in); !apierrors.IsForbidden(err) {
		t.Errorf("the add-on lists the Secrets: %v", err)
	}
	if err := addon.Delete(ctx, state.DeepCopy()); !apierrors.IsForbidden(err) {
		t.Errorf("the add-on deletes its state: %v", err)
	}

	updateAddon(t, admin, SAxess, func(a *platformv1.Addon) { a.Spec.Enabled = false })
	runReconcile(t, r, SAxess)
	if ready := condition(t, admin, SAxess, conditionReady); ready.Reason != "Disabled" {
		t.Fatalf("after disable: %+v", ready)
	}
	for _, gone := range []client.Object{&deployment, &rbacv1.Role{}, &corev1.Service{}, &corev1.ServiceAccount{}, &networkingv1.NetworkPolicy{}, &policyv1.PodDisruptionBudget{}} {
		if exists(admin, gone, SAxessNamespace, "saxess") {
			t.Errorf("%T stays after disable", gone)
		}
	}
	if err := admin.Get(ctx, client.ObjectKeyFromObject(state), &read); err != nil || string(read.Data["state.json"]) != "{}" {
		t.Errorf("the state is gone after disable: %v", err)
	}
	if !exists(admin, &corev1.Namespace{}, "", SAxessNamespace) {
		t.Error("the namespace is gone after disable")
	}
}
