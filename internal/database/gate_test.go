package database

import (
	"strings"
	"testing"

	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	databasev1 "github.com/cloudyfolks-io/bedrock/api/database/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/network"
)

const (
	gateUID  = "0b0c0d0e-1111-4222-8333-444455556666"
	otherUID = "99999999-1111-4222-8333-444455556666"
	haproxy  = "docker.io/library/haproxy:3.2-alpine@sha256:254e6370f01cd654e0744edf607c67f33777c1b6a9dc0d4b28bcba7171460122"
)

func goldenDatabase() databasev1.Database {
	return databasev1.Database{
		ObjectMeta: metav1.ObjectMeta{Name: "orders", Namespace: "acme-web", UID: gateUID},
		Spec:       newSpec(),
	}
}

func goldenProject() Project { return Project{Namespace: "acme-web", Tenant: "acme", Name: "web"} }

func TestGateConfigGolden(t *testing.T) {
	config, err := GateConfig(GateSpec{ListenPort: 5432, BackendHost: BackendHost(gateUID), BackendPort: 5432, ClientCN: gateUID})
	if err != nil {
		t.Fatal(err)
	}
	golden(t, "gate_config", []byte(config))
}

func TestGateConfigRejectsAnyClientWithAnotherName(t *testing.T) {
	one, _ := GateConfig(GateSpec{ListenPort: 5432, BackendHost: "db.local", BackendPort: 5432, ClientCN: gateUID})
	other, _ := GateConfig(GateSpec{ListenPort: 5432, BackendHost: "db.local", BackendPort: 5432, ClientCN: otherUID})
	rule := "tcp-request session reject unless { ssl_c_s_dn(CN) -m str "
	if !strings.Contains(one, rule+gateUID+" }") || strings.Contains(one, otherUID) || !strings.Contains(other, rule+otherUID+" }") {
		t.Fatalf("the CN rule is wrong:\n%s\n%s", one, other)
	}
	if !strings.Contains(one, "verify required") || !strings.Contains(one, "ssl-min-ver TLSv1.2") {
		t.Fatalf("the gate does not demand a client certificate:\n%s", one)
	}
}

func TestGateConfigRefusesBadInput(t *testing.T) {
	good := GateSpec{ListenPort: 5432, BackendHost: "db.local", BackendPort: 5432, ClientCN: gateUID}
	for name, edit := range map[string]func(*GateSpec){
		"CN is not a UID":  func(s *GateSpec) { s.ClientCN = "orders" },
		"CN has a newline": func(s *GateSpec) { s.ClientCN = gateUID + "\nbind :1" },
		"host has a space": func(s *GateSpec) { s.BackendHost = "a b" },
		"empty host":       func(s *GateSpec) { s.BackendHost = "" },
		"zero listen port": func(s *GateSpec) { s.ListenPort = 0 },
		"big backend port": func(s *GateSpec) { s.BackendPort = 70000 },
	} {
		spec := good
		edit(&spec)
		if _, err := GateConfig(spec); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestProxyConfigGoldenAndInput(t *testing.T) {
	config, err := ProxyConfig("100.66.16.2", 5432, ServerName(gateUID))
	if err != nil {
		t.Fatal(err)
	}
	golden(t, "proxy_config", []byte(config))
	if !strings.Contains(config, "verify required") || !strings.Contains(config, "verifyhost "+gateUID+".dbaas.internal") {
		t.Fatalf("the proxy does not check the gate certificate:\n%s", config)
	}
	for name, call := range map[string]func() error{
		"bad vip":  func() error { _, err := ProxyConfig("not-an-ip", 5432, "a.b"); return err },
		"bad port": func() error { _, err := ProxyConfig("100.66.16.2", 0, "a.b"); return err },
		"bad name": func() error { _, err := ProxyConfig("100.66.16.2", 5432, "A b\n"); return err },
	} {
		if call() == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestEndpointImageComesFromTheReleaseList(t *testing.T) {
	images := []string{"quay.io/x/y:1", haproxy, "docker.io/library/haproxy-other:1"}
	if image, found := EndpointImage(images); !found || image != haproxy {
		t.Fatalf("image %q %v", image, found)
	}
	if image, found := EndpointImage([]string{"docker.io/library/haproxy:3.2-alpine"}); !found || image != "docker.io/library/haproxy:3.2-alpine" {
		t.Fatalf("tag only: %q %v", image, found)
	}
	if _, found := EndpointImage([]string{"quay.io/x/y:1"}); found {
		t.Fatal("found an image that is not there")
	}
}

func TestGateObjectsGolden(t *testing.T) {
	objects, err := GateObjects(GateInput{Database: goldenDatabase(), Project: goldenProject(), Image: haproxy, Port: 5432, Revision: 1})
	if err != nil {
		t.Fatal(err)
	}
	goldenList(t, "gate_objects", objects)
}

func TestLegacyEndpointUsesTheProtectedManagedGate(t *testing.T) {
	proxy := goldenProxy()
	db := proxy.Database
	db.Spec.Endpoint = &databasev1.DatabaseEndpointSpec{Address: "100.69.0.10", LoadBalancerRef: "source-frontend", Port: 6432}
	proxy.Database = db
	proxy.NIC.Class = network.NetworkClassManaged
	proxy.VIP = "10.96.0.40"
	objects, err := GateObjects(GateInput{Database: db, Project: proxy.Project, Image: proxy.Image, Port: proxy.Port})
	must(t, err)
	var policy networkingv1.NetworkPolicy
	must(t, runtime.DefaultUnstructuredConverter.FromUnstructured(objects[0].Object, &policy))
	if len(policy.Spec.Ingress) != 1 || len(policy.Spec.Ingress[0].From) != 1 {
		t.Fatalf("unexpected gate peers: %+v", policy.Spec.Ingress)
	}
	peer := policy.Spec.Ingress[0].From[0]
	if peer.NamespaceSelector.MatchLabels["kubernetes.io/metadata.name"] != db.Namespace ||
		peer.PodSelector.MatchLabels[managedProxyLabel] != gateUID || peer.PodSelector.MatchLabels[network.NetworkClassLabel] != network.NetworkClassManaged ||
		policy.Spec.Ingress[0].Ports[0].Port.IntVal != int32(proxy.Port) {
		t.Fatalf("the gate did not scope access to its managed proxy: %+v", policy.Spec)
	}
	service, err := managedGateService(db, proxy.Project, proxy.Port)
	must(t, err)
	if serviceType, _, _ := unstructured.NestedString(service.Object, "spec", "type"); serviceType != "ClusterIP" || service.GetAnnotations()[annotationKubeVIP] != "" {
		t.Fatal("the managed gate Service must stay inside the management interface")
	}
	objects, err = ProxyObjects(proxy)
	must(t, err)
	config, _, _ := unstructured.NestedString(objects[0].Object, "data", ConfigFile)
	if !strings.Contains(config, "bind 10.100.0.2:5432") || strings.Contains(config, "bind :5432") || !strings.Contains(config, "server gate 10.96.0.40:5432") {
		t.Fatalf("the proxy must listen on its private NIC and connect to the managed gate: %s", config)
	}
	labels, _, _ := unstructured.NestedStringMap(objectOfKind(objects, "Deployment").Object, "spec", "template", "metadata", "labels")
	if labels[managedProxyLabel] != gateUID || labels[network.NetworkClassLabel] != network.NetworkClassManaged || !strings.HasPrefix(EndpointName(db), managedProxyPrefix) {
		t.Fatalf("the proxy identity is incomplete: %v", labels)
	}
}

func objectOfKind(objects []*unstructured.Unstructured, kind string) *unstructured.Unstructured {
	for _, obj := range objects {
		if obj.GetKind() == kind {
			return obj
		}
	}
	return nil
}

func TestGateCertificatesCarryTheDatabaseNameAndTheRightUsages(t *testing.T) {
	objects, _ := GateObjects(GateInput{Database: goldenDatabase(), Project: goldenProject(), Image: haproxy, Port: 5432})
	server := objectOfKind(objects, "Certificate")
	spec := server.Object["spec"].(map[string]any)
	if spec["commonName"] != gateUID || spec["secretName"] != "db-"+gateUID+"-server-tls" {
		t.Fatalf("server certificate %v", spec)
	}
	issuer := spec["issuerRef"].(map[string]any)
	if issuer["kind"] != "ClusterIssuer" || issuer["name"] != "bedrock-database-ca" {
		t.Fatalf("issuer %v", issuer)
	}
	names := spec["dnsNames"].([]any)
	if names[0] != gateUID+".dbaas.internal" {
		t.Fatalf("dns names %v", names)
	}
	if usages := spec["usages"].([]any); usages[len(usages)-1] != "server auth" {
		t.Fatalf("usages %v", usages)
	}
	if formats := spec["additionalOutputFormats"].([]any); formats[0].(map[string]any)["type"] != "CombinedPEM" {
		t.Fatalf("formats %v", formats)
	}
	if server.GetNamespace() != PlatformNamespace {
		t.Fatalf("namespace %s", server.GetNamespace())
	}
}

func TestGateObjectsAreAdoptedAndHaveNoOwnerReference(t *testing.T) {
	objects, _ := GateObjects(GateInput{Database: goldenDatabase(), Project: goldenProject(), Image: haproxy, Port: 5432})
	if len(objects) != 4 {
		t.Fatalf("objects %d", len(objects))
	}
	for _, obj := range objects {
		labels := obj.GetLabels()
		if labels[commonv1.LabelKind] != Kind || labels[LabelInstance] != "db-"+gateUID || labels[LabelManagedBy] != ManagedBy || labels[commonv1.LabelTenant] != "acme" {
			t.Errorf("%s labels %v", obj.GetKind(), labels)
		}
		if len(obj.GetOwnerReferences()) != 0 || obj.GetAnnotations()["bedrock.cloudyfolks.io/owner-uid"] != gateUID {
			t.Errorf("%s owner %v %v", obj.GetKind(), obj.GetOwnerReferences(), obj.GetAnnotations())
		}
	}
}

func TestGateRolloutHashFollowsTheConfigAndTheCertificateRevision(t *testing.T) {
	hashOf := func(revision int64) string {
		objects, _ := GateObjects(GateInput{Database: goldenDatabase(), Project: goldenProject(), Image: haproxy, Port: 5432, Revision: revision})
		hash, _, _ := unstructured.NestedString(objectOfKind(objects, "Deployment").Object, "spec", "template", "metadata", "annotations", annotationConfigHash)
		return hash
	}
	if hashOf(1) == "" || hashOf(1) != hashOf(1) || hashOf(1) == hashOf(2) {
		t.Fatal("the rollout hash is not stable or does not change")
	}
}

func TestEnginePolicyGolden(t *testing.T) {
	policy, err := EnginePolicyObject(goldenDatabase())
	if err != nil {
		t.Fatal(err)
	}
	goldenList(t, "engine_policy", []*unstructured.Unstructured{policy})
}

func TestGateObjectsRefuseWithoutAnImage(t *testing.T) {
	if _, err := GateObjects(GateInput{Database: goldenDatabase(), Project: goldenProject(), Port: 5432}); err == nil {
		t.Fatal("a gate without an image was rendered")
	}
}

func TestCertificatesLabelTheirSecretsSoTheDeleteAndTheSweeperFindThem(t *testing.T) {
	gate, _ := GateObjects(GateInput{Database: goldenDatabase(), Project: goldenProject(), Image: haproxy, Port: 5432})
	proxy, _ := ProxyObjects(goldenProxy())
	for name, certificate := range map[string]*unstructured.Unstructured{"server": objectOfKind(gate, "Certificate"), "client": objectOfKind(proxy, "Certificate")} {
		labels, _, _ := unstructured.NestedStringMap(certificate.Object, "spec", "secretTemplate", "labels")
		if labels[LabelInstance] != "db-"+gateUID || labels[LabelManagedBy] != ManagedBy || labels[commonv1.LabelKind] != Kind || labels[commonv1.LabelTenant] != "acme" || labels[commonv1.LabelProject] != "web" || labels[commonv1.LabelName] != "orders" {
			t.Errorf("%s certificate secret labels %v", name, labels)
		}
	}
	annotations, _, _ := unstructured.NestedStringMap(objectOfKind(gate, "Certificate").Object, "spec", "secretTemplate", "annotations")
	if annotations["bedrock.cloudyfolks.io/owner-uid"] != gateUID {
		t.Errorf("server secret annotations %v", annotations)
	}
}
