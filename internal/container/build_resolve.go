package container

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	nodev1 "k8s.io/api/node/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/addons"
	"github.com/cloudyfolks-io/bedrock/internal/hostruntime"
	"github.com/cloudyfolks-io/bedrock/internal/network"
	"github.com/cloudyfolks-io/bedrock/internal/network/fabric"
	"github.com/cloudyfolks-io/bedrock/internal/settings"
)

const (
	SettingBuildEnabled        = "build.enabled"
	SettingBuildGitImage       = "build.git-image"
	SettingBuildBuildKitImage  = "build.buildkit-image"
	SettingBuildBuilderImage   = "build.builder-image"
	SettingBuildRunImage       = "build.run-image"
	SettingBuildDefaultTimeout = "build.default-timeout"
	SettingBuildMaxTimeout     = "build.max-timeout"
	SettingBuildJobTTL         = "build.job-ttl"
	SettingBuildMirrors        = "build.registry-mirrors"
)

type BuildResolver struct {
	Client  client.Client
	Secrets client.Reader
}

type buildStep func(ctx context.Context, b computev1.Build, in BuildInput) (BuildInput, *Gate, error)

func (r BuildResolver) Resolve(ctx context.Context, b computev1.Build, labels map[string]string) (BuildInput, *Gate, error) {
	in := BuildInput{Build: b, Labels: labels}
	steps := []buildStep{r.stepEnabled, r.stepSettings, r.stepTimeout, r.stepSubnet, r.stepDefaultGroup, r.stepSecrets, r.stepRegistry, r.stepKata}
	for _, step := range steps {
		next, gate, err := step(ctx, b, in)
		if err != nil || gate != nil {
			return in, gate, err
		}
		in = next
	}
	return in, nil, nil
}

func (r BuildResolver) settingValue(ctx context.Context, key string) (string, error) {
	var setting platformv1.Setting
	err := r.Client.Get(ctx, client.ObjectKey{Name: key}, &setting)
	if err != nil && !notFound(err) {
		return "", err
	}
	if setting.Spec.Value != "" {
		return setting.Spec.Value, nil
	}
	return catalogDefault(key), nil
}

func catalogDefault(key string) string {
	definition, _ := settings.Lookup(key)
	return definition.Default
}

func (r BuildResolver) durationSetting(ctx context.Context, key string) (time.Duration, *Gate, error) {
	value, err := r.settingValue(ctx, key)
	if err != nil {
		return 0, nil, err
	}
	parsed, parseErr := time.ParseDuration(value)
	if parseErr != nil || parsed < time.Second {
		return 0, gateOf(ReasonInvalidSpec, "the Setting %s is not a valid duration", key), nil
	}
	return parsed, nil, nil
}

// stepEnabled keeps the optional Build product off until an administrator
// turns it on. A disabled cluster creates no Job and reads no Secret.
func (r BuildResolver) stepEnabled(ctx context.Context, _ computev1.Build, in BuildInput) (BuildInput, *Gate, error) {
	value, err := r.settingValue(ctx, SettingBuildEnabled)
	if err != nil {
		return in, nil, err
	}
	if enabled, parseErr := strconv.ParseBool(value); parseErr != nil || !enabled {
		return in, gateOf(ReasonBuildDisabled, "the Setting %s is not true: ask an administrator to turn the Build product on", SettingBuildEnabled), nil
	}
	return in, nil, nil
}

func (r BuildResolver) stepSettings(ctx context.Context, _ computev1.Build, in BuildInput) (BuildInput, *Gate, error) {
	images := []struct {
		key  string
		into *string
	}{
		{SettingBuildGitImage, &in.GitImage},
		{SettingBuildBuildKitImage, &in.BuildKitImage},
		{SettingBuildBuilderImage, &in.BuilderImage},
		{SettingBuildRunImage, &in.RunImage},
	}
	for _, image := range images {
		value, err := r.settingValue(ctx, image.key)
		if err != nil {
			return in, nil, err
		}
		*image.into = value
	}
	ttl, gate, err := r.durationSetting(ctx, SettingBuildJobTTL)
	if err != nil || gate != nil {
		return in, gate, err
	}
	in.JobTTL = ttl
	raw, err := r.settingValue(ctx, SettingBuildMirrors)
	if err != nil {
		return in, nil, err
	}
	in.Mirrors, in.MirrorProblems = settings.ParseRegistryMirrorsLenient(raw)
	return in, nil, nil
}

func (r BuildResolver) stepTimeout(ctx context.Context, b computev1.Build, in BuildInput) (BuildInput, *Gate, error) {
	maximum, gate, err := r.durationSetting(ctx, SettingBuildMaxTimeout)
	if err != nil || gate != nil {
		return in, gate, err
	}
	timeout := time.Duration(0)
	if b.Spec.Timeout != nil {
		timeout = b.Spec.Timeout.Duration
		if timeout < time.Second {
			return in, gateOf(ReasonInvalidSpec, "the timeout must be at least 1s"), nil
		}
	} else if timeout, gate, err = r.durationSetting(ctx, SettingBuildDefaultTimeout); err != nil || gate != nil {
		return in, gate, err
	}
	if timeout > maximum {
		return in, gateOf(ReasonInvalidSpec, "the timeout %s is above the Setting %s of %s", timeout, SettingBuildMaxTimeout, maximum), nil
	}
	in.Timeout = timeout
	return in, nil, nil
}

func (r BuildResolver) stepSubnet(ctx context.Context, b computev1.Build, in BuildInput) (BuildInput, *Gate, error) {
	name := b.Spec.Network.SubnetRef
	if name == "" {
		return r.managedEgress(ctx, in)
	}
	subnet, cfg, gate, err := Resolver{Client: r.Client}.resolveSubnet(ctx, b.Namespace, name)
	if err != nil || gate != nil {
		return in, gate, err
	}
	dns := DNSServersOf(subnet, cfg.DNSServers)
	if len(dns) == 0 {
		return in, gateOf(ReasonNoDNSServers, "the subnet %q has no DNS servers, and the Settings network.dns-servers and network.services.resolver are empty, so the build would use the cluster DNS", name), nil
	}
	in.NIC, err = network.ResolvePodNIC(ctx, r.Client, cfg, network.NIC{Class: network.NetworkClassWorkload, Namespace: b.Namespace, Subnet: name})
	if err != nil {
		return in, nil, err
	}
	in.DNSServers = dns
	return in, nil, nil
}

func buildNetworkObject(gvk schema.GroupVersionKind) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(gvk)
	return obj
}

func (r BuildResolver) managedEgress(ctx context.Context, in BuildInput) (BuildInput, *Gate, error) {
	cfg, err := network.LoadConfig(ctx, r.Client)
	if err != nil {
		return in, nil, err
	}
	if !cfg.Egress.Enabled() {
		return in, gateOf(ReasonManagedEgressNotConfigured, "shared egress is disabled because network.egress.addresses is empty"), nil
	}
	missing := append(network.MissingEgressSettings(cfg), network.MissingBGPSettings(cfg)...)
	if len(missing) > 0 {
		return in, gateOf(ReasonManagedEgressNotConfigured, "shared egress requires the Settings %s", strings.Join(missing, ", ")), nil
	}
	if gate, err := r.checkEgressSubnet(ctx, network.EgressManagedSubnetName); err != nil || gate != nil {
		return in, gate, err
	}
	attachment := network.EgressAttachment(cfg)
	if cfg.TenantManagement.Enabled {
		attachment = network.VPCAttachment()
		if gate, err := r.checkEgressSubnet(ctx, network.TenantWorkloadSubnet); err != nil || gate != nil {
			return in, gate, err
		}
	}
	if gate, err := r.checkEgressObject(ctx, attachment); err != nil || gate != nil {
		return in, gate, err
	}
	ready, message, err := network.EgressRouterReady(ctx, r.Client, cfg)
	if err != nil {
		return in, nil, err
	}
	if !ready {
		return in, gateOf(ReasonManagedEgressNotConfigured, "shared egress is waiting because %s", message), nil
	}
	if len(cfg.DNSServers) == 0 {
		return in, gateOf(ReasonNoDNSServers, "the Settings network.dns-servers and network.services.resolver are empty, so the build would use the cluster DNS"), nil
	}
	in.NIC, err = network.ResolvePodNIC(ctx, r.Client, cfg, network.NIC{Class: network.NetworkClassWorkload})
	if err != nil {
		return in, nil, err
	}
	in.DNSServers = cfg.DNSServers
	return in, nil, nil
}

func (r BuildResolver) checkEgressSubnet(ctx context.Context, name string) (*Gate, error) {
	subnet := buildNetworkObject(fabric.SubnetGVK)
	subnet.SetName(name)
	if gate, err := r.checkEgressObject(ctx, subnet); err != nil || gate != nil {
		return gate, err
	}
	if !fabric.SubnetReady(subnet) {
		return gateOf(ReasonManagedEgressNotConfigured, "the Fabric Subnet %q is not ready", name), nil
	}
	return nil, nil
}

func (r BuildResolver) checkEgressObject(ctx context.Context, obj *unstructured.Unstructured) (*Gate, error) {
	key := client.ObjectKeyFromObject(obj)
	name := strings.TrimPrefix(key.String(), "/")
	if err := r.Client.Get(ctx, key, obj); err != nil {
		if notFound(err) {
			return gateOf(ReasonManagedEgressNotConfigured, "the %s %q is missing", obj.GetKind(), name), nil
		}
		return nil, err
	}
	if !obj.GetDeletionTimestamp().IsZero() {
		return gateOf(ReasonManagedEgressNotConfigured, "the %s %q is being deleted", obj.GetKind(), name), nil
	}
	if obj.GetLabels()[network.LabelComponent] != network.ComponentUnderlay {
		return gateOf(ReasonManagedEgressNotConfigured, "the %s %q needs the label %s=%s", obj.GetKind(), name, network.LabelComponent, network.ComponentUnderlay), nil
	}
	return nil, nil
}

func (r BuildResolver) stepDefaultGroup(ctx context.Context, b computev1.Build, in BuildInput) (BuildInput, *Gate, error) {
	if b.Spec.Network.SubnetRef == "" {
		return in, nil, nil
	}
	gate, err := Resolver{Client: r.Client}.defaultGroupGate(ctx, b.Namespace)
	return in, gate, err
}

func (r BuildResolver) secretReader() client.Reader {
	if r.Secrets != nil {
		return r.Secrets
	}
	return r.Client
}

func (r BuildResolver) stepSecrets(ctx context.Context, b computev1.Build, in BuildInput) (BuildInput, *Gate, error) {
	push := b.Spec.Output.PushSecretRef
	pushSecret, gate, err := r.secret(ctx, b.Namespace, push, "push")
	if err != nil || gate != nil {
		return in, gate, err
	}
	if pushSecret.Type != corev1.SecretTypeDockerConfigJson || len(pushSecret.Data[corev1.DockerConfigJsonKey]) == 0 {
		return in, gateOf(ReasonSecretTypeInvalid, "the push secret %q must have the type %s and the key %s", push, corev1.SecretTypeDockerConfigJson, corev1.DockerConfigJsonKey), nil
	}
	git := b.Spec.Source.Git.SecretRef
	if git == "" {
		return in, nil, nil
	}
	gitSecret, gate, err := r.secret(ctx, b.Namespace, git, "git")
	if err != nil || gate != nil {
		return in, gate, err
	}
	hasUser, hasToken := len(gitSecret.Data[gitUsernameKey]) != 0, len(gitSecret.Data[gitTokenKey]) != 0
	ca := gitSecret.Data[gitCAKey]
	if hasUser != hasToken || (!hasToken && len(ca) == 0) {
		return in, gateOf(ReasonSecretTypeInvalid, "the git secret %q must have the keys %s and %s, or the key %s, or all three", git, gitUsernameKey, gitTokenKey, gitCAKey), nil
	}
	if len(ca) != 0 && !validCABundle(ca) {
		return in, gateOf(ReasonSecretTypeInvalid, "the key %s of the git secret %q must hold only PEM certificates", gitCAKey, git), nil
	}
	in.GitAuth, in.GitCA = hasToken, len(ca) != 0
	return in, nil, nil
}

func (r BuildResolver) stepRegistry(ctx context.Context, _ computev1.Build, in BuildInput) (BuildInput, *Gate, error) {
	registry, ca, err := hostruntime.HostedRegistry(ctx, r.secretReader())
	if err != nil {
		return in, nil, err
	}
	in.RegistryHost, in.RegistryCA = registry, ca
	return in, nil, nil
}

// validCABundle accepts only a list of parseable PEM certificates, so a
// private key or a token pasted in the CA key never reaches the build pod.
func validCABundle(raw []byte) bool {
	rest := bytes.TrimSpace(raw)
	count := 0
	for len(rest) > 0 {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil || block.Type != "CERTIFICATE" {
			return false
		}
		if _, err := x509.ParseCertificate(block.Bytes); err != nil {
			return false
		}
		count++
		rest = bytes.TrimSpace(rest)
	}
	return count > 0
}

func (r BuildResolver) secret(ctx context.Context, namespace, name, purpose string) (corev1.Secret, *Gate, error) {
	var secret corev1.Secret
	err := r.secretReader().Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, &secret)
	if notFound(err) {
		return secret, gateOf(ReasonSecretNotFound, "the %s secret %q does not exist", purpose, name), nil
	}
	return secret, nil, err
}

func (r BuildResolver) stepKata(ctx context.Context, _ computev1.Build, in BuildInput) (BuildInput, *Gate, error) {
	err := r.Client.Get(ctx, client.ObjectKey{Name: BuildRuntimeClass}, &nodev1.RuntimeClass{})
	if notFound(err) {
		return in, kataGate("the RuntimeClass %q does not exist", BuildRuntimeClass), nil
	}
	if err != nil {
		return in, nil, err
	}
	var addon platformv1.Addon
	err = r.Client.Get(ctx, client.ObjectKey{Name: addons.Kata}, &addon)
	if notFound(err) || (err == nil && !meta.IsStatusConditionTrue(addon.Status.Conditions, commonv1.ConditionReady)) {
		return in, kataGate("the Addon %q is not ready", addons.Kata), nil
	}
	return in, nil, err
}

func kataGate(format string, args ...any) *Gate {
	return gateOf(ReasonKataUnavailable, "%s: a build runs a privileged container and needs a Kata microVM, which needs a host with KVM", fmt.Sprintf(format, args...))
}
