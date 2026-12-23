package container

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
	networkv1 "github.com/cloudyfolks-io/bedrock/api/network/v1alpha1"
	storagev1 "github.com/cloudyfolks-io/bedrock/api/storage/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/network"
)

func labelsOf(namespace, name string) map[string]string {
	return commonv1.TenantLabels(Kind, name, "acme", "web")
}

func resolveContainer(t *testing.T, c client.Client, container computev1.Container) (RenderInput, *Gate) {
	t.Helper()
	in, gate, err := newResolver(c).Resolve(context.Background(), container, labelsOf(container.Namespace, container.Name))
	must(t, err)
	return in, gate
}

func requireGate(t *testing.T, gate *Gate, reason string) {
	t.Helper()
	if gate == nil || gate.Reason != reason {
		t.Fatalf("gate %+v, want reason %s", gate, reason)
	}
}

func TestResolveFillsTheRenderInput(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	container := createContainer(t, c, ns, "web", func(s *computev1.ContainerSpec) {
		s.Network.SecurityGroups = []string{"web"}
		s.Network.Address = "10.100.0.50"
	})
	in, gate := resolveContainer(t, c, container)
	if gate != nil {
		t.Fatalf("gate %+v", gate)
	}
	want := network.NIC{Namespace: ns, Subnet: "default", Address: "10.100.0.50", SecurityGroups: []string{"web"}}
	if !reflect.DeepEqual(in.NIC, want) {
		t.Fatalf("nic %+v", in.NIC)
	}
	if in.RuntimeClass != "kata" || in.Container.Name != "web" || in.Labels[commonv1.LabelKind] != "Container" {
		t.Fatalf("input %+v", in)
	}
}

func TestResolveRefusesAnotherNamespaceWithoutLabelsInTheController(t *testing.T) {
	if _, ok := OwnerLabels("web", corev1Namespace(nil)); ok {
		t.Fatal("a namespace without labels is not a project")
	}
	labels, ok := OwnerLabels("web", corev1Namespace(map[string]string{commonv1.LabelTenant: "acme", commonv1.LabelProject: "web"}))
	if !ok || !reflect.DeepEqual(labels, commonv1.TenantLabels("Container", "web", "acme", "web")) {
		t.Fatalf("labels %v %v", labels, ok)
	}
}

func TestResolveSubnetNotFound(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	container := createContainer(t, c, ns, "web", func(s *computev1.ContainerSpec) { s.Network.SubnetRef = "missing" })
	_, gate := resolveContainer(t, c, container)
	requireGate(t, gate, ReasonSubnetNotFound)
}

func TestResolveSubnetNotReady(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	createSubnet(t, c, ns, "slow", metav1.ConditionFalse)
	container := createContainer(t, c, ns, "web", func(s *computev1.ContainerSpec) { s.Network.SubnetRef = "slow" })
	_, gate := resolveContainer(t, c, container)
	requireGate(t, gate, ReasonSubnetNotReady)
}

func TestResolveSubnetNetworkWithoutVpc(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	other := &networkv1.Network{ObjectMeta: metav1.ObjectMeta{Name: "novpc" + uniqueNamespaceSuffix()}, Spec: networkv1.NetworkSpec{TenantRef: "novpc", CIDRs: []string{"10.200.0.0/16"}}}
	createObject(t, c, other)
	subnet := &networkv1.Subnet{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "orphan"}, Spec: networkv1.SubnetSpec{NetworkRef: other.Name, CIDR: "10.200.0.0/24"}}
	createObject(t, c, subnet)
	updateStatus(t, c, subnet, func(s *networkv1.Subnet) { s.Status.Conditions = readyConditions(metav1.ConditionTrue) })
	container := createContainer(t, c, ns, "web", func(s *computev1.ContainerSpec) { s.Network.SubnetRef = "orphan" })
	_, gate := resolveContainer(t, c, container)
	requireGate(t, gate, ReasonSubnetNotReady)
	if !strings.Contains(gate.Message, "network") {
		t.Fatalf("message %q", gate.Message)
	}
}

func TestResolveDNSServersOfTheSubnetThenOfTheSetting(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	container := createContainer(t, c, ns, "web", noMutation)
	in, gate := resolveContainer(t, c, container)
	if gate != nil || len(in.DNSServers) != 0 {
		t.Fatalf("gate %+v dns %v", gate, in.DNSServers)
	}
	custom := &networkv1.Subnet{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "custom"}, Spec: networkv1.SubnetSpec{NetworkRef: "acme", CIDR: "10.100.1.0/24", DNSServers: []string{"10.100.1.2"}}}
	createObject(t, c, custom)
	updateStatus(t, c, custom, func(s *networkv1.Subnet) { s.Status.Conditions = readyConditions(metav1.ConditionTrue) })
	withDNS := createContainer(t, c, ns, "dns", func(s *computev1.ContainerSpec) { s.Network.SubnetRef = "custom" })
	in, gate = resolveContainer(t, c, withDNS)
	if gate != nil || !reflect.DeepEqual(in.DNSServers, []string{"10.100.1.2"}) {
		t.Fatalf("gate %+v dns %v", gate, in.DNSServers)
	}
}

func TestResolveAddressOutsideSubnet(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	container := createContainer(t, c, ns, "web", func(s *computev1.ContainerSpec) { s.Network.Address = "10.101.0.5" })
	_, gate := resolveContainer(t, c, container)
	requireGate(t, gate, ReasonAddressOutsideSubnet)
}

func TestResolveAddressReserved(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	container := createContainer(t, c, ns, "web", func(s *computev1.ContainerSpec) { s.Network.Address = "10.100.0.0" })
	_, gate := resolveContainer(t, c, container)
	requireGate(t, gate, ReasonAddressReserved)
}

func TestResolveAddressPinnedByAnOlderContainer(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	pin := func(s *computev1.ContainerSpec) { s.Network.Address = "10.100.0.60" }
	first := createContainer(t, c, ns, "first", pin)
	time.Sleep(1100 * time.Millisecond)
	second := createContainer(t, c, ns, "second", pin)
	if _, gate := resolveContainer(t, c, first); gate != nil {
		t.Fatalf("the older container keeps the address: %+v", gate)
	}
	_, gate := resolveContainer(t, c, second)
	requireGate(t, gate, ReasonAddressInUse)
	if !strings.Contains(gate.Message, "first") {
		t.Fatalf("message %q", gate.Message)
	}
}

func TestResolveAddressAllocatedToAnotherPod(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	createFabricIP(t, c, "other-pod."+ns, ns, "other-pod", network.FabricName(ns, "default"), "10.100.0.70")
	container := createContainer(t, c, ns, "web", func(s *computev1.ContainerSpec) { s.Network.Address = "10.100.0.70" })
	_, gate := resolveContainer(t, c, container)
	requireGate(t, gate, ReasonAddressInUse)
}

func TestResolveAddressHeldByAPodOfTheSameContainerIsFree(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	container := createContainer(t, c, ns, "web", func(s *computev1.ContainerSpec) { s.Network.Address = "10.100.0.80" })
	createPod(t, c, ns, "web-6d8f-abcde", "web")
	createFabricIP(t, c, "web-6d8f-abcde."+ns, ns, "web-6d8f-abcde", network.FabricName(ns, "default"), "10.100.0.80")
	if _, gate := resolveContainer(t, c, container); gate != nil {
		t.Fatalf("a pod of the container may hold the address: %+v", gate)
	}
}

func TestResolveSecurityGroupNotReady(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	createSecurityGroup(t, c, ns, "slow", metav1.ConditionFalse)
	for _, name := range []string{"slow", "missing"} {
		container := createContainer(t, c, ns, "web-"+name, func(s *computev1.ContainerSpec) { s.Network.SecurityGroups = []string{name} })
		_, gate := resolveContainer(t, c, container)
		requireGate(t, gate, ReasonSecurityGroupNotReady)
	}
}

func TestResolveWaitsForTheDefaultGroup(t *testing.T) {
	c, _ := startEnv(t)
	ns := uniqueNamespace(t, c)
	ensureNetwork(t, c)
	createSubnet(t, c, ns, "default", metav1.ConditionTrue)
	ensureRuntimeClass(t, c, "kata")
	container := createContainer(t, c, ns, "web", noMutation)
	_, gate := resolveContainer(t, c, container)
	requireGate(t, gate, ReasonWaitingForDefaultGroup)
	ensureDefaultGroup(t, c, ns)
	if _, gate := resolveContainer(t, c, container); gate != nil {
		t.Fatalf("gate %+v", gate)
	}
}

func TestResolveShareNotFound(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	container := createContainer(t, c, ns, "web", func(s *computev1.ContainerSpec) {
		s.Shares = []computev1.ContainerShare{{ShareRef: "missing", MountPath: "/data"}}
	})
	_, gate := resolveContainer(t, c, container)
	requireGate(t, gate, ReasonShareNotFound)
	if !strings.Contains(gate.Message, "missing") {
		t.Fatalf("message %q", gate.Message)
	}
}

func TestResolveShareNotReady(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	createShare(t, c, ns, "new", "")
	createShare(t, c, ns, "failed", metav1.ConditionFalse)
	createShare(t, c, ns, "going", metav1.ConditionTrue)
	going := &storagev1.FileShare{}
	must(t, c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: "going"}, going))
	going.Finalizers = []string{"test/keep"}
	must(t, c.Update(context.Background(), going))
	must(t, c.Delete(context.Background(), going))
	for _, name := range []string{"new", "failed", "going"} {
		container := createContainer(t, c, ns, "web-"+name, func(s *computev1.ContainerSpec) {
			s.Shares = []computev1.ContainerShare{{ShareRef: name, MountPath: "/data"}}
		})
		_, gate := resolveContainer(t, c, container)
		requireGate(t, gate, ReasonShareNotReady)
	}
}

func TestResolveManyContainersUseOneShare(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	createShare(t, c, ns, "data", metav1.ConditionTrue)
	mount := func(s *computev1.ContainerSpec) {
		s.Replicas = ptr.To(int32(3))
		s.Shares = []computev1.ContainerShare{{ShareRef: "data", MountPath: "/data"}}
	}
	for _, name := range []string{"first", "second"} {
		if _, gate := resolveContainer(t, c, createContainer(t, c, ns, name, mount)); gate != nil {
			t.Fatalf("%s: gate %+v", name, gate)
		}
	}
}

func TestResolveRuntimeUnavailable(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	setRuntimeSetting(t, c, "no-such-class")
	container := createContainer(t, c, ns, "web", noMutation)
	_, gate := resolveContainer(t, c, container)
	requireGate(t, gate, ReasonRuntimeUnavailable)
	if !strings.Contains(gate.Message, "no-such-class") || !strings.Contains(gate.Message, RuntimeSetting) {
		t.Fatalf("message %q", gate.Message)
	}
}

func TestResolveRuntimeFollowsTheSetting(t *testing.T) {
	cases := []struct {
		value string
		want  string
	}{{"", "kata"}, {"kata", "kata"}, {RuntimeNone, ""}, {"gvisor", "gvisor"}}
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	ensureRuntimeClass(t, c, "gvisor")
	container := createContainer(t, c, ns, "web", noMutation)
	for _, tc := range cases {
		setRuntimeSetting(t, c, tc.value)
		in, gate := resolveContainer(t, c, container)
		if gate != nil || in.RuntimeClass != tc.want {
			t.Fatalf("value %q: gate %+v runtime %q, want %q", tc.value, gate, in.RuntimeClass, tc.want)
		}
	}
}

func TestResolveRuntimeWithoutASettingObjectUsesKata(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	container := createContainer(t, c, ns, "web", noMutation)
	in, gate := resolveContainer(t, c, container)
	if gate != nil || in.RuntimeClass != "kata" {
		t.Fatalf("gate %+v runtime %q", gate, in.RuntimeClass)
	}
}

func TestResolvePullSecretNotFound(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	createPullSecret(t, c, ns, "registry")
	good := createContainer(t, c, ns, "good", func(s *computev1.ContainerSpec) { s.ImagePullSecrets = []string{"registry"} })
	if _, gate := resolveContainer(t, c, good); gate != nil {
		t.Fatalf("gate %+v", gate)
	}
	bad := createContainer(t, c, ns, "bad", func(s *computev1.ContainerSpec) { s.ImagePullSecrets = []string{"registry", "missing"} })
	_, gate := resolveContainer(t, c, bad)
	requireGate(t, gate, ReasonPullSecretNotFound)
}

func TestResolveRefusesAPullSecretWithoutADockerConfig(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	createObject(t, c, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "kept"}, Type: corev1.SecretTypeOpaque, Data: map[string][]byte{"username": []byte("robot")}})
	container := createContainer(t, c, ns, "kept-pull", func(s *computev1.ContainerSpec) { s.ImagePullSecrets = []string{"kept"} })
	_, gate := resolveContainer(t, c, container)
	requireGate(t, gate, ReasonSecretTypeInvalid)
}

func TestHasDockerConfigNeedsTheKeyOfTheType(t *testing.T) {
	cases := []struct {
		secret corev1.Secret
		want   bool
	}{
		{corev1.Secret{Type: corev1.SecretTypeDockerConfigJson, Data: map[string][]byte{corev1.DockerConfigJsonKey: []byte("{}")}}, true},
		{corev1.Secret{Type: corev1.SecretTypeDockercfg, Data: map[string][]byte{corev1.DockerConfigKey: []byte("{}")}}, true},
		{corev1.Secret{Type: corev1.SecretTypeDockerConfigJson}, false},
		{corev1.Secret{Type: corev1.SecretTypeDockercfg, Data: map[string][]byte{corev1.DockerConfigJsonKey: []byte("{}")}}, false},
		{corev1.Secret{Type: corev1.SecretTypeOpaque, Data: map[string][]byte{"username": []byte("robot")}}, false},
	}
	for i, tc := range cases {
		if got := hasDockerConfig(tc.secret); got != tc.want {
			t.Errorf("case %d: got %v", i, got)
		}
	}
}

func TestResolveFillsTheAddressList(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	container := createContainer(t, c, ns, "web", func(s *computev1.ContainerSpec) {
		s.Network.Addresses = []string{"10.100.0.51", "10.100.0.52"}
	})
	in, gate := resolveContainer(t, c, container)
	if gate != nil {
		t.Fatalf("gate %+v", gate)
	}
	if !reflect.DeepEqual(in.NIC.Addresses, []string{"10.100.0.51", "10.100.0.52"}) || in.NIC.Address != "" {
		t.Fatalf("nic %+v", in.NIC)
	}
}

func TestResolveAddressListRefusesAnEntryOutsideTheSubnet(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	container := createContainer(t, c, ns, "web", func(s *computev1.ContainerSpec) {
		s.Network.Addresses = []string{"10.100.0.51", "10.101.0.5"}
	})
	_, gate := resolveContainer(t, c, container)
	requireGate(t, gate, ReasonAddressOutsideSubnet)
}

func TestResolveAddressListRefusesAReservedEntry(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	container := createContainer(t, c, ns, "web", func(s *computev1.ContainerSpec) {
		s.Network.Addresses = []string{"10.100.0.51", "10.100.0.0"}
	})
	_, gate := resolveContainer(t, c, container)
	requireGate(t, gate, ReasonAddressReserved)
}

func TestResolveAddressListIsPinnedByAnOlderContainer(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	first := createContainer(t, c, ns, "first", func(s *computev1.ContainerSpec) { s.Network.Address = "10.100.0.62" })
	time.Sleep(1100 * time.Millisecond)
	second := createContainer(t, c, ns, "second", func(s *computev1.ContainerSpec) {
		s.Network.Addresses = []string{"10.100.0.61", "10.100.0.62"}
	})
	if _, gate := resolveContainer(t, c, first); gate != nil {
		t.Fatalf("the older container keeps the address: %+v", gate)
	}
	_, gate := resolveContainer(t, c, second)
	requireGate(t, gate, ReasonAddressInUse)
	if !strings.Contains(gate.Message, "first") || !strings.Contains(gate.Message, "10.100.0.62") {
		t.Fatalf("message %q", gate.Message)
	}
}

func TestResolveAddressListRefusesAnEntryHeldByAnotherPod(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	createFabricIP(t, c, "other-pod."+ns, ns, "other-pod", network.FabricName(ns, "default"), "10.100.0.72")
	container := createContainer(t, c, ns, "web", func(s *computev1.ContainerSpec) {
		s.Network.Addresses = []string{"10.100.0.71", "10.100.0.72"}
	})
	_, gate := resolveContainer(t, c, container)
	requireGate(t, gate, ReasonAddressInUse)
}

func TestResolveAddressListAcceptsEntriesHeldByItsOwnPods(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	container := createContainer(t, c, ns, "web", func(s *computev1.ContainerSpec) {
		s.Network.Addresses = []string{"10.100.0.81", "10.100.0.82"}
	})
	createPod(t, c, ns, "web-6d8f-abcde", "web")
	createFabricIP(t, c, "web-6d8f-abcde."+ns, ns, "web-6d8f-abcde", network.FabricName(ns, "default"), "10.100.0.81")
	if _, gate := resolveContainer(t, c, container); gate != nil {
		t.Fatalf("a pod of the container may hold an entry: %+v", gate)
	}
}
