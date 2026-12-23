package operator

import (
	"fmt"
	"strconv"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	bedrockconfig "github.com/cloudyfolks-io/bedrock/internal/config"
	"github.com/cloudyfolks-io/bedrock/internal/release"
	"github.com/cloudyfolks-io/bedrock/internal/settings"
)

const (
	kubevirtNamespace   = "kubevirt"
	keyEvictionStrategy = "virt.eviction-strategy"
)

var virtualizationAddon = Addon{Name: "virtualization", Condition: platformv1.ConditionVirtualizationReady, Render: RenderVirtualization}

var (
	kubeVirtGVK = schema.GroupVersionKind{Group: "kubevirt.io", Version: "v1", Kind: "KubeVirt"}
	cdiGVK      = schema.GroupVersionKind{Group: "cdi.kubevirt.io", Version: "v1beta1", Kind: "CDI"}
)

func RenderVirtualization(in AddonInput) (Rendered, error) {
	emulation, err := boolSetting(in.Settings["virt.emulation"])
	if err != nil {
		return Rendered{}, fmt.Errorf("virt.emulation: %w", err)
	}
	tuning, err := parseTuning(in.Settings)
	if err != nil {
		return Rendered{}, err
	}
	smbios, err := parseSMBIOS(in.Settings)
	if err != nil {
		return Rendered{}, err
	}
	migration, err := parseMigrationTuning(in.Settings)
	if err != nil {
		return Rendered{}, err
	}
	eviction, err := parseEviction(in.Settings)
	if err != nil {
		return Rendered{}, err
	}
	policies, absent, err := compressionPolicy(in.Settings)
	if err != nil {
		return Rendered{}, err
	}
	if err := validateSettings(in.Settings, keyEgressProxy, keyEgressNoProxy); err != nil {
		return Rendered{}, err
	}
	objects := append([]*unstructured.Unstructured{kubeVirt(emulation, tuning, migration, smbios, eviction), cdi(in.Settings[keyEgressProxy], release.NoProxy(in.Settings[keyEgressNoProxy], in.Cluster.Spec.API.VIP, bedrockconfig.ClusterNetworksOf(in.Cluster.Spec)), len(hostsWithRole(in.Hosts, platformv1.RoleControlPlane)))}, policies...)
	probes := []Probe{
		{GVK: kubeVirtGVK, Key: client.ObjectKey{Namespace: kubevirtNamespace, Name: "kubevirt"}, Gate: release.PhaseGate("Deployed")},
		{GVK: cdiGVK, Key: client.ObjectKey{Name: "cdi"}, Gate: release.PhaseGate("Deployed")},
	}
	return Rendered{Objects: objects, Absent: absent, Probes: probes}, nil
}

func boolSetting(value string) (bool, error) {
	if value == "" {
		return false, nil
	}
	return strconv.ParseBool(value)
}

func kubeVirt(emulation bool, tuning kubeVirtTuning, migration migrationTuning, smbios map[string]any, eviction string) *unstructured.Unstructured {
	return object("kubevirt.io/v1", "KubeVirt", kubevirtNamespace, "kubevirt", map[string]any{
		"imagePullPolicy": "IfNotPresent",
		"configuration": withSMBIOS(map[string]any{
			"commonInstancetypesDeployment": map[string]any{"enabled": true},
			"vmStateStorageClass":           "vm-state",
			"evictionStrategy":              eviction,
			"supportContainerResources":     supportContainerResources(),
			"migrations":                    migrationSettings(migration, tuning.ParallelMigrations),
			"developerConfiguration": map[string]any{
				"useEmulation":       emulation,
				"featureGates":       []any{"CPUManager", "HostDevices", "EnableVirtioFsStorageVolumes"},
				"cpuAllocationRatio": tuning.CPUAllocationRatio,
				"memoryOvercommit":   tuning.MemoryOvercommit,
			},
		}, smbios),
		// No Evict: it shuts down every VM that cannot live-migrate.
		"workloadUpdateStrategy": map[string]any{"workloadUpdateMethods": []any{"LiveMigrate"}},
	})
}

func parseEviction(values map[string]string) (string, error) {
	value := settings.OrDefault(values[keyEvictionStrategy], keyEvictionStrategy)
	definition, _ := settings.Lookup(keyEvictionStrategy)
	if err := definition.Validate(value); err != nil {
		return "", fmt.Errorf("%s: %w", keyEvictionStrategy, err)
	}
	return value, nil
}

func supportContainerResources() []any {
	return []any{map[string]any{
		"type":      "guest-console-log",
		"resources": map[string]any{"limits": map[string]any{"cpu": "100m", "memory": "120M"}},
	}}
}

func withSMBIOS(configuration, smbios map[string]any) map[string]any {
	if len(smbios) > 0 {
		configuration["smbios"] = smbios
	}
	return configuration
}

func cdi(proxy, noProxy string, controllers int) *unstructured.Unstructured {
	return object("cdi.kubevirt.io/v1beta1", "CDI", "", "cdi", map[string]any{
		"imagePullPolicy": "IfNotPresent",
		"config":          withImportProxy(map[string]any{"featureGates": []any{"HonorWaitForFirstConsumer"}, "podResourceRequirements": importerResources()}, proxy, noProxy),
		"infra":           cdiInfra(controllers),
		"workload":        linuxNodeSelector(),
	})
}

// cdiInfra runs the CDI controller (leader election), API server and upload
// proxy (both stateless) with the replicas of the control components: 2 with
// three or more controllers, else 1. CDI itself gives every Deployment a
// preferred anti-affinity on the host name for its own replicas
// (AddPodPreferredDuringSchedulingIgnoredDuringExecution in CDI). The budgets
// are in manifests/50-kubevirt.
func cdiInfra(controllers int) map[string]any {
	replicas := int64(release.ControlReplicas(controllers))
	infra := linuxNodeSelector()
	infra["apiServerReplicas"] = replicas
	infra["deploymentReplicas"] = replicas
	infra["uploadProxyReplicas"] = replicas
	return infra
}

func importerResources() map[string]any {
	return map[string]any{
		"requests": map[string]any{"cpu": "100m", "memory": "128Mi"},
		"limits":   map[string]any{"memory": "1Gi"},
	}
}

func withImportProxy(config map[string]any, proxy, noProxy string) map[string]any {
	if proxy == "" {
		return config
	}
	config["importProxy"] = map[string]any{"HTTPProxy": proxy, "HTTPSProxy": proxy, "noProxy": noProxy}
	return config
}

func linuxNodeSelector() map[string]any {
	return map[string]any{"nodeSelector": map[string]any{"kubernetes.io/os": "linux"}}
}
