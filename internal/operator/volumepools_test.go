package operator

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	bedrockstoragev1 "github.com/cloudyfolks-io/bedrock/api/storage/v1alpha1"
)

func poolEnv(t *testing.T) client.Client {
	t.Helper()
	var paths []string
	for _, kind := range []string{"cephblockpools", "cephfilesystems", "cephobjectstores"} {
		paths = append(paths, filepath.Join("..", "..", "test", "crds", "rook", "1.21", kind+".ceph.rook.io.yaml"))
	}
	c, _ := startTestEnvWithCRDs(t, paths...)
	ctx := context.Background()
	if err := c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: storageNamespace}}); client.IgnoreAlreadyExists(err) != nil {
		t.Fatal(err)
	}
	createRookOperatorPod(t, ctx, c, "rook-ceph-operator-pools", corev1.PodRunning)
	return c
}

func cephExec(f *layoutCeph) execFunc {
	return func(ctx context.Context, _, _, _ string, command []string) ([]byte, error) {
		return f.run(ctx, command)
	}
}

func reconcileType(t *testing.T, c client.Client, f *layoutCeph, name string) bedrockstoragev1.VolumeType {
	t.Helper()
	r := &VolumeTypeReconciler{Client: c, Exec: cephExec(f)}
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKey{Name: name}}); err != nil {
		t.Fatal(err)
	}
	var volumeType bedrockstoragev1.VolumeType
	if err := c.Get(context.Background(), client.ObjectKey{Name: name}, &volumeType); client.IgnoreNotFound(err) != nil {
		t.Fatal(err)
	}
	return volumeType
}

func pool(t *testing.T, c client.Client, name string) *unstructured.Unstructured {
	t.Helper()
	live, err := (&VolumeTypeReconciler{Client: c}).livePoolObject(context.Background(), name)
	if err != nil {
		t.Fatal(err)
	}
	return live
}

func poolReady(t *testing.T, c client.Client, f *layoutCeph, name, class string) {
	t.Helper()
	live := pool(t, c, name)
	if live == nil {
		t.Fatalf("no pool %s", name)
	}
	if err := unstructured.SetNestedField(live.Object, "Ready", "status", "phase"); err != nil {
		t.Fatal(err)
	}
	if err := c.Status().Update(context.Background(), live); err != nil {
		t.Fatal(err)
	}
	f.pools[name] = class
}

func requireNoObject(t *testing.T, c client.Client, key string, obj client.Object) {
	t.Helper()
	if err := c.Get(context.Background(), client.ObjectKey{Name: key}, obj); !apierrors.IsNotFound(err) {
		t.Fatalf("%s: %v, want not found", key, err)
	}
}

func hostsOf(classes ...string) map[string]string {
	hosts := map[string]string{}
	for i, class := range classes {
		hosts[fmt.Sprintf("host%d", i)] = class
	}
	return hosts
}

func replicasSetting(value string) *platformv1.Setting {
	return &platformv1.Setting{ObjectMeta: metav1.ObjectMeta{Name: "storage.replicas"}, Spec: platformv1.SettingSpec{Value: value}}
}

func erasureType(name, class string) *bedrockstoragev1.VolumeType {
	return &bedrockstoragev1.VolumeType{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: bedrockstoragev1.VolumeTypeSpec{DeviceClass: class, ErasureCoded: &bedrockstoragev1.ErasureCoding{DataChunks: 2, CodingChunks: 2}}}
}

func TestVolumePoolNamesDoNotCollide(t *testing.T) {
	ec := func(k, m int32) *bedrockstoragev1.ErasureCoding {
		return &bedrockstoragev1.ErasureCoding{DataChunks: k, CodingChunks: m}
	}
	cases := []struct {
		spec bedrockstoragev1.VolumeTypeSpec
		want []string
	}{
		{bedrockstoragev1.VolumeTypeSpec{}, nil},
		{bedrockstoragev1.VolumeTypeSpec{DeviceClass: "ssd"}, []string{"bedrock-class-ssd"}},
		{bedrockstoragev1.VolumeTypeSpec{ErasureCoded: ec(2, 2)}, []string{"bedrock-ec-2-2"}},
		{bedrockstoragev1.VolumeTypeSpec{DeviceClass: "ssd", ErasureCoded: ec(4, 2)}, []string{"bedrock-class-ssd", "bedrock-ec-4-2-ssd"}},
	}
	for _, tc := range cases {
		var got []string
		for _, pool := range typePools(tc.spec) {
			got = append(got, pool.Name)
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("%+v: %v, want %v", tc.spec, got, tc.want)
		}
	}
}

func TestRenderVolumeTypePools(t *testing.T) {
	spec := bedrockstoragev1.VolumeTypeSpec{DeviceClass: "ssd", ErasureCoded: &bedrockstoragev1.ErasureCoding{DataChunks: 2, CodingChunks: 2}}
	var objects []*unstructured.Unstructured
	for _, pool := range typePools(spec) {
		objects = append(objects, volumePoolObject(pool, "ssd", 3))
	}
	golden(t, "pools-ec.yaml", objects)
}

func TestVolumeTypeMakesNoPoolUntilTheClusterCanHoldIt(t *testing.T) {
	c := poolEnv(t)
	createObjects(t, c, addOnBlockClass(), replicasSetting("3"), erasureType("cold", "ssd"))
	ssd := map[string]string{"bedrock-block": "ssd"}
	cases := []struct {
		name   string
		ceph   func(*layoutCeph)
		reason string
	}{
		{"unreadable", func(f *layoutCeph) { f.broken = true }, "PoolNotReady"},
		{"unhealthy", func(f *layoutCeph) { f.health = "HEALTH_WARN" }, "PoolNotReady"},
		{"no class", func(f *layoutCeph) { f.classes = hostsOf("hdd", "hdd", "hdd") }, "DeviceClassNotFound"},
		{"pools on all devices", func(f *layoutCeph) { f.pools = map[string]string{"bedrock-block": "", ".mgr": "ssd"} }, "DefaultDeviceClassRequired"},
		{"two hosts for three replicas", func(f *layoutCeph) { f.classes = hostsOf("ssd", "ssd", "hdd", "hdd") }, "NotEnoughHosts"},
		{"a pool of that name", func(f *layoutCeph) { f.pools["bedrock-class-ssd"] = "ssd" }, "PoolNameTaken"},
	}
	for _, tc := range cases {
		f := healthyLayout(hostsOf("ssd", "ssd", "ssd", "ssd"), map[string]string{"bedrock-block": ssd["bedrock-block"]})
		tc.ceph(f)
		requireTypeReason(t, reconcileType(t, c, f, "cold"), tc.reason)
		if pool(t, c, "bedrock-class-ssd") != nil || pool(t, c, "bedrock-ec-2-2-ssd") != nil {
			t.Fatalf("%s: a pool was made", tc.name)
		}
		requireNoObject(t, c, "vt-cold", &storagev1.StorageClass{})
	}
}

func TestVolumeTypeClassFollowsItsReadyPools(t *testing.T) {
	c := poolEnv(t)
	ctx := context.Background()
	createObjects(t, c, addOnBlockClass(), replicasSetting("3"), erasureType("cold", "ssd"))
	f := healthyLayout(hostsOf("ssd", "ssd", "ssd"), map[string]string{"bedrock-block": "ssd"})

	requireTypeReason(t, reconcileType(t, c, f, "cold"), "PoolNotReady")
	if pool(t, c, "bedrock-ec-2-2-ssd") != nil {
		t.Fatal("the data pool came before its metadata pool was ready")
	}
	poolReady(t, c, f, "bedrock-class-ssd", "ssd")
	f.sizes = map[string]int{"bedrock-class-ssd": 3}
	requireTypeReason(t, reconcileType(t, c, f, "cold"), "NotEnoughHosts")
	f.classes = hostsOf("ssd", "ssd", "ssd", "ssd")
	requireTypeReason(t, reconcileType(t, c, f, "cold"), "PoolNotReady")
	requireNoObject(t, c, "vt-cold", &storagev1.StorageClass{})
	poolReady(t, c, f, "bedrock-ec-2-2-ssd", "ssd")
	requireTypeReason(t, reconcileType(t, c, f, "cold"), "Ready")
	var class storagev1.StorageClass
	if err := c.Get(ctx, client.ObjectKey{Name: "vt-cold"}, &class); err != nil {
		t.Fatal(err)
	}
	if class.Parameters["pool"] != "bedrock-class-ssd" || class.Parameters["dataPool"] != "bedrock-ec-2-2-ssd" {
		t.Fatalf("parameters %v", class.Parameters)
	}
}

func TestErasureCodedTypeWithoutClassKeepsItsHeadersInTheBlockPool(t *testing.T) {
	c := poolEnv(t)
	createObjects(t, c, addOnBlockClass(), replicasSetting("3"), erasureType("cheap", ""))
	f := healthyLayout(hostsOf("hdd", "hdd", "hdd", "hdd"), map[string]string{"bedrock-block": ""})
	f.sizes = map[string]int{"bedrock-block": 3}
	reconcileType(t, c, f, "cheap")
	poolReady(t, c, f, "bedrock-ec-2-2", "")
	requireTypeReason(t, reconcileType(t, c, f, "cheap"), "Ready")
	var class storagev1.StorageClass
	if err := c.Get(context.Background(), client.ObjectKey{Name: "vt-cheap"}, &class); err != nil {
		t.Fatal(err)
	}
	if class.Parameters["pool"] != "bedrock-block" || class.Parameters["dataPool"] != "bedrock-ec-2-2" {
		t.Fatalf("parameters %v", class.Parameters)
	}
}

func TestVolumeTypePoolKeepsItsReplicasUntilTheClassHasHosts(t *testing.T) {
	c := poolEnv(t)
	ctx := context.Background()
	replicas := replicasSetting("1")
	createObjects(t, c, addOnBlockClass(), replicas, &bedrockstoragev1.VolumeType{ObjectMeta: metav1.ObjectMeta{Name: "quick"}, Spec: bedrockstoragev1.VolumeTypeSpec{DeviceClass: "ssd"}})
	f := healthyLayout(hostsOf("ssd", "hdd", "hdd"), map[string]string{"bedrock-block": "ssd"})
	size := func() int64 {
		n, _, _ := unstructured.NestedInt64(pool(t, c, "bedrock-class-ssd").Object, "spec", "replicated", "size")
		return n
	}
	setReplicas := func(value string) {
		replicas.Spec.Value = value
		if err := c.Update(ctx, replicas); err != nil {
			t.Fatal(err)
		}
	}
	reconcileType(t, c, f, "quick")
	poolReady(t, c, f, "bedrock-class-ssd", "ssd")
	requireTypeReason(t, reconcileType(t, c, f, "quick"), "Ready")

	setReplicas("3")
	requireTypeReason(t, reconcileType(t, c, f, "quick"), "NotEnoughHosts")
	if size() != 1 {
		t.Fatalf("size %d", size())
	}
	f.classes = hostsOf("ssd", "ssd", "ssd")
	requireTypeReason(t, reconcileType(t, c, f, "quick"), "Ready")
	if size() != 3 {
		t.Fatalf("size %d", size())
	}
	setReplicas("1")
	reconcileType(t, c, f, "quick")
	if size() != 3 {
		t.Fatalf("the replicas went down to %d", size())
	}
}

func TestVolumeTypeDeletesOnlyEmptyPoolsThatNobodyUses(t *testing.T) {
	c := poolEnv(t)
	ctx := context.Background()
	createObjects(t, c, addOnBlockClass(), replicasSetting("3"), erasureType("cold", "ssd"),
		&bedrockstoragev1.VolumeType{ObjectMeta: metav1.ObjectMeta{Name: "quick"}, Spec: bedrockstoragev1.VolumeTypeSpec{DeviceClass: "ssd"}})
	f := healthyLayout(hostsOf("ssd", "ssd", "ssd", "ssd"), map[string]string{"bedrock-block": "ssd"})
	f.sizes = map[string]int{"bedrock-class-ssd": 3}
	reconcileType(t, c, f, "cold")
	poolReady(t, c, f, "bedrock-class-ssd", "ssd")
	reconcileType(t, c, f, "cold")
	poolReady(t, c, f, "bedrock-ec-2-2-ssd", "ssd")
	f.erasure = map[string]bool{"bedrock-ec-2-2-ssd": true}
	requireTypeReason(t, reconcileType(t, c, f, "cold"), "Ready")
	requireTypeReason(t, reconcileType(t, c, f, "quick"), "Ready")

	remove := func(name string) {
		if err := c.Delete(ctx, &bedrockstoragev1.VolumeType{ObjectMeta: metav1.ObjectMeta{Name: name}}); err != nil {
			t.Fatal(err)
		}
	}
	remove("cold")
	f.objects = map[string][]string{"bedrock-ec-2-2-ssd": {"rbd_info", "rbd_data.1.abc.0000000000000000"}}
	requireTypeReason(t, reconcileType(t, c, f, "cold"), "PoolNotEmpty")
	f.health = "HEALTH_WARN"
	f.objects = map[string][]string{"bedrock-ec-2-2-ssd": {"rbd_info"}}
	requireTypeReason(t, reconcileType(t, c, f, "cold"), "PoolNotReady")
	if pool(t, c, "bedrock-ec-2-2-ssd") == nil {
		t.Fatal("a pool with data, or of an unhealthy cluster, was deleted")
	}
	f.health = "HEALTH_OK"
	reconcileType(t, c, f, "cold")
	if pool(t, c, "bedrock-ec-2-2-ssd") != nil {
		t.Fatal("the empty data pool stays")
	}
	delete(f.pools, "bedrock-ec-2-2-ssd")
	reconcileType(t, c, f, "cold")
	requireNoObject(t, c, "cold", &bedrockstoragev1.VolumeType{})
	if pool(t, c, "bedrock-class-ssd") == nil {
		t.Fatal("the pool of another type was deleted")
	}

	remove("quick")
	for _, held := range []func(){
		func() { f.images = map[string]int{"bedrock-class-ssd": 1} },
		func() { f.images, f.trash = nil, map[string]int{"bedrock-class-ssd": 1} },
	} {
		held()
		requireTypeReason(t, reconcileType(t, c, f, "quick"), "PoolNotEmpty")
		if pool(t, c, "bedrock-class-ssd") == nil {
			t.Fatal("a pool with images was deleted")
		}
	}
	f.trash = nil
	reconcileType(t, c, f, "quick")
	delete(f.pools, "bedrock-class-ssd")
	reconcileType(t, c, f, "quick")
	requireNoObject(t, c, "quick", &bedrockstoragev1.VolumeType{})
}

func TestDeletedTypeInUseKeepsTheSharedPools(t *testing.T) {
	c := poolEnv(t)
	ctx := context.Background()
	createObjects(t, c, addOnBlockClass(), replicasSetting("3"), erasureType("rev-a", ""), erasureType("rev-b", ""))
	f := healthyLayout(hostsOf("hdd", "hdd", "hdd", "hdd"), map[string]string{"bedrock-block": ""})
	f.sizes = map[string]int{"bedrock-block": 3}
	reconcileType(t, c, f, "rev-a")
	poolReady(t, c, f, "bedrock-ec-2-2", "")
	f.erasure = map[string]bool{"bedrock-ec-2-2": true}
	requireTypeReason(t, reconcileType(t, c, f, "rev-a"), "Ready")
	requireTypeReason(t, reconcileType(t, c, f, "rev-b"), "Ready")

	// A blank disk: it has no object in the data pool.
	class := "vt-rev-b"
	claim := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "blank", Namespace: "default"},
		Spec: corev1.PersistentVolumeClaimSpec{
			StorageClassName: &class,
			AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources:        corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")}},
		},
	}
	createObjects(t, c, claim)
	for _, name := range []string{"rev-a", "rev-b"} {
		if err := c.Delete(ctx, &bedrockstoragev1.VolumeType{ObjectMeta: metav1.ObjectMeta{Name: name}}); err != nil {
			t.Fatal(err)
		}
	}
	requireTypeReason(t, reconcileType(t, c, f, "rev-b"), "InUse")
	reconcileType(t, c, f, "rev-a")
	if pool(t, c, "bedrock-ec-2-2") == nil {
		t.Fatal("the pool of a type that a claim uses was deleted")
	}
	requireNoObject(t, c, "rev-a", &bedrockstoragev1.VolumeType{})
}

func TestErasureCodedTypeNeedsReplicatedHeaders(t *testing.T) {
	c := poolEnv(t)
	ctx := context.Background()
	replicas := replicasSetting("1")
	createObjects(t, c, addOnBlockClass(), replicas, erasureType("thin", ""), erasureType("quick", "nvme"))
	f := healthyLayout(hostsOf("nvme", "nvme", "nvme", "nvme"), map[string]string{"bedrock-block": ""})
	for _, name := range []string{"thin", "quick"} {
		requireTypeReason(t, reconcileType(t, c, f, name), "NotEnoughReplicas")
	}
	if pool(t, c, "bedrock-class-nvme") != nil {
		t.Fatal("a pool was made for a type that is refused")
	}

	replicas.Spec.Value = "3"
	if err := c.Update(ctx, replicas); err != nil {
		t.Fatal(err)
	}
	// Ceph has not raised the block pool yet.
	requireTypeReason(t, reconcileType(t, c, f, "thin"), "NotEnoughReplicas")
	if pool(t, c, "bedrock-ec-2-2") != nil {
		t.Fatal("the data pool came before its headers had their replicas")
	}
	f.sizes = map[string]int{"bedrock-block": 3}
	requireTypeReason(t, reconcileType(t, c, f, "thin"), "PoolNotReady")
}

func TestVolumeTypeLeavesAPoolOfSomebodyElseAlone(t *testing.T) {
	c := poolEnv(t)
	foreign := object("ceph.rook.io/v1", "CephBlockPool", storageNamespace, "bedrock-class-ssd", map[string]any{"replicated": replicated(3)})
	createObjects(t, c, addOnBlockClass(), replicasSetting("3"), foreign,
		&bedrockstoragev1.VolumeType{ObjectMeta: metav1.ObjectMeta{Name: "quick"}, Spec: bedrockstoragev1.VolumeTypeSpec{DeviceClass: "ssd"}})
	f := healthyLayout(hostsOf("ssd", "ssd", "ssd"), map[string]string{"bedrock-block": "ssd", "bedrock-class-ssd": "ssd"})
	requireTypeReason(t, reconcileType(t, c, f, "quick"), "PoolNameTaken")
	if err := c.Delete(context.Background(), &bedrockstoragev1.VolumeType{ObjectMeta: metav1.ObjectMeta{Name: "quick"}}); err != nil {
		t.Fatal(err)
	}
	reconcileType(t, c, f, "quick")
	requireNoObject(t, c, "quick", &bedrockstoragev1.VolumeType{})
	if pool(t, c, "bedrock-class-ssd") == nil {
		t.Fatal("the pool of somebody else was deleted")
	}
}

func TestVolumeTypeLayoutCannotChange(t *testing.T) {
	c, _ := StartTestEnv(t)
	ctx := context.Background()
	plain := &bedrockstoragev1.VolumeType{ObjectMeta: metav1.ObjectMeta{Name: "plain"}}
	coded := erasureType("coded", "ssd")
	createObjects(t, c, plain, coded)
	changes := map[string]func(){
		"adding a class":   func() { plain.Spec.DeviceClass = "ssd" },
		"adding chunks":    func() { plain.Spec.ErasureCoded = coded.Spec.ErasureCoded },
		"another class":    func() { coded.Spec.DeviceClass = "hdd" },
		"removing a class": func() { coded.Spec.DeviceClass = "" },
		"other chunks":     func() { coded.Spec.ErasureCoded = &bedrockstoragev1.ErasureCoding{DataChunks: 4, CodingChunks: 2} },
		"no chunks":        func() { coded.Spec.ErasureCoded = nil },
	}
	for name, change := range changes {
		for _, volumeType := range []*bedrockstoragev1.VolumeType{plain, coded} {
			if err := c.Get(ctx, client.ObjectKeyFromObject(volumeType), volumeType); err != nil {
				t.Fatal(err)
			}
		}
		change()
		target := plain
		if !strings.HasPrefix(name, "adding") {
			target = coded
		}
		if err := c.Update(ctx, target); !apierrors.IsInvalid(err) {
			t.Errorf("%s: %v", name, err)
		}
	}
	createInvalid(t, c, &bedrockstoragev1.VolumeType{ObjectMeta: metav1.ObjectMeta{Name: "block"}, Spec: bedrockstoragev1.VolumeTypeSpec{DeviceClass: "ssd"}}, "takes no device class")
	createInvalid(t, c, erasureType("thin", "-"), "deviceClass")
	createInvalid(t, c, &bedrockstoragev1.VolumeType{ObjectMeta: metav1.ObjectMeta{Name: "weak"}, Spec: bedrockstoragev1.VolumeTypeSpec{ErasureCoded: &bedrockstoragev1.ErasureCoding{DataChunks: 2, CodingChunks: 1}}}, "codingChunks")
}

func TestPoolStateOfTheClusterSetsTheDeviceClassOnce(t *testing.T) {
	c := poolEnv(t)
	ctx := context.Background()
	hosts := []platformv1.Host{osdHost("a", "/dev/sdb"), osdHost("b", "/dev/sdb"), osdHost("c", "/dev/sdb")}
	in := storageInput(hosts, "3")
	in.Settings["storage.device-class"] = "ssd"
	f := healthyLayout(hostsOf("ssd", "ssd"), map[string]string{"bedrock-block": ""})
	read := func() Rendered {
		t.Helper()
		state, err := readPoolState(ctx, c, cephExec(f), in)
		if err != nil {
			t.Fatal(err)
		}
		in.Pools = state
		out, err := RenderStorage(in)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	classOf := func(out Rendered) string {
		class, _, _ := unstructured.NestedString(findObject(out.Objects, "CephBlockPool", blockPoolName).Object, "spec", "deviceClass")
		return class
	}
	requireCondition := func(out Rendered, reason string) {
		t.Helper()
		condition := meta.FindStatusCondition(out.Conditions, platformv1.ConditionStorageDeviceClass)
		if condition == nil || condition.Reason != reason {
			t.Fatalf("condition %+v, want %s", condition, reason)
		}
	}
	in.Cluster.Status.Conditions = []metav1.Condition{{Type: platformv1.ConditionStorageDeviceClass, Reason: "DeviceClassNotFound"}}
	in.Settings["storage.device-class"] = ""
	requireCondition(read(), "NotSet")
	in.Settings["storage.device-class"] = "ssd"
	out := read()
	requireCondition(out, "NotEnoughHosts")
	if classOf(out) != "" || findObject(out.Objects, "CephBlockPool", mgrPoolName) != nil {
		t.Fatal("a class that cannot hold the pools was applied")
	}

	f.classes = hostsOf("ssd", "ssd", "ssd")
	out = read()
	requireCondition(out, "Applying")
	for _, obj := range poolObjects(out.Objects) {
		if err := c.Create(ctx, obj); err != nil {
			t.Fatal(err)
		}
	}

	f.broken = true
	in.Settings["storage.device-class"] = ""
	out = read()
	requireCondition(out, "Kept")
	if classOf(out) != "ssd" || findObject(out.Objects, "CephBlockPool", mgrPoolName) == nil {
		t.Fatal("an empty Setting and an unreadable cluster took the class away")
	}
}

func TestBuiltInPoolsKeepTheirReplicasWhenTheSettingIsLowered(t *testing.T) {
	c := poolEnv(t)
	ctx := context.Background()
	hosts := []platformv1.Host{osdHost("a", "/dev/sdb"), osdHost("b", "/dev/sdb"), osdHost("c", "/dev/sdb")}
	in := storageInput(hosts, "3")
	render := func(replicas string) Rendered {
		t.Helper()
		in.Settings["storage.replicas"] = replicas
		state, err := readPoolState(ctx, c, cephExec(&layoutCeph{broken: true}), in)
		if err != nil {
			t.Fatal(err)
		}
		in.Pools = state
		out, err := RenderStorage(in)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	out := render("3")
	if condition := meta.FindStatusCondition(out.Conditions, platformv1.ConditionStorageReplicas); condition != nil {
		t.Fatalf("condition %+v", condition)
	}
	for _, obj := range poolObjects(out.Objects) {
		if err := c.Create(ctx, obj); err != nil {
			t.Fatal(err)
		}
	}

	out = render("2")
	golden := poolObjects(out.Objects)
	for _, obj := range golden {
		if spec := fmt.Sprint(obj.Object["spec"]); strings.Contains(spec, "size:2") || !strings.Contains(spec, "size:3") {
			t.Fatalf("%s lost replicas: %s", obj.GetName(), spec)
		}
	}
	condition := meta.FindStatusCondition(out.Conditions, platformv1.ConditionStorageReplicas)
	if condition == nil || condition.Status != metav1.ConditionFalse || condition.Reason != "SettingLower" {
		t.Fatalf("condition %+v", condition)
	}

	in.Cluster.Status.Conditions = []metav1.Condition{*condition}
	condition = meta.FindStatusCondition(render("3").Conditions, platformv1.ConditionStorageReplicas)
	if condition == nil || condition.Status != metav1.ConditionTrue || condition.Reason != "NotLower" {
		t.Fatalf("condition %+v", condition)
	}
}

func TestVolumeTypePoolGrowsOnlyWhenTheClassCanHoldTheData(t *testing.T) {
	c := poolEnv(t)
	ctx := context.Background()
	replicas := replicasSetting("1")
	createObjects(t, c, addOnBlockClass(), replicas, &bedrockstoragev1.VolumeType{ObjectMeta: metav1.ObjectMeta{Name: "quick"}, Spec: bedrockstoragev1.VolumeTypeSpec{DeviceClass: "ssd"}})
	f := healthyLayout(hostsOf("ssd", "ssd", "ssd"), map[string]string{"bedrock-block": "ssd"})
	size := func() int64 {
		n, _, _ := unstructured.NestedInt64(pool(t, c, "bedrock-class-ssd").Object, "spec", "replicated", "size")
		return n
	}
	reconcileType(t, c, f, "quick")
	poolReady(t, c, f, "bedrock-class-ssd", "ssd")
	requireTypeReason(t, reconcileType(t, c, f, "quick"), "Ready")

	replicas.Spec.Value = "3"
	if err := c.Update(ctx, replicas); err != nil {
		t.Fatal(err)
	}
	f.stored, f.usedRaw = 900, 900
	requireTypeReason(t, reconcileType(t, c, f, "quick"), "NotEnoughCapacity")
	if size() != 1 {
		t.Fatalf("size %d", size())
	}
	f.stored, f.usedRaw = 100, 100
	requireTypeReason(t, reconcileType(t, c, f, "quick"), "Ready")
	if size() != 3 {
		t.Fatalf("size %d", size())
	}
}

func TestVolumeTypePoolGrowthCountsOnlyTheDataOfItsClass(t *testing.T) {
	c := poolEnv(t)
	ctx := context.Background()
	replicas := replicasSetting("1")
	createObjects(t, c, addOnBlockClass(), replicas, &bedrockstoragev1.VolumeType{ObjectMeta: metav1.ObjectMeta{Name: "other"}, Spec: bedrockstoragev1.VolumeTypeSpec{DeviceClass: "ssd"}})
	f := healthyLayout(hostsOf("ssd", "ssd", "ssd", "hdd", "hdd", "hdd"), map[string]string{"bedrock-block": "hdd"})
	f.bytes["hdd"] = 1000000
	reconcileType(t, c, f, "other")
	poolReady(t, c, f, "bedrock-class-ssd", "ssd")
	requireTypeReason(t, reconcileType(t, c, f, "other"), "Ready")

	replicas.Spec.Value = "3"
	if err := c.Update(ctx, replicas); err != nil {
		t.Fatal(err)
	}
	f.stored, f.usedRaw = 5000, 5000
	// Ceph warns about every pool with one copy.
	f.health = "HEALTH_WARN"
	requireTypeReason(t, reconcileType(t, c, f, "other"), "Ready")
	if size, _, _ := unstructured.NestedInt64(pool(t, c, "bedrock-class-ssd").Object, "spec", "replicated", "size"); size != 3 {
		t.Fatalf("size %d", size)
	}
}

func TestBuiltInPoolsGainReplicasOnlyWhenTheHostsCanHoldThem(t *testing.T) {
	c := poolEnv(t)
	ctx := context.Background()
	in := storageInput([]platformv1.Host{osdHost("a", "/dev/sdb")}, "1")
	f := healthyLayout(hostsOf("ssd"), map[string]string{"bedrock-block": ""})
	render := func() Rendered {
		t.Helper()
		state, err := readPoolState(ctx, c, cephExec(f), in)
		if err != nil {
			t.Fatal(err)
		}
		in.Pools = state
		out, err := RenderStorage(in)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	for _, obj := range poolObjects(render().Objects) {
		if err := c.Create(ctx, obj); err != nil {
			t.Fatal(err)
		}
	}
	in.Settings["storage.replicas"] = "3"
	require := func(size, reason string) {
		t.Helper()
		out := render()
		for _, obj := range poolObjects(out.Objects) {
			if spec := fmt.Sprint(obj.Object["spec"]); !strings.Contains(spec, "size:"+size) {
				t.Fatalf("%s: want size %s: %s", obj.GetName(), size, spec)
			}
		}
		condition := meta.FindStatusCondition(out.Conditions, platformv1.ConditionStorageReplicas)
		got := ""
		if condition != nil {
			got = condition.Reason
		}
		if got != reason {
			t.Fatalf("condition %+v, want %q", condition, reason)
		}
	}
	require("1", "NotEnoughHosts")
	f.classes = hostsOf("ssd", "ssd", "ssd")
	f.stored = 900
	require("1", "NotEnoughCapacity")
	f.stored = 100
	f.unclean = true
	require("1", "CephNotReady")
	f.unclean = false
	f.broken = true
	require("1", "CephUnreadable")
	f.broken = false
	f.health = "HEALTH_WARN"
	require("3", "")
}
