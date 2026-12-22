package compute

import (
	"reflect"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/network"
	"github.com/cloudyfolks-io/bedrock/internal/settings"
)

func renderFixture() RenderInput {
	vm := fixtureVM("acme-web", "web-1")
	vm.UID = types.UID("vm-uid")
	vm.Spec.CDROMs = []computev1.VMCDROM{{ImageRef: "install-iso"}}
	vm.Spec.Networks = []computev1.VMNetwork{{SubnetRef: "default", SecurityGroups: []string{"web"}, MACAddress: "52:54:00:12:34:56"}}
	vm.Spec.EvictionStrategy = computev1.EvictionStrategyLiveMigrate
	vm.Spec.Firmware = &computev1.VMFirmware{UEFI: true, SecureBoot: true, TPM: true}
	vm.Spec.CPU = &computev1.VMCPU{Dedicated: true, Model: "host-model"}
	vm.Spec.HostDevices = []computev1.VMHostDevice{{ClaimRef: "nvidia.com/GA102"}}
	vm.Spec.Scheduling = &computev1.VMScheduling{
		NodeSelector: map[string]string{"disk": "ssd"},
		Affinity: &corev1.Affinity{PodAntiAffinity: &corev1.PodAntiAffinity{RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{{
			LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "web"}},
			TopologyKey:   "kubernetes.io/hostname",
		}}}},
	}
	return RenderInput{
		VirtualMachine: vm,
		Labels:         commonv1.TenantLabels("VirtualMachine", "web-1", "acme", "web"),
		RootImage:      &ResolvedImage{Namespace: "bedrock-images", DataSource: "ubuntu-24-04", SizeGi: 3},
		CDROMs:         []ResolvedImage{{Namespace: "bedrock-images", DataSource: "iso-1", SizeGi: 1}},
		NICs:           []NIC{{Namespace: "acme-web", Subnet: "default", SecurityGroups: []string{"web"}, MAC: "52:54:00:12:34:56"}},
		SSHKeys:        []string{"ssh-ed25519 AAAAk1"},
		Volumes:        []ResolvedVolume{{Name: "data1", Bus: "scsi"}},
		UserData:       "#cloud-config\nhostname: web-1\n",
	}
}

func mustRender(t *testing.T, in RenderInput) Rendered {
	t.Helper()
	out, err := Render(in)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func templateSpec(t *testing.T, out Rendered) map[string]any {
	t.Helper()
	spec, found, _ := unstructured.NestedMap(out.VirtualMachine.Object, "spec", "template", "spec")
	if !found {
		t.Fatal("no template spec")
	}
	return spec
}

func list(t *testing.T, in map[string]any, path ...string) []any {
	t.Helper()
	out, found, err := unstructured.NestedSlice(in, path...)
	if !found || err != nil {
		t.Fatalf("no list at %v: %v", path, err)
	}
	return out
}

func TestDiskKey(t *testing.T) {
	if got := DiskKey("data1"); got != "5b41362bc82b7f3d56ed" {
		t.Fatal(got)
	}
}

func TestRenderDisksAndVolumes(t *testing.T) {
	spec := templateSpec(t, mustRender(t, renderFixture()))
	disks := list(t, spec, "domain", "devices", "disks")
	wantDisks := []any{
		map[string]any{"name": "rootdisk", "disk": map[string]any{"bus": "virtio"}, "bootOrder": int64(1)},
		map[string]any{"name": "cdrom-0", "cdrom": map[string]any{"readonly": true}, "bootOrder": int64(2)},
		map[string]any{"name": "vol-5b41362bc82b7f3d56ed", "disk": map[string]any{"bus": "scsi"}, "serial": "5b41362bc82b7f3d56ed"},
		map[string]any{"name": "cloudinit", "disk": map[string]any{"bus": "virtio"}},
	}
	if !reflect.DeepEqual(disks, wantDisks) {
		t.Fatalf("disks %+v", disks)
	}
	wantVolumes := []any{
		map[string]any{"name": "rootdisk", "dataVolume": map[string]any{"name": "web-1-root"}},
		map[string]any{"name": "cdrom-0", "dataVolume": map[string]any{"name": "web-1-cdrom-0"}},
		map[string]any{"name": "vol-5b41362bc82b7f3d56ed", "persistentVolumeClaim": map[string]any{"claimName": "data1", "hotpluggable": true}},
		map[string]any{"name": "cloudinit", "cloudInitNoCloud": map[string]any{"secretRef": map[string]any{"name": "web-1-cloudinit"}}},
	}
	if got := list(t, spec, "volumes"); !reflect.DeepEqual(got, wantVolumes) {
		t.Fatalf("volumes %+v", got)
	}
}

func TestRenderLeavesBusAndModelToThePreference(t *testing.T) {
	in := renderFixture()
	in.PreferredDiskBus = computev1.DiskBusSATA
	spec := templateSpec(t, mustRender(t, in))
	disks := list(t, spec, "domain", "devices", "disks")
	for _, disk := range []map[string]any{disks[0].(map[string]any), disks[len(disks)-1].(map[string]any)} {
		if _, found := disk["disk"].(map[string]any)["bus"]; found {
			t.Fatalf("disk %+v", disk)
		}
	}
	iface := list(t, spec, "domain", "devices", "interfaces")[0].(map[string]any)
	if _, found := iface["model"]; found {
		t.Fatalf("interface %+v", iface)
	}
}

func TestRenderNetworks(t *testing.T) {
	in := renderFixture()
	in.NICs = append(in.NICs, NIC{Namespace: "acme-web", Subnet: "db"})
	out := mustRender(t, in)
	spec := templateSpec(t, out)
	wantNetworks := []any{
		map[string]any{"name": "default", "multus": map[string]any{"networkName": "acme-web/default", "default": true}},
		map[string]any{"name": "db", "multus": map[string]any{"networkName": "acme-web/db"}},
	}
	if got := list(t, spec, "networks"); !reflect.DeepEqual(got, wantNetworks) {
		t.Fatalf("networks %+v", got)
	}
	wantInterfaces := []any{
		map[string]any{"name": "default", "bridge": map[string]any{}, "macAddress": "52:54:00:12:34:56"},
		map[string]any{"name": "db", "bridge": map[string]any{}},
	}
	if got := list(t, spec, "domain", "devices", "interfaces"); !reflect.DeepEqual(got, wantInterfaces) {
		t.Fatalf("interfaces %+v", got)
	}
	if auto, _, _ := unstructured.NestedBool(spec, "domain", "devices", "autoattachPodInterface"); auto {
		t.Fatal("autoattachPodInterface must be false")
	}
	annotations, labels := network.PodNetworkMetadata(in.NICs)
	gotAnnotations, _, _ := unstructured.NestedStringMap(out.VirtualMachine.Object, "spec", "template", "metadata", "annotations")
	gotLabels, _, _ := unstructured.NestedStringMap(out.VirtualMachine.Object, "spec", "template", "metadata", "labels")
	if !reflect.DeepEqual(gotAnnotations, annotations) || !reflect.DeepEqual(gotLabels, mergeLabels(in.Labels, labels)) {
		t.Fatalf("annotations %+v labels %+v", gotAnnotations, gotLabels)
	}
}

func TestRenderNetworkDataReference(t *testing.T) {
	in := renderFixture()
	spec := templateSpec(t, mustRender(t, in))
	if _, found, _ := unstructured.NestedMap(list(t, spec, "volumes")[3].(map[string]any), "cloudInitNoCloud", "networkDataSecretRef"); found {
		t.Fatal("no network data, no reference")
	}
	in.NetworkData = "version: 2\n"
	spec = templateSpec(t, mustRender(t, in))
	if name, _, _ := unstructured.NestedString(list(t, spec, "volumes")[3].(map[string]any), "cloudInitNoCloud", "networkDataSecretRef", "name"); name != "web-1-cloudinit" {
		t.Fatalf("name %q", name)
	}
}

func TestRenderRunStrategy(t *testing.T) {
	in := renderFixture()
	for running, want := range map[bool]string{true: "Always", false: "Halted"} {
		in.VirtualMachine.Spec.Running = running
		out := mustRender(t, in)
		if got, _, _ := unstructured.NestedString(out.VirtualMachine.Object, "spec", "runStrategy"); got != want {
			t.Errorf("running=%v gave %q", running, got)
		}
		if _, found, _ := unstructured.NestedFieldNoCopy(out.VirtualMachine.Object, "spec", "running"); found {
			t.Error("the deprecated running field must not be set")
		}
		if _, found, _ := unstructured.NestedFieldNoCopy(out.VirtualMachine.Object, "spec", "updateVolumesStrategy"); found {
			t.Error("updateVolumesStrategy must not be set")
		}
	}
}

func TestRenderInstanceTypeAndPreference(t *testing.T) {
	in := renderFixture()
	out := mustRender(t, in)
	instance, _, _ := unstructured.NestedMap(out.VirtualMachine.Object, "spec", "instancetype")
	preference, _, _ := unstructured.NestedMap(out.VirtualMachine.Object, "spec", "preference")
	if !reflect.DeepEqual(instance, map[string]any{"kind": "VirtualMachineClusterInstancetype", "name": "u1.medium"}) || !reflect.DeepEqual(preference, map[string]any{"kind": "VirtualMachineClusterPreference", "name": "ubuntu"}) {
		t.Fatalf("%+v %+v", instance, preference)
	}
	in.VirtualMachine.Spec.Preference = ""
	in.ImageOS = &computev1.ImageOS{Preference: "windows.2k22"}
	if name, _, _ := unstructured.NestedString(mustRender(t, in).VirtualMachine.Object, "spec", "preference", "name"); name != "windows.2k22" {
		t.Fatalf("preference %q", name)
	}
	in.ImageOS = nil
	if _, found, _ := unstructured.NestedMap(mustRender(t, in).VirtualMachine.Object, "spec", "preference"); found {
		t.Fatal("no preference expected")
	}
}

func TestEffectivePreference(t *testing.T) {
	vm := computev1.VirtualMachine{Spec: computev1.VirtualMachineSpec{Preference: "own"}}
	if got := EffectivePreference(vm, &computev1.ImageOS{Preference: "image"}); got != "own" {
		t.Error(got)
	}
	vm.Spec.Preference = ""
	if got := EffectivePreference(vm, &computev1.ImageOS{Preference: "image"}); got != "image" {
		t.Error(got)
	}
	if got := EffectivePreference(vm, nil); got != "" {
		t.Error(got)
	}
}

func TestRenderEviction(t *testing.T) {
	in := renderFixture()
	for spec, want := range map[string]string{"LiveMigrate": "LiveMigrate", "": "LiveMigrateIfPossible", "None": "None"} {
		in.VirtualMachine.Spec.EvictionStrategy = spec
		if got, _, _ := unstructured.NestedString(templateSpec(t, mustRender(t, in)), "evictionStrategy"); got != want {
			t.Errorf("%q gave %q", spec, got)
		}
	}
}

func TestRenderFirmwareAndCPU(t *testing.T) {
	spec := templateSpec(t, mustRender(t, renderFixture()))
	secure, _, _ := unstructured.NestedBool(spec, "domain", "firmware", "bootloader", "efi", "secureBoot")
	smm, _, _ := unstructured.NestedBool(spec, "domain", "features", "smm", "enabled")
	tpm, _, _ := unstructured.NestedBool(spec, "domain", "devices", "tpm", "persistent")
	cpu, _, _ := unstructured.NestedMap(spec, "domain", "cpu")
	if !secure || !smm || !tpm || !reflect.DeepEqual(cpu, map[string]any{"dedicatedCpuPlacement": true, "model": "host-model"}) {
		t.Fatalf("domain %+v", spec["domain"])
	}
	in := renderFixture()
	in.VirtualMachine.Spec.Firmware = &computev1.VMFirmware{UEFI: true}
	spec = templateSpec(t, mustRender(t, in))
	secure, found, _ := unstructured.NestedBool(spec, "domain", "firmware", "bootloader", "efi", "secureBoot")
	if _, smmFound, _ := unstructured.NestedMap(spec, "domain", "features", "smm"); secure || !found || smmFound {
		t.Fatalf("domain %+v", spec["domain"])
	}
	in.VirtualMachine.Spec.Firmware, in.VirtualMachine.Spec.CPU = nil, nil
	spec = templateSpec(t, mustRender(t, in))
	for _, path := range [][]string{{"domain", "firmware"}, {"domain", "cpu"}, {"domain", "devices", "tpm"}} {
		if _, found, _ := unstructured.NestedFieldNoCopy(spec, path...); found {
			t.Errorf("%v must be absent", path)
		}
	}
}

func TestRenderFirmwareIdentity(t *testing.T) {
	in := renderFixture()
	in.VirtualMachine.Spec.Firmware = &computev1.VMFirmware{UUID: "6f1f3a52-2f0b-4c1e-9d55-0c6f1d7a9e10", Serial: "SN-0001"}
	firmware, _, _ := unstructured.NestedMap(templateSpec(t, mustRender(t, in)), "domain", "firmware")
	want := map[string]any{"uuid": "6f1f3a52-2f0b-4c1e-9d55-0c6f1d7a9e10", "serial": "SN-0001"}
	if !reflect.DeepEqual(firmware, want) {
		t.Fatalf("firmware %+v", firmware)
	}
	in.VirtualMachine.Spec.Firmware.UEFI = true
	firmware, _, _ = unstructured.NestedMap(templateSpec(t, mustRender(t, in)), "domain", "firmware")
	secure, found, _ := unstructured.NestedBool(firmware, "bootloader", "efi", "secureBoot")
	if firmware["uuid"] != want["uuid"] || firmware["serial"] != want["serial"] || secure || !found {
		t.Fatalf("firmware with uefi %+v", firmware)
	}
	in.VirtualMachine.Spec.Firmware = &computev1.VMFirmware{TPM: true}
	if _, found, _ := unstructured.NestedFieldNoCopy(templateSpec(t, mustRender(t, in)), "domain", "firmware"); found {
		t.Fatal("firmware must be absent without uuid, serial or uefi")
	}
}

func TestRenderDiskSerial(t *testing.T) {
	in := renderFixture()
	in.VirtualMachine.Spec.Disks = []computev1.VMDisk{{VolumeRef: "data1", Serial: "vol0123456789abcdef"}, {VolumeRef: "data2"}}
	in.Volumes = []ResolvedVolume{{Name: "data1"}, {Name: "data2"}}
	disks := list(t, templateSpec(t, mustRender(t, in)), "domain", "devices", "disks")
	first, second := disks[2].(map[string]any), disks[3].(map[string]any)
	if first["serial"] != "vol0123456789abcdef" || second["serial"] != DiskKey("data2") {
		t.Fatalf("serials %+v %+v", first, second)
	}
}

func TestRenderRootDiskSerial(t *testing.T) {
	in := renderFixture()
	in.VirtualMachine.Spec.RootDisk.Serial = "WIN-ROOT-0001"
	root := list(t, templateSpec(t, mustRender(t, in)), "domain", "devices", "disks")[0].(map[string]any)
	if root["serial"] != "WIN-ROOT-0001" {
		t.Fatalf("root disk %+v", root)
	}
}

func TestRenderHostDevices(t *testing.T) {
	spec := templateSpec(t, mustRender(t, renderFixture()))
	want := []any{map[string]any{"name": "hostdev-0", "deviceName": "nvidia.com/GA102"}}
	if got := list(t, spec, "domain", "devices", "hostDevices"); !reflect.DeepEqual(got, want) {
		t.Fatalf("%+v", got)
	}
}

func TestRenderLogsTheSerialConsole(t *testing.T) {
	spec := templateSpec(t, mustRender(t, renderFixture()))
	if logging, _, _ := unstructured.NestedBool(spec, "domain", "devices", "logSerialConsole"); !logging {
		t.Fatal("logSerialConsole must be true")
	}
}

func containsKey(value any, key string) bool {
	switch typed := value.(type) {
	case map[string]any:
		for name, inner := range typed {
			if name == key || containsKey(inner, key) {
				return true
			}
		}
	case []any:
		for _, inner := range typed {
			if containsKey(inner, key) {
				return true
			}
		}
	}
	return false
}

func TestRenderNeverSetsNodeName(t *testing.T) {
	if containsKey(mustRender(t, renderFixture()).VirtualMachine.Object, "nodeName") {
		t.Fatal("nodeName must never be set")
	}
}

func TestRenderScheduling(t *testing.T) {
	in := renderFixture()
	before := in.VirtualMachine.DeepCopy()
	spec := templateSpec(t, mustRender(t, in))
	selector, _, _ := unstructured.NestedStringMap(spec, "nodeSelector")
	terms := list(t, spec, "affinity", "podAntiAffinity", "requiredDuringSchedulingIgnoredDuringExecution")
	if !reflect.DeepEqual(selector, map[string]string{"disk": "ssd"}) || len(terms) != 1 {
		t.Fatalf("spec %+v", spec)
	}
	if !reflect.DeepEqual(&in.VirtualMachine, before) {
		t.Fatal("the input changed")
	}
}

func TestRenderLabelsAndOwner(t *testing.T) {
	in := renderFixture()
	out := mustRender(t, in)
	want := commonv1.TenantLabels("VirtualMachine", "web-1", "acme", "web")
	if !reflect.DeepEqual(out.VirtualMachine.GetLabels(), want) || !reflect.DeepEqual(out.RootClaim.GetLabels(), want) || !reflect.DeepEqual(out.CDROMClaims[0].GetLabels(), want) || !reflect.DeepEqual(out.Secret.Labels, want) {
		t.Fatal("labels differ")
	}
	templateLabels, _, _ := unstructured.NestedStringMap(out.VirtualMachine.Object, "spec", "template", "metadata", "labels")
	for key, value := range want {
		if templateLabels[key] != value {
			t.Errorf("template label %s", key)
		}
	}
	refs := out.VirtualMachine.GetOwnerReferences()
	if len(refs) != 1 || !reflect.DeepEqual(refs[0], OwnerRef(in.VirtualMachine)) {
		t.Fatalf("%+v", refs)
	}
}

func TestRenderGivesTheClusterOfAWorkerToItsPod(t *testing.T) {
	in := renderFixture()
	out := mustRender(t, in)
	templateLabels, _, _ := unstructured.NestedStringMap(out.VirtualMachine.Object, "spec", "template", "metadata", "labels")
	if _, found := templateLabels[computev1.LabelKubernetesCluster]; found {
		t.Fatalf("a VM of no cluster: %v", templateLabels)
	}
	in.VirtualMachine.Labels = map[string]string{computev1.LabelKubernetesCluster: "prod", "other": "x"}
	out = mustRender(t, in)
	templateLabels, _, _ = unstructured.NestedStringMap(out.VirtualMachine.Object, "spec", "template", "metadata", "labels")
	if templateLabels[computev1.LabelKubernetesCluster] != "prod" || templateLabels["other"] != "" {
		t.Fatalf("template labels %v", templateLabels)
	}
	if out.VirtualMachine.GetLabels()[computev1.LabelKubernetesCluster] != "" {
		t.Fatalf("the KubeVirt VM keeps its owner labels: %v", out.VirtualMachine.GetLabels())
	}
}

func TestRenderIsPure(t *testing.T) {
	first := mustRender(t, renderFixture())
	if !reflect.DeepEqual(first, mustRender(t, renderFixture())) {
		t.Fatal("equal input must give equal output")
	}
	if !reflect.DeepEqual(first.VirtualMachine, first.VirtualMachine.DeepCopy()) {
		t.Fatal("the object must hold JSON types only")
	}
}

func TestRenderRefusesNoNetworks(t *testing.T) {
	in := renderFixture()
	in.NICs = nil
	if _, err := Render(in); err == nil {
		t.Fatal("no networks must be refused")
	}
}

func TestRenderCloudInitSecretMatchesUserData(t *testing.T) {
	in := renderFixture()
	out := mustRender(t, in)
	want, err := UserData(in.UserData, in.SSHKeys)
	if err != nil || string(out.Secret.Data["userdata"]) != want || !strings.Contains(want, "ssh-ed25519 AAAAk1") {
		t.Fatalf("%q %v", out.Secret.Data["userdata"], err)
	}
}

func TestRenderAddsOnlyTheAddressAnnotationForAPinnedNIC(t *testing.T) {
	auto := mustRender(t, renderFixture())
	in := renderFixture()
	in.NICs[0].Address = "10.100.0.50"
	pinned := mustRender(t, in)
	key := "default.acme-web.fabric.cloudyfolks.io/ip_address"
	annotations, _, _ := unstructured.NestedStringMap(pinned.VirtualMachine.Object, "spec", "template", "metadata", "annotations")
	if annotations[key] != "10.100.0.50" {
		t.Fatalf("annotations %+v", annotations)
	}
	delete(annotations, key)
	unstructured.RemoveNestedField(pinned.VirtualMachine.Object, "spec", "template", "metadata", "annotations")
	must(t, unstructured.SetNestedStringMap(pinned.VirtualMachine.Object, annotations, "spec", "template", "metadata", "annotations"))
	if !reflect.DeepEqual(auto, pinned) {
		t.Fatalf("a pinned NIC changes more than the annotation:\nauto   %+v\npinned %+v", auto.VirtualMachine.Object, pinned.VirtualMachine.Object)
	}
}

func TestRenderCustomComputeReplacesTheInstanceType(t *testing.T) {
	in := renderFixture()
	in.VirtualMachine.Spec.InstanceType = ""
	in.VirtualMachine.Spec.Compute = &computev1.VMCompute{Cores: 6, MemoryMiB: 6144}
	out := mustRender(t, in)
	if _, found, _ := unstructured.NestedMap(out.VirtualMachine.Object, "spec", "instancetype"); found {
		t.Fatal("a custom size must render no instance type")
	}
	domain, _, _ := unstructured.NestedMap(templateSpec(t, out), "domain")
	cpu, _ := domain["cpu"].(map[string]any)
	wantCPU := map[string]any{"sockets": int64(6), "cores": int64(1), "threads": int64(1), "dedicatedCpuPlacement": true, "model": "host-model"}
	if !reflect.DeepEqual(cpu, wantCPU) {
		t.Fatalf("cpu %+v", cpu)
	}
	if want := map[string]any{"guest": "6144Mi"}; !reflect.DeepEqual(domain["memory"], want) {
		t.Fatalf("memory %+v", domain["memory"])
	}
}

func TestRenderCustomComputeAloneSetsOnlyTheTopology(t *testing.T) {
	in := renderFixture()
	in.VirtualMachine.Spec.InstanceType = ""
	in.VirtualMachine.Spec.CPU = nil
	in.VirtualMachine.Spec.Compute = &computev1.VMCompute{Cores: 2, MemoryMiB: 512}
	domain, _, _ := unstructured.NestedMap(templateSpec(t, mustRender(t, in)), "domain")
	if want := map[string]any{"sockets": int64(2), "cores": int64(1), "threads": int64(1)}; !reflect.DeepEqual(domain["cpu"], want) {
		t.Fatalf("cpu %+v", domain["cpu"])
	}
}

func TestRenderCustomComputeCountsInTheFieldOfThePreferenceTopology(t *testing.T) {
	cases := map[string]map[string]any{
		"":              {"sockets": int64(3), "cores": int64(1), "threads": int64(1)},
		"preferSockets": {"sockets": int64(3), "cores": int64(1), "threads": int64(1)},
		"sockets":       {"sockets": int64(3), "cores": int64(1), "threads": int64(1)},
		"preferCores":   {"sockets": int64(1), "cores": int64(3), "threads": int64(1)},
		"cores":         {"sockets": int64(1), "cores": int64(3), "threads": int64(1)},
		"preferThreads": {"sockets": int64(1), "cores": int64(1), "threads": int64(3)},
		"threads":       {"sockets": int64(1), "cores": int64(1), "threads": int64(3)},
		"preferSpread":  {"sockets": int64(3), "cores": int64(1), "threads": int64(1)},
		"spread":        {"sockets": int64(3), "cores": int64(1), "threads": int64(1)},
		"preferAny":     {"sockets": int64(3), "cores": int64(1), "threads": int64(1)},
	}
	for topology, want := range cases {
		t.Run(topology, func(t *testing.T) {
			in := renderFixture()
			in.VirtualMachine.Spec.InstanceType = ""
			in.VirtualMachine.Spec.CPU = nil
			in.VirtualMachine.Spec.Compute = &computev1.VMCompute{Cores: 3, MemoryMiB: 512}
			in.PreferenceTopology = topology
			domain, _, _ := unstructured.NestedMap(templateSpec(t, mustRender(t, in)), "domain")
			if !reflect.DeepEqual(domain["cpu"], want) {
				t.Fatalf("cpu %+v", domain["cpu"])
			}
		})
	}
}

func TestRenderCustomComputeSatisfiesThePreferenceRequirements(t *testing.T) {
	in := renderFixture()
	in.VirtualMachine.Spec.InstanceType = ""
	in.VirtualMachine.Spec.CPU = nil
	in.VirtualMachine.Spec.Preference = "cirros"
	in.VirtualMachine.Spec.Compute = &computev1.VMCompute{Cores: 2, MemoryMiB: 512}
	domain, _, _ := unstructured.NestedMap(templateSpec(t, mustRender(t, in)), "domain")
	cpu, _ := domain["cpu"].(map[string]any)
	if cpu["sockets"] != int64(2) {
		t.Fatalf("the cirros preference counts sockets: %+v", cpu)
	}
	if want := map[string]any{"guest": "512Mi"}; !reflect.DeepEqual(domain["memory"], want) {
		t.Fatalf("memory %+v", domain["memory"])
	}
}

func TestRenderInstanceTypeSetsNoSize(t *testing.T) {
	domain, _, _ := unstructured.NestedMap(templateSpec(t, mustRender(t, renderFixture())), "domain")
	if _, found := domain["memory"]; found {
		t.Fatalf("memory %+v", domain["memory"])
	}
	cpu, _ := domain["cpu"].(map[string]any)
	for _, field := range []string{"sockets", "cores", "threads"} {
		if _, found := cpu[field]; found {
			t.Fatalf("cpu %+v", cpu)
		}
	}
}

func TestRenderRootDiskFromAVolume(t *testing.T) {
	in := renderFixture()
	in.VirtualMachine.Spec.Image = nil
	in.VirtualMachine.Spec.RootDisk = computev1.VMRootDisk{VolumeRef: "boot1"}
	in.RootImage, in.ImageOS = nil, nil
	in.RootVolume = &ResolvedVolume{Name: "boot1"}
	out := mustRender(t, in)
	if out.RootClaim != nil {
		t.Fatalf("a root Volume needs no root claim: %+v", out.RootClaim.Object)
	}
	spec := templateSpec(t, out)
	root := list(t, spec, "volumes")[0]
	if want := map[string]any{"name": "rootdisk", "persistentVolumeClaim": map[string]any{"claimName": "boot1"}}; !reflect.DeepEqual(root, want) {
		t.Fatalf("root volume %+v", root)
	}
	disk := list(t, spec, "domain", "devices", "disks")[0]
	if want := map[string]any{"name": "rootdisk", "disk": map[string]any{"bus": "virtio"}, "bootOrder": int64(1)}; !reflect.DeepEqual(disk, want) {
		t.Fatalf("root disk %+v", disk)
	}
}

func TestRenderRootVolumeKeepsItsBus(t *testing.T) {
	in := renderFixture()
	in.VirtualMachine.Spec.RootDisk = computev1.VMRootDisk{VolumeRef: "boot1"}
	in.RootVolume = &ResolvedVolume{Name: "boot1", Bus: "sata"}
	disk := list(t, templateSpec(t, mustRender(t, in)), "domain", "devices", "disks")[0]
	if want := map[string]any{"name": "rootdisk", "disk": map[string]any{"bus": "sata"}, "bootOrder": int64(1)}; !reflect.DeepEqual(disk, want) {
		t.Fatalf("root disk %+v", disk)
	}
}

func diskBuses(t *testing.T, out Rendered) (root, cloudInit any) {
	t.Helper()
	disks := list(t, templateSpec(t, out), "domain", "devices", "disks")
	first, last := disks[0].(map[string]any), disks[len(disks)-1].(map[string]any)
	if first["name"] != "rootdisk" || last["name"] != "cloudinit" {
		t.Fatalf("disks %+v", disks)
	}
	return first["disk"].(map[string]any)["bus"], last["disk"].(map[string]any)["bus"]
}

// A SATA root on Ceph froze the whole guest during a Ceph stall (S1-16).
func TestRenderRootAndCloudInitDisksDefaultToVirtio(t *testing.T) {
	out := mustRender(t, renderFixture())
	if root, cloudInit := diskBuses(t, out); root != "virtio" || cloudInit != "virtio" {
		t.Fatalf("root bus %v, cloud-init bus %v", root, cloudInit)
	}
	if got := out.VirtualMachine.GetAnnotations()[AnnotationDefaultDiskBus]; got != "virtio" {
		t.Fatalf("annotations %v", out.VirtualMachine.GetAnnotations())
	}
}

func TestRenderRootDiskBusFromTheSpecWins(t *testing.T) {
	for name, mutate := range map[string]func(*RenderInput){
		"image root":      func(*RenderInput) {},
		"over the volume": func(in *RenderInput) { in.RootVolume = &ResolvedVolume{Name: "boot1", Bus: "virtio"} },
		"over the preference": func(in *RenderInput) {
			in.PreferredDiskBus = "virtio"
		},
		"over a legacy VM": func(in *RenderInput) { in.LegacyDiskBus = true },
	} {
		t.Run(name, func(t *testing.T) {
			in := renderFixture()
			in.VirtualMachine.Spec.RootDisk.Bus = computev1.DiskBusSATA
			mutate(&in)
			if root, cloudInit := diskBuses(t, mustRender(t, in)); root != "sata" || cloudInit != "sata" {
				t.Fatalf("root bus %v, cloud-init bus %v", root, cloudInit)
			}
		})
	}
}

func TestRenderCloudInitFollowsTheRootVolumeBus(t *testing.T) {
	in := renderFixture()
	in.VirtualMachine.Spec.RootDisk = computev1.VMRootDisk{VolumeRef: "boot1"}
	in.RootVolume = &ResolvedVolume{Name: "boot1", Bus: "scsi"}
	if root, cloudInit := diskBuses(t, mustRender(t, in)); root != "scsi" || cloudInit != "scsi" {
		t.Fatalf("root bus %v, cloud-init bus %v", root, cloudInit)
	}
}

func TestRenderKeepsTheDiskBusOfALegacyVM(t *testing.T) {
	in := renderFixture()
	in.LegacyDiskBus = true
	out := mustRender(t, in)
	if root, cloudInit := diskBuses(t, out); root != nil || cloudInit != nil {
		t.Fatalf("root bus %v, cloud-init bus %v", root, cloudInit)
	}
	if _, found := out.VirtualMachine.GetAnnotations()[AnnotationDefaultDiskBus]; found {
		t.Fatalf("annotations %v", out.VirtualMachine.GetAnnotations())
	}
	in.VirtualMachine.Spec.RootDisk = computev1.VMRootDisk{VolumeRef: "boot1"}
	in.RootVolume = &ResolvedVolume{Name: "boot1", Bus: "scsi"}
	if root, cloudInit := diskBuses(t, mustRender(t, in)); root != "scsi" || cloudInit != nil {
		t.Fatalf("root bus %v, cloud-init bus %v", root, cloudInit)
	}
}

// S1-A F-tol: with the API server default of 30 s, a host cut off for 58 s
// or 2 min restarted its healthy VMs when it came back.
func TestRenderGivesTheLauncherALongNodeFailureToleration(t *testing.T) {
	got := list(t, templateSpec(t, mustRender(t, renderFixture())), "tolerations")
	want := []any{
		map[string]any{"key": "node.kubernetes.io/not-ready", "operator": "Exists", "effect": "NoExecute", "tolerationSeconds": int64(300)},
		map[string]any{"key": "node.kubernetes.io/unreachable", "operator": "Exists", "effect": "NoExecute", "tolerationSeconds": int64(300)},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("tolerations %+v", got)
	}
}

// An eviction cannot move a VM before fencing does, so a shorter toleration
// only restarts the VMs of a host that comes back.
func TestLauncherTolerationMatchesTheDefaultFencingGrace(t *testing.T) {
	grace, err := time.ParseDuration(settings.OrDefault("", settings.FencingGracePeriod))
	if err != nil {
		t.Fatal(err)
	}
	if time.Duration(LauncherTolerationSeconds)*time.Second != grace {
		t.Fatalf("toleration %d s, fencing grace %s: keep them equal, see docs/compute.md", LauncherTolerationSeconds, grace)
	}
}

func TestRenderWithDNSServersSetsDNSPolicyNone(t *testing.T) {
	in := renderFixture()
	in.DNSServers = []string{"198.51.100.53", "198.51.100.54"}
	spec := templateSpec(t, mustRender(t, in))
	if spec["dnsPolicy"] != "None" {
		t.Fatalf("dnsPolicy %v", spec["dnsPolicy"])
	}
	nameservers, _, _ := unstructured.NestedStringSlice(spec, "dnsConfig", "nameservers")
	if !reflect.DeepEqual(nameservers, in.DNSServers) {
		t.Fatalf("nameservers %v", nameservers)
	}
}

func TestRenderWithoutDNSServersKeepsTheClusterDNS(t *testing.T) {
	spec := templateSpec(t, mustRender(t, renderFixture()))
	if _, found := spec["dnsPolicy"]; found {
		t.Fatal("dnsPolicy must be absent")
	}
	if _, found := spec["dnsConfig"]; found {
		t.Fatal("dnsConfig must be absent")
	}
}
