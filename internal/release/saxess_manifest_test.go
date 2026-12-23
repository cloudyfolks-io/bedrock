package release

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func saxessObject(t *testing.T, objects []*unstructured.Unstructured, kind, name string) *unstructured.Unstructured {
	t.Helper()
	obj := objectNamed(objects, kind, name)
	if obj == nil {
		t.Fatalf("missing %s %s: %v", kind, name, kinds(objects))
	}
	return obj
}

func specValue(t *testing.T, obj *unstructured.Unstructured, fields ...string) any {
	t.Helper()
	value, found, err := unstructured.NestedFieldNoCopy(obj.Object, fields...)
	if err != nil || !found {
		t.Fatalf("%s %s has no %v", obj.GetKind(), obj.GetName(), fields)
	}
	return value
}

func TestSAxessAddonShipsItsObjectsWithTheBedrockImage(t *testing.T) {
	bundle, _ := buildReal(t, "saxess")
	objects := bundle.AddonObjects("saxess")
	var got []string
	for _, obj := range objects {
		got = append(got, obj.GetKind()+"/"+obj.GetName())
		if obj.GetKind() != "Namespace" && obj.GetNamespace() != "saxess" {
			t.Errorf("%s %s is in namespace %q", obj.GetKind(), obj.GetName(), obj.GetNamespace())
		}
	}
	slices.Sort(got)
	want := []string{
		"Certificate/saxess-public", "Certificate/saxess-tls", "Deployment/saxess", "IngressRoute/saxess",
		"Middleware/saxess-headers", "Namespace/saxess", "NetworkPolicy/saxess", "PodDisruptionBudget/saxess",
		"Role/saxess", "RoleBinding/saxess", "ServersTransport/saxess", "Service/saxess", "ServiceAccount/saxess",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("objects %v", got)
	}
	deployment := saxessObject(t, objects, "Deployment", "saxess")
	container := specValue(t, deployment, "spec", "template", "spec", "containers").([]any)[0].(map[string]any)
	if container["image"] != "ghcr.io/cloudyfolks-io/bedrock:v9.9.9" {
		t.Errorf("image %v", container["image"])
	}
	if args := container["args"].([]any); len(args) != 3 || args[0] != "saxess" || args[1] != "serve" || args[2] != "--public-url=https://${BEDROCK_SAXESS_HOST}" {
		t.Errorf("args %v", args)
	}
	if !slices.Contains(bundle.Images, "ghcr.io/cloudyfolks-io/bedrock:v9.9.9") {
		t.Errorf("images %v", bundle.Images)
	}
}

func TestSAxessIdentityReadsOnlyItsState(t *testing.T) {
	bundle, _ := buildReal(t, "saxess")
	rules := specValue(t, saxessObject(t, bundle.AddonObjects("saxess"), "Role", "saxess"), "rules").([]any)
	want := []any{
		map[string]any{"apiGroups": []any{""}, "resources": []any{"secrets"}, "verbs": []any{"create"}},
		map[string]any{"apiGroups": []any{""}, "resources": []any{"secrets"}, "resourceNames": []any{"saxess-state"}, "verbs": []any{"get", "update"}},
	}
	if !reflect.DeepEqual(rules, want) {
		t.Errorf("rules %v", rules)
	}
}

func TestSAxessRoutesOnlyTheFourPathsOfTheApp(t *testing.T) {
	bundle, _ := buildReal(t, "saxess")
	objects := bundle.AddonObjects("saxess")
	routes := specValue(t, saxessObject(t, objects, "IngressRoute", "saxess"), "spec", "routes").([]any)
	if len(routes) != 1 {
		t.Fatalf("routes %v", routes)
	}
	route := routes[0].(map[string]any)
	match := "Host(`${BEDROCK_SAXESS_HOST}`) && (Path(`/api/employees/devices/register`) || Path(`/api/employees/get-details`) || Path(`/api/employees/get-requests`) || Path(`/api/auth/send_consent`))"
	if route["match"] != match {
		t.Errorf("match %v", route["match"])
	}
	wantServices := []any{map[string]any{"name": "saxess", "port": int64(8444), "scheme": "https", "serversTransport": "saxess"}}
	if !reflect.DeepEqual(route["services"], wantServices) {
		t.Errorf("services %v", route["services"])
	}
	if !reflect.DeepEqual(route["middlewares"], []any{map[string]any{"name": "saxess-headers"}}) {
		t.Errorf("middlewares %v", route["middlewares"])
	}
	headers := specValue(t, saxessObject(t, objects, "Middleware", "saxess-headers"), "spec", "headers")
	wantHeaders := map[string]any{
		"contentSecurityPolicy": "default-src 'none'; sandbox",
		"contentTypeNosniff":    true,
		"customResponseHeaders": map[string]any{"Set-Cookie": "", "Location": "", "Refresh": "", "Clear-Site-Data": ""},
	}
	if !reflect.DeepEqual(headers, wantHeaders) {
		t.Errorf("headers %v", headers)
	}
	transport := specValue(t, saxessObject(t, objects, "ServersTransport", "saxess"), "spec")
	if !reflect.DeepEqual(transport, map[string]any{"serverName": "saxess.saxess.svc", "rootCAs": []any{map[string]any{"secret": "saxess-tls"}}}) {
		t.Errorf("transport %v", transport)
	}
}

func TestSAxessNetworkPolicyLetsOnlyTraefikReachTheMobilePort(t *testing.T) {
	bundle, _ := buildReal(t, "saxess")
	spec := specValue(t, saxessObject(t, bundle.AddonObjects("saxess"), "NetworkPolicy", "saxess"), "spec")
	peer := func(namespace, label, value string) []any {
		return []any{map[string]any{
			"namespaceSelector": map[string]any{"matchLabels": map[string]any{"kubernetes.io/metadata.name": namespace}},
			"podSelector":       map[string]any{"matchLabels": map[string]any{label: value}},
		}}
	}
	port := func(number int) []any { return []any{map[string]any{"protocol": "TCP", "port": int64(number)}} }
	want := map[string]any{
		"podSelector": map[string]any{"matchLabels": map[string]any{"app": "saxess"}},
		"policyTypes": []any{"Ingress"},
		"ingress": []any{
			map[string]any{"from": peer("bedrock-system", "app", "bedrock-authn"), "ports": port(8443)},
			map[string]any{"from": peer("traefik", "app.kubernetes.io/name", "traefik"), "ports": port(8444)},
			map[string]any{"ports": port(8081)},
		},
	}
	if !reflect.DeepEqual(spec, want) {
		t.Errorf("spec %v", spec)
	}
}

func TestSAxessCertificates(t *testing.T) {
	bundle, _ := buildReal(t, "saxess")
	objects := bundle.AddonObjects("saxess")
	server := saxessObject(t, objects, "Certificate", "saxess-tls")
	if !reflect.DeepEqual(specValue(t, server, "spec", "dnsNames"), []any{"saxess.saxess.svc", "saxess.saxess.svc.cluster.local"}) {
		t.Errorf("dnsNames %v", specValue(t, server, "spec", "dnsNames"))
	}
	if !reflect.DeepEqual(specValue(t, server, "spec", "usages"), []any{"digital signature", "server auth"}) {
		t.Errorf("usages %v", specValue(t, server, "spec", "usages"))
	}
	if issuer := specValue(t, server, "spec", "issuerRef", "name"); issuer != "bedrock-ca" {
		t.Errorf("issuer %v", issuer)
	}
	public := saxessObject(t, objects, "Certificate", "saxess-public")
	if !reflect.DeepEqual(specValue(t, public, "spec", "dnsNames"), []any{"${BEDROCK_SAXESS_HOST}"}) {
		t.Errorf("public dnsNames %v", specValue(t, public, "spec", "dnsNames"))
	}
	if issuer := specValue(t, public, "spec", "issuerRef", "name"); issuer != "${BEDROCK_SAXESS_ISSUER}" {
		t.Errorf("public issuer %v", issuer)
	}
}

// Traefik ignores the route and the ACME solver of a namespace it does not watch.
func TestTraefikWatchesTheNamespaceOfSAxess(t *testing.T) {
	daemon := objectNamed(traefikObjects(t), "DaemonSet", "traefik")
	if daemon == nil {
		t.Fatal("missing DaemonSet traefik")
	}
	containers, _, _ := unstructured.NestedSlice(daemon.Object, "spec", "template", "spec", "containers")
	args := containers[0].(map[string]any)["args"].([]any)
	for _, provider := range []string{"kubernetescrd", "kubernetesingress"} {
		prefix := "--providers." + provider + ".namespaces="
		var watched []string
		for _, arg := range args {
			if value, found := strings.CutPrefix(arg.(string), prefix); found {
				watched = strings.Split(value, ",")
			}
		}
		if !slices.Contains(watched, "saxess") {
			t.Errorf("%s watches %v", provider, watched)
		}
	}
}

func TestCoreReleaseListsTheSAxessAddon(t *testing.T) {
	cfg, err := LoadBuildConfig("../../release/components.yaml")
	if err != nil {
		t.Fatal(err)
	}
	bundle, _ := buildRealConfig(t, cfg)
	if len(bundle.AddonObjects("saxess")) == 0 {
		t.Fatal("the release has no objects for the addon saxess")
	}
	if !Includes(bundle, "saxess") {
		t.Error("the release does not list the component saxess")
	}
}
