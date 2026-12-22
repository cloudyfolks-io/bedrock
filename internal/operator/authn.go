package operator

import (
	"encoding/base64"
	"fmt"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/authn/apiserver"
	"github.com/cloudyfolks-io/bedrock/internal/config"
	"github.com/cloudyfolks-io/bedrock/internal/release"
)

const (
	authnName          = "bedrock-authn"
	cliClientID        = "bedrock-cli"
	ConsoleClientID    = "bedrock-console"
	ConsoleSecretName  = "bedrock-console-client"
	traefikAPIVersion  = "traefik.io/v1alpha1"
	authnServicePort   = int64(443)
	authnPlatformCAKey = "ca.crt"
	authnServingPort   = "https"
	authnHealthzPath   = "/healthz"
	authnReadyzPath    = "/readyz"
)

var authnAddon = Addon{Name: "authn", Condition: platformv1.ConditionAuthnReady, Render: RenderAuthn}

var authnDeploymentGVK = schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "Deployment"}

func RenderAuthn(in AddonInput) (Rendered, error) {
	if !in.AuthnInstalled {
		return Rendered{SkipReason: "AuthnNotInstalled", SkipMessage: fmt.Sprintf("deployment %s/%s not found", release.SystemNamespace, authnName)}, nil
	}
	if in.Settings["platform.host"] == "" {
		return platformHostMissing(), nil
	}
	if in.WebhookToken == "" {
		return Rendered{SkipReason: "WaitingForWebhookToken", SkipMessage: fmt.Sprintf("secret %s/%s not found", release.SystemNamespace, apiserver.TokenSecretName)}, nil
	}
	mode := in.Settings["platform.tls-mode"]
	if mode == "" {
		mode = "SelfSigned"
	}
	if mode == "SelfSigned" && in.PlatformCA == nil {
		return Rendered{SkipReason: "WaitingForPlatformCA", SkipMessage: fmt.Sprintf("platform CA secret %s/%s not found", apiserver.CASecretNamespace, apiserver.CASecretName)}, nil
	}
	ca, err := authnCA(mode, in)
	if err != nil {
		return Rendered{}, err
	}
	host := in.Settings["platform.host"]
	files := apiserver.Inputs{Host: host, CA: ca, Bearer: in.WebhookToken}
	authentication, err := apiserver.AuthenticationConfig(files)
	if err != nil {
		return Rendered{}, err
	}
	webhook, err := apiserver.WebhookKubeconfig(files)
	if err != nil {
		return Rendered{}, err
	}
	objects := append([]*unstructured.Unstructured{authnIngressRoute(host), authnNetworkPolicy(hostPeers(in))}, BuiltinClients(host)...)
	objects = append(objects, authnConfigMap(authentication), authnWebhookSecret(webhook, in.WebhookToken))
	probe := Probe{GVK: authnDeploymentGVK, Key: client.ObjectKey{Namespace: release.SystemNamespace, Name: authnName}, Gate: release.DefaultGate}
	return Rendered{Objects: objects, Probes: []Probe{probe}}, nil
}

func authnCA(mode string, in AddonInput) ([]byte, error) {
	switch mode {
	case "SelfSigned":
		return in.PlatformCA.Data[authnPlatformCAKey], nil
	case "LetsEncrypt":
		return nil, nil
	case "Custom":
		return in.CustomCA, nil
	}
	return nil, fmt.Errorf("platform.tls-mode %q is not supported", mode)
}

func BuiltinClients(host string) []*unstructured.Unstructured {
	return []*unstructured.Unstructured{
		authnObject(iamv1.GroupVersion.String(), "OAuthClient", cliClientID, map[string]any{"spec": map[string]any{
			"clientID":     cliClientID,
			"public":       true,
			"redirectURIs": []any{"http://127.0.0.1/callback"},
			"grantTypes":   []any{iamv1.GrantAuthorizationCode, iamv1.GrantRefreshToken, iamv1.GrantDeviceCode},
		}}),
		authnObject(iamv1.GroupVersion.String(), "OAuthClient", ConsoleClientID, map[string]any{"spec": map[string]any{
			"clientID":     ConsoleClientID,
			"public":       false,
			"redirectURIs": []any{"https://console." + host + "/oauth/callback"},
			"grantTypes":   []any{iamv1.GrantAuthorizationCode, iamv1.GrantRefreshToken},
			"secretRef":    ConsoleSecretName,
		}}),
	}
}

func joinCIDR(cluster platformv1.Cluster) string {
	if cluster.Spec.JoinCIDR == "" {
		return config.DefaultJoinCIDR
	}
	return cluster.Spec.JoinCIDR
}

// hostPeers are the peers of host-originated traffic: the join network, the
// source of host traffic to a Service address, and the InternalIP of each
// node, the source of host traffic straight to a pod on another node, such
// as the service proxy of the API server (see release.HostSources).
func hostPeers(in AddonInput) []any {
	peers := []any{map[string]any{"ipBlock": map[string]any{"cidr": joinCIDR(in.Cluster)}}}
	for _, cidr := range in.HostSources {
		peers = append(peers, map[string]any{"ipBlock": map[string]any{"cidr": cidr}})
	}
	return peers
}

func authnNetworkPolicy(hosts []any) *unstructured.Unstructured {
	toPort := map[string]any{"protocol": "TCP", "port": authnServingPort}
	return authnObject("networking.k8s.io/v1", "NetworkPolicy", authnName, map[string]any{"spec": map[string]any{
		"podSelector": map[string]any{"matchLabels": map[string]any{"app": authnName}},
		"policyTypes": []any{"Ingress"},
		"ingress": []any{
			map[string]any{
				"from": []any{map[string]any{
					"namespaceSelector": map[string]any{"matchLabels": map[string]any{"kubernetes.io/metadata.name": traefikNamespace}},
					"podSelector":       map[string]any{"matchLabels": map[string]any{"app.kubernetes.io/name": "traefik"}},
				}},
				"ports": []any{toPort},
			},
			map[string]any{
				"from":  hosts,
				"ports": []any{toPort},
			},
			map[string]any{
				"from": []any{map[string]any{
					"namespaceSelector": map[string]any{"matchLabels": map[string]any{"kubernetes.io/metadata.name": release.SystemNamespace}},
					"podSelector":       map[string]any{"matchLabels": map[string]any{"app": ProxyName}},
				}},
				"ports": []any{toPort},
			},
		},
	}})
}

func authnIngressRoute(host string) *unstructured.Unstructured {
	service := map[string]any{"name": authnName, "port": authnServicePort, "scheme": "https", "serversTransport": authnName}
	match := "Host(`sso." + host + "`) && !Path(`" + authnHealthzPath + "`) && !Path(`" + authnReadyzPath + "`)"
	return authnObject(traefikAPIVersion, "IngressRoute", authnName, map[string]any{"spec": map[string]any{
		"entryPoints": []any{"websecure"},
		"routes":      []any{map[string]any{"match": match, "kind": "Rule", "services": []any{service}}},
		"tls":         map[string]any{},
	}})
}

func authnConfigMap(authentication []byte) *unstructured.Unstructured {
	return authnObject("v1", "ConfigMap", apiserver.ConfigMapName, map[string]any{"data": map[string]any{apiserver.AuthenticationFile: string(authentication)}})
}

func authnWebhookSecret(webhook []byte, bearer string) *unstructured.Unstructured {
	secret := authnObject("v1", "Secret", apiserver.SecretName, map[string]any{
		"type": "Opaque",
		"data": map[string]any{
			apiserver.WebhookFile: base64.StdEncoding.EncodeToString(webhook),
			apiserver.TokenFile:   base64.StdEncoding.EncodeToString([]byte(bearer)),
		},
	})
	labels := secret.GetLabels()
	labels[commonv1.LabelAuthn] = "true"
	secret.SetLabels(labels)
	return secret
}

func authnObject(apiVersion, kind, name string, fields map[string]any) *unstructured.Unstructured {
	content := map[string]any{
		"apiVersion": apiVersion,
		"kind":       kind,
		"metadata": map[string]any{
			"name":      name,
			"namespace": release.SystemNamespace,
			"labels":    map[string]any{commonv1.LabelKind: kind, commonv1.LabelName: name},
		},
	}
	for key, value := range fields {
		content[key] = value
	}
	return &unstructured.Unstructured{Object: content}
}
