package operator

import (
	"context"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
)

func validContainer(name string) *computev1.Container {
	return &computev1.Container{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: computev1.ContainerSpec{
			Image:   "registry.test/web:1",
			Command: []string{"/bin/web"},
			Args:    []string{"--port", "8080"},
			Env: []computev1.ContainerEnvVar{
				{Name: "MODE", Value: ptr.To("prod")},
				{Name: "TOKEN", ValueFrom: &computev1.ContainerEnvSource{SecretKeyRef: &computev1.ContainerSecretKeyRef{Name: "creds", Key: "token"}}},
			},
			Ports:   []computev1.ContainerPort{{Name: "http", Port: 8080, Protocol: "TCP"}},
			FSGroup: ptr.To(int64(1000)),
			Probes: &computev1.ContainerProbes{
				Liveness:  &computev1.ContainerProbe{Exec: &computev1.ContainerExec{Command: []string{"true"}}},
				Readiness: &computev1.ContainerProbe{Exec: &computev1.ContainerExec{Command: []string{"true"}}},
			},
			ImagePullSecrets: []string{"registry-credentials"},
			Network:          computev1.ContainerNetwork{SubnetRef: "default", SecurityGroups: []string{"web"}},
		},
	}
}

func TestContainerEnvEmptyValue(t *testing.T) {
	c, _ := StartTestEnv(t)
	ctx := context.Background()
	container := validContainer("env-empty")
	container.Spec.Env = []computev1.ContainerEnvVar{{Name: "EMPTY", Value: ptr.To("")}, {Name: "UNSET", ValueFrom: &computev1.ContainerEnvSource{SecretKeyRef: &computev1.ContainerSecretKeyRef{Name: "s", Key: "k"}}}}
	if err := c.Create(ctx, container); err != nil {
		t.Fatalf("an empty env value must be accepted: %v", err)
	}
	var fresh computev1.Container
	if err := c.Get(ctx, client.ObjectKeyFromObject(container), &fresh); err != nil {
		t.Fatal(err)
	}
	if got := fresh.Spec.Env[0].Value; got == nil || *got != "" {
		t.Fatalf("the empty value must stay set: %v", got)
	}
	if fresh.Spec.Env[1].Value != nil {
		t.Fatal("an unset value must stay unset")
	}
}

func TestContainerDefaults(t *testing.T) {
	c, _ := StartTestEnv(t)
	ctx := context.Background()
	bare := &computev1.Container{ObjectMeta: metav1.ObjectMeta{Name: "bare", Namespace: "default"}, Spec: computev1.ContainerSpec{Image: "registry.test/web:1"}}
	createValid(t, c, bare)
	var fresh computev1.Container
	if err := c.Get(ctx, client.ObjectKeyFromObject(bare), &fresh); err != nil {
		t.Fatal(err)
	}
	got := map[string]string{
		"requests.cpu":    fresh.Spec.Resources.Requests.CPU.String(),
		"requests.memory": fresh.Spec.Resources.Requests.Memory.String(),
		"limits.cpu":      fresh.Spec.Resources.Limits.CPU.String(),
		"limits.memory":   fresh.Spec.Resources.Limits.Memory.String(),
		"subnetRef":       fresh.Spec.Network.SubnetRef,
	}
	want := map[string]string{"requests.cpu": "100m", "requests.memory": "128Mi", "limits.cpu": "500m", "limits.memory": "512Mi", "subnetRef": "default"}
	for key, value := range want {
		if got[key] != value {
			t.Errorf("%s = %q, want %q", key, got[key], value)
		}
	}
	if fresh.Spec.Replicas != nil || fresh.Spec.Autoscale != nil {
		t.Fatalf("replicas and autoscale have no default: %+v", fresh.Spec)
	}

	port := validContainer("port-default")
	port.Spec.Ports = []computev1.ContainerPort{{Port: 53, Protocol: ""}}
	createValid(t, c, port)
	if err := c.Get(ctx, client.ObjectKeyFromObject(port), &fresh); err != nil {
		t.Fatal(err)
	}
	if fresh.Spec.Ports[0].Protocol != "TCP" {
		t.Fatalf("protocol must default to TCP: %q", fresh.Spec.Ports[0].Protocol)
	}
}

func TestContainerValidation(t *testing.T) {
	c, _ := StartTestEnv(t)
	ctx := context.Background()

	valid := validContainer("web")
	createValid(t, c, valid)
	valid.Status.Phase = "Running"
	valid.Status.Replicas = 2
	valid.Status.ReadyReplicas = 2
	valid.Status.Addresses = []string{"10.0.0.4", "10.0.0.5"}
	valid.Status.Deployment = "web"
	if err := c.Status().Update(ctx, valid); err != nil {
		t.Fatalf("status must be writable through the status subresource: %v", err)
	}
	valid.Status.Phase = "Paused"
	requireInvalid(t, c.Status().Update(ctx, valid), "Unsupported value")

	stopped := validContainer("stopped")
	stopped.Spec.Replicas = ptr.To(int32(0))
	createValid(t, c, stopped)
	var fresh computev1.Container
	if err := c.Get(ctx, client.ObjectKeyFromObject(stopped), &fresh); err != nil {
		t.Fatal(err)
	}
	if fresh.Spec.Replicas == nil || *fresh.Spec.Replicas != 0 {
		t.Fatalf("replicas 0 must persist: %v", fresh.Spec.Replicas)
	}

	scaled := validContainer("scaled")
	scaled.Spec.Replicas = ptr.To(int32(20))
	createValid(t, c, scaled)

	autoscaled := validContainer("autoscaled")
	autoscaled.Spec.Autoscale = &computev1.ContainerAutoscale{Min: 1, Max: 5, CPUPercent: ptr.To(int32(70))}
	createValid(t, c, autoscaled)

	pinned := validContainer("pinned")
	pinned.Spec.Network.Address = "10.0.0.50"
	pinned.Spec.Replicas = ptr.To(int32(1))
	pinned.Spec.Strategy = "Recreate"
	createValid(t, c, pinned)

	shared := validContainer("with-shares")
	shared.Spec.FSGroup = nil
	shared.Spec.Replicas = ptr.To(int32(3))
	shared.Spec.Strategy = "RollingUpdate"
	shared.Spec.Shares = []computev1.ContainerShare{{ShareRef: "data", MountPath: "/data"}, {ShareRef: "cache", MountPath: "/cache"}}
	createValid(t, c, shared)

	scaledShare := validContainer("autoscaled-share")
	scaledShare.Spec.FSGroup = nil
	scaledShare.Spec.Autoscale = &computev1.ContainerAutoscale{Min: 1, Max: 3}
	scaledShare.Spec.Shares = []computev1.ContainerShare{{ShareRef: "data", MountPath: "/data"}}
	createValid(t, c, scaledShare)
}

func TestContainerRefusesWrongMixes(t *testing.T) {
	c, _ := StartTestEnv(t)
	cases := []struct {
		name   string
		mutate func(*computev1.Container)
		want   string
	}{
		{"replicas-and-autoscale", func(x *computev1.Container) {
			x.Spec.Replicas = ptr.To(int32(2))
			x.Spec.Autoscale = &computev1.ContainerAutoscale{Min: 1, Max: 3}
		}, "replicas and autoscale exclude each other"},
		{"address-with-two-replicas", func(x *computev1.Container) {
			x.Spec.Network.Address = "10.0.0.50"
			x.Spec.Replicas = ptr.To(int32(2))
		}, "address needs replicas of at most 1 and no autoscale"},
		{"address-with-autoscale", func(x *computev1.Container) {
			x.Spec.Network.Address = "10.0.0.50"
			x.Spec.Autoscale = &computev1.ContainerAutoscale{Min: 1, Max: 3}
		}, "address needs replicas of at most 1 and no autoscale"},
		{"address-not-ipv4", func(x *computev1.Container) { x.Spec.Network.Address = "fd00::1" }, "address must be an IPv4 address"},
		{"share-with-fs-group", func(x *computev1.Container) {
			x.Spec.Shares = []computev1.ContainerShare{{ShareRef: "data", MountPath: "/data"}}
		}, "fsGroup cannot be set together with shares"},
		{"pinned-rolling-update", func(x *computev1.Container) {
			x.Spec.Network.Address = "10.0.0.50"
			x.Spec.Strategy = "RollingUpdate"
		}, "address and addresses need the strategy Recreate"},
		{"addresses-with-too-many-replicas", func(x *computev1.Container) {
			x.Spec.Network.Addresses = []string{"10.0.0.50", "10.0.0.51"}
			x.Spec.Replicas = ptr.To(int32(3))
			x.Spec.Strategy = "Recreate"
		}, "addresses need replicas of at most the number of addresses and no autoscale"},
		{"addresses-with-autoscale", func(x *computev1.Container) {
			x.Spec.Network.Addresses = []string{"10.0.0.50", "10.0.0.51"}
			x.Spec.Autoscale = &computev1.ContainerAutoscale{Min: 1, Max: 2}
		}, "addresses need replicas of at most the number of addresses and no autoscale"},
		{"addresses-rolling-update", func(x *computev1.Container) {
			x.Spec.Network.Addresses = []string{"10.0.0.50", "10.0.0.51"}
			x.Spec.Strategy = "RollingUpdate"
		}, "address and addresses need the strategy Recreate"},
		{"address-and-addresses", func(x *computev1.Container) {
			x.Spec.Network.Address = "10.0.0.50"
			x.Spec.Network.Addresses = []string{"10.0.0.51"}
		}, "set address or addresses, not both"},
		{"addresses-not-ipv4", func(x *computev1.Container) { x.Spec.Network.Addresses = []string{"fd00::1"} }, "addresses must be IPv4 addresses"},
		{"addresses-duplicate", func(x *computev1.Container) { x.Spec.Network.Addresses = []string{"10.0.0.50", "10.0.0.50"} }, "Duplicate value"},
		{"too-many-replicas", func(x *computev1.Container) { x.Spec.Replicas = ptr.To(int32(21)) }, "spec.replicas"},
		{"negative-replicas", func(x *computev1.Container) { x.Spec.Replicas = ptr.To(int32(-1)) }, "spec.replicas"},
		{"unknown-strategy", func(x *computev1.Container) { x.Spec.Strategy = "Blue" }, "Unsupported value"},
		{"empty-image", func(x *computev1.Container) { x.Spec.Image = "" }, "spec.image"},
		{"too-many-ports", func(x *computev1.Container) {
			x.Spec.Ports = nil
			for port := int32(1); port <= 9; port++ {
				x.Spec.Ports = append(x.Spec.Ports, computev1.ContainerPort{Port: port, Protocol: "TCP"})
			}
		}, "spec.ports"},
		{"duplicate-port", func(x *computev1.Container) {
			x.Spec.Ports = []computev1.ContainerPort{{Port: 80, Protocol: "TCP"}, {Port: 80, Protocol: "TCP"}}
		}, "a port and protocol can be listed once"},
		{"port-zero", func(x *computev1.Container) { x.Spec.Ports = []computev1.ContainerPort{{Port: 0, Protocol: "TCP"}} }, "spec.ports"},
		{"port-protocol", func(x *computev1.Container) { x.Spec.Ports = []computev1.ContainerPort{{Port: 80, Protocol: "ICMP"}} }, "Unsupported value"},
		{"env-both", func(x *computev1.Container) {
			x.Spec.Env = []computev1.ContainerEnvVar{{Name: "A", Value: ptr.To("1"), ValueFrom: &computev1.ContainerEnvSource{SecretKeyRef: &computev1.ContainerSecretKeyRef{Name: "s", Key: "k"}}}}
		}, "set exactly one of value and valueFrom"},
		{"env-neither", func(x *computev1.Container) { x.Spec.Env = []computev1.ContainerEnvVar{{Name: "A"}} }, "set exactly one of value and valueFrom"},
		{"env-name", func(x *computev1.Container) {
			x.Spec.Env = []computev1.ContainerEnvVar{{Name: "1=A", Value: ptr.To("1")}}
		}, "spec.env"},
		{"env-duplicate", func(x *computev1.Container) {
			x.Spec.Env = []computev1.ContainerEnvVar{{Name: "A", Value: ptr.To("1")}, {Name: "A", Value: ptr.To("2")}}
		}, "Duplicate value"},
		{"request-above-limit", func(x *computev1.Container) {
			x.Spec.Resources.Requests.CPU = ptr.To(resource.MustParse("2"))
			x.Spec.Resources.Limits.CPU = ptr.To(resource.MustParse("1"))
		}, "requests must not be above limits"},
		{"memory-request-above-limit", func(x *computev1.Container) {
			x.Spec.Resources.Requests.Memory = ptr.To(resource.MustParse("2Gi"))
			x.Spec.Resources.Limits.Memory = ptr.To(resource.MustParse("1Gi"))
		}, "requests must not be above limits"},
		{"limit-above-maximum", func(x *computev1.Container) {
			x.Spec.Resources.Limits.CPU = ptr.To(resource.MustParse("33"))
		}, "limits.cpu must be at most 32"},
		{"probe-without-handler", func(x *computev1.Container) { x.Spec.Probes.Liveness = &computev1.ContainerProbe{} }, "a probe needs exactly one handler"},
		{"empty-exec", func(x *computev1.Container) {
			x.Spec.Probes.Readiness = &computev1.ContainerProbe{Exec: &computev1.ContainerExec{}}
		}, "spec.probes.readiness.exec.command"},
		{"autoscale-min-above-max", func(x *computev1.Container) { x.Spec.Autoscale = &computev1.ContainerAutoscale{Min: 4, Max: 3} }, "min must not be above max"},
		{"autoscale-max", func(x *computev1.Container) { x.Spec.Autoscale = &computev1.ContainerAutoscale{Min: 1, Max: 21} }, "spec.autoscale.max"},
		{"autoscale-percent", func(x *computev1.Container) {
			x.Spec.Autoscale = &computev1.ContainerAutoscale{Min: 1, Max: 3, CPUPercent: ptr.To(int32(101))}
		}, "spec.autoscale.cpuPercent"},
		{"too-many-shares", func(x *computev1.Container) {
			x.Spec.FSGroup = nil
			for i := 0; i < 9; i++ {
				x.Spec.Shares = append(x.Spec.Shares, computev1.ContainerShare{ShareRef: "s" + string(rune('a'+i)), MountPath: "/m" + string(rune('a'+i))})
			}
		}, "spec.shares"},
		{"duplicate-share", func(x *computev1.Container) {
			x.Spec.FSGroup = nil
			x.Spec.Shares = []computev1.ContainerShare{{ShareRef: "data", MountPath: "/a"}, {ShareRef: "data", MountPath: "/b"}}
		}, "a file share can be listed once"},
		{"duplicate-mount-path", func(x *computev1.Container) {
			x.Spec.FSGroup = nil
			x.Spec.Shares = []computev1.ContainerShare{{ShareRef: "one", MountPath: "/a"}, {ShareRef: "two", MountPath: "/a"}}
		}, "a mount path can be used once"},
		{"relative-mount-path", func(x *computev1.Container) {
			x.Spec.FSGroup = nil
			x.Spec.Shares = []computev1.ContainerShare{{ShareRef: "data", MountPath: "data"}}
		}, "spec.shares[0].mountPath"},
		{"share-name-too-long", func(x *computev1.Container) {
			x.Spec.FSGroup = nil
			x.Spec.Shares = []computev1.ContainerShare{{ShareRef: strings.Repeat("a", 37), MountPath: "/data"}}
		}, "spec.shares[0].shareRef"},
		{"too-many-groups", func(x *computev1.Container) {
			x.Spec.Network.SecurityGroups = []string{"a", "b", "c", "d", "e", "f", "g", "h", "i"}
		}, "spec.network.securityGroups"},
		{"name-too-long", func(x *computev1.Container) { x.Name = strings.Repeat("a", 53) }, "the name must have at most 52 characters"},
		{"name-uppercase", func(x *computev1.Container) { x.Name = "Web" }, "the name must be a DNS label"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			x := validContainer("mix-" + tc.name)
			tc.mutate(x)
			createInvalid(t, c, x, tc.want)
		})
	}
}

func TestContainerNetworkIsImmutable(t *testing.T) {
	c, _ := StartTestEnv(t)
	ctx := context.Background()
	pinned := validContainer("immutable")
	pinned.Spec.Network.Address = "10.0.0.60"
	pinned.Spec.Replicas = ptr.To(int32(1))
	createValid(t, c, pinned)

	var fresh computev1.Container
	get := func() *computev1.Container {
		if err := c.Get(ctx, client.ObjectKeyFromObject(pinned), &fresh); err != nil {
			t.Fatal(err)
		}
		return fresh.DeepCopy()
	}
	moved := get()
	moved.Spec.Network.Address = "10.0.0.61"
	updateInvalid(t, c, moved, "address is immutable")
	cleared := get()
	cleared.Spec.Network.Address = ""
	updateInvalid(t, c, cleared, "address is immutable")
	elsewhere := get()
	elsewhere.Spec.Network.SubnetRef = "other"
	updateInvalid(t, c, elsewhere, "subnetRef is immutable")
	image := get()
	image.Spec.Image = "registry.test/web:2"
	if err := c.Update(ctx, image); err != nil {
		t.Fatalf("the image must change in place: %v", err)
	}

	free := validContainer("free-address")
	createValid(t, c, free)
	assigned := &computev1.Container{}
	if err := c.Get(ctx, client.ObjectKeyFromObject(free), assigned); err != nil {
		t.Fatal(err)
	}
	assigned.Spec.Network.Address = "10.0.0.62"
	updateInvalid(t, c, assigned, "address is immutable")
}

func TestContainerAddressesAreImmutablePerEntry(t *testing.T) {
	c, _ := StartTestEnv(t)
	ctx := context.Background()
	listed := validContainer("listed")
	listed.Spec.Network.Addresses = []string{"10.0.0.70", "10.0.0.71", "10.0.0.72"}
	listed.Spec.Replicas = ptr.To(int32(3))
	listed.Spec.Strategy = "Recreate"
	createValid(t, c, listed)

	var fresh computev1.Container
	get := func() *computev1.Container {
		if err := c.Get(ctx, client.ObjectKeyFromObject(listed), &fresh); err != nil {
			t.Fatal(err)
		}
		return fresh.DeepCopy()
	}
	changed := get()
	changed.Spec.Network.Addresses[1] = "10.0.0.75"
	updateInvalid(t, c, changed, "addresses entries are immutable")
	removed := get()
	removed.Spec.Network.Addresses = removed.Spec.Network.Addresses[:2]
	removed.Spec.Replicas = ptr.To(int32(2))
	updateInvalid(t, c, removed, "addresses entries are immutable")
	cleared := get()
	cleared.Spec.Network.Addresses = nil
	cleared.Spec.Replicas = ptr.To(int32(1))
	updateInvalid(t, c, cleared, "addresses entries are immutable")
	grown := get()
	grown.Spec.Network.Addresses = append(grown.Spec.Network.Addresses, "10.0.0.73")
	grown.Spec.Replicas = ptr.To(int32(4))
	if err := c.Update(ctx, grown); err != nil {
		t.Fatalf("an entry must be addable: %v", err)
	}
	scaled := get()
	scaled.Spec.Replicas = ptr.To(int32(1))
	if err := c.Update(ctx, scaled); err != nil {
		t.Fatalf("scaling down inside the list must work: %v", err)
	}
}
