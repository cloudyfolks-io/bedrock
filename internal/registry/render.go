package registry

import (
	"embed"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/yaml"

	"github.com/cloudyfolks-io/bedrock/internal/addons"
)

// The workloads of the add-on. The add-on manifests hold the identity and its
// rights; the controller owns everything that runs.
//
//go:embed workloads/*.yaml
var workloadFiles embed.FS

const (
	replicasSetting      = "registry.replicas"
	cacheUpstreamSetting = "registry.cache-upstream"
	cachePrefix          = "registry-cache"
	traefikNamespace     = "traefik"
)

type workloadInput struct {
	Settings map[string]string
	// Image is the Distribution image; GateImage is the image of Bedrock.
	Image, GateImage string
	// JWKSHash rolls the registries when the token trust changes, because
	// Distribution reads the file only when it starts.
	JWKSHash string
	// JoinCIDR and HostSources are the sources of traffic from the hosts.
	JoinCIDR    string
	HostSources []string
}

func templates() ([]*unstructured.Unstructured, error) {
	entries, err := workloadFiles.ReadDir("workloads")
	if err != nil {
		return nil, err
	}
	var objects []*unstructured.Unstructured
	for _, entry := range entries {
		file, err := workloadFiles.Open("workloads/" + entry.Name())
		if err != nil {
			return nil, err
		}
		decoder := yaml.NewYAMLOrJSONDecoder(file, 4096)
		for {
			object := &unstructured.Unstructured{}
			err := decoder.Decode(object)
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return nil, fmt.Errorf("%s: %w", entry.Name(), err)
			}
			objects = append(objects, object)
		}
	}
	return objects, nil
}

func networkPolicy(in workloadInput) (*unstructured.Unstructured, error) {
	port := func(number int32) []networkingv1.NetworkPolicyPort {
		value := intstr.FromInt32(number)
		protocol := corev1.ProtocolTCP
		return []networkingv1.NetworkPolicyPort{{Protocol: &protocol, Port: &value}}
	}
	labelled := func(key, value string) *metav1.LabelSelector {
		return &metav1.LabelSelector{MatchLabels: map[string]string{key: value}}
	}
	var hosts []networkingv1.NetworkPolicyPeer
	for _, cidr := range append([]string{in.JoinCIDR}, in.HostSources...) {
		hosts = append(hosts, networkingv1.NetworkPolicyPeer{IPBlock: &networkingv1.IPBlock{CIDR: cidr}})
	}
	// A write that goes around the gate is one that Bedrock does not see. The
	// cache is not selected: it takes no write, and pods pull from it.
	policy := &networkingv1.NetworkPolicy{
		TypeMeta:   metav1.TypeMeta{APIVersion: networkingv1.SchemeGroupVersion.String(), Kind: "NetworkPolicy"},
		ObjectMeta: metav1.ObjectMeta{Namespace: Namespace, Name: "registry"},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: *labelled("app", "registry"),
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress},
			Ingress: []networkingv1.NetworkPolicyIngressRule{
				{From: []networkingv1.NetworkPolicyPeer{
					{PodSelector: labelled("app", "registry-gate")},
					{NamespaceSelector: labelled("kubernetes.io/metadata.name", traefikNamespace), PodSelector: labelled("app.kubernetes.io/name", "traefik")},
				}, Ports: port(5000)},
				{From: hosts, Ports: append(port(5000), port(5001)...)},
			},
		},
	}
	object, err := runtime.DefaultUnstructuredConverter.ToUnstructured(policy)
	if err != nil {
		return nil, err
	}
	return &unstructured.Unstructured{Object: object}, nil
}

// renderWorkloads returns the objects that run now, and the ones that the
// add-on can run but does not: the pull-through cache of a cluster without an
// upstream, and its public route in a cluster without a cache host.
func renderWorkloads(in workloadInput) (desired, unwanted []*unstructured.Unstructured, err error) {
	def, _ := addons.Lookup(addons.Registry)
	vars, err := def.Vars(nil, in.Settings)
	if err != nil {
		return nil, nil, err
	}
	vars[addons.VarName(addons.Registry, "image")] = in.Image
	vars[addons.VarName(addons.Registry, "gate-image")] = in.GateImage
	replicas, err := strconv.ParseInt(in.Settings[replicasSetting], 10, 64)
	if err != nil || replicas < 1 {
		return nil, nil, fmt.Errorf("setting %s must be a positive whole number, got %q", replicasSetting, in.Settings[replicasSetting])
	}
	objects, err := templates()
	if err != nil {
		return nil, nil, err
	}
	policy, err := networkPolicy(in)
	if err != nil {
		return nil, nil, err
	}
	// The policy goes first: an apply that fails later leaves no registry open.
	rendered, err := addons.Render(addons.Registry, append([]*unstructured.Unstructured{policy}, objects...), vars)
	if err != nil {
		return nil, nil, err
	}
	cached := in.Settings[cacheUpstreamSetting] != ""
	routed := cached && in.Settings[cacheHostSetting] != ""
	for _, object := range rendered {
		if strings.HasPrefix(object.GetName(), cachePrefix) {
			edge := object.GetKind() == "Certificate" || object.GetKind() == "IngressRoute"
			if !cached || (edge && !routed) {
				unwanted = append(unwanted, object)
				continue
			}
		}
		if object.GetKind() == "Deployment" {
			if err := unstructured.SetNestedField(object.Object, replicas, "spec", "replicas"); err != nil {
				return nil, nil, err
			}
			if slices.Contains(registryDeployments, object.GetName()) {
				if err := unstructured.SetNestedField(object.Object, in.JWKSHash, "spec", "template", "metadata", "annotations", AnnotationJWKS); err != nil {
					return nil, nil, err
				}
			}
		}
		desired = append(desired, object)
	}
	return desired, unwanted, nil
}
