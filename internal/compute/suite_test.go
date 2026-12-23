package compute

import (
	"context"
	"os"
	"strconv"
	"sync"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/util/flowcontrol"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	bedrockapi "github.com/cloudyfolks-io/bedrock/api"
	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	storagev1 "github.com/cloudyfolks-io/bedrock/api/storage/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/network"
	"github.com/cloudyfolks-io/bedrock/internal/testenv"
)

var (
	sharedEnv    *envtest.Environment
	sharedOnce   sync.Once
	sharedConfig *rest.Config
	sharedErr    error
	sharedCancel context.CancelFunc
	ipCacheOnce  sync.Once
	ipCache      cache.Cache
	namespaceSeq int
	namespaceMu  sync.Mutex
)

func testScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := bedrockapi.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return scheme
}

func startFreshEnv(t *testing.T, paths []string) (client.Client, *rest.Config) {
	t.Helper()
	cfg := testenv.Start(t, testenv.Options{CRDPaths: paths})
	c, err := client.New(cfg, client.Options{Scheme: testScheme(t)})
	if err != nil {
		t.Fatal(err)
	}
	must(t, createDefaultVolumeType(t, cfg))
	return c, cfg
}

func startEnv(t *testing.T) (client.Client, *rest.Config) {
	t.Helper()
	sharedOnce.Do(func() {
		sharedEnv = testenv.New(testenv.Options{CRDPaths: testenv.CRDPaths()})
		sharedConfig, sharedErr = sharedEnv.Start()
		if sharedErr == nil {
			sharedConfig.RateLimiter = flowcontrol.NewFakeAlwaysRateLimiter()
			// The operator creates the type block on every installation.
			sharedErr = createDefaultVolumeType(t, sharedConfig)
		}
	})
	if sharedErr != nil {
		t.Fatal(sharedErr)
	}
	c, err := client.New(sharedConfig, client.Options{Scheme: testScheme(t)})
	if err != nil {
		t.Fatal(err)
	}
	return c, rest.CopyConfig(sharedConfig)
}

func createDefaultVolumeType(t *testing.T, cfg *rest.Config) error {
	c, err := client.New(cfg, client.Options{Scheme: testScheme(t)})
	if err != nil {
		return err
	}
	volumeType := &storagev1.VolumeType{ObjectMeta: metav1.ObjectMeta{Name: storagev1.DefaultVolumeType}}
	if err := c.Create(context.Background(), volumeType); err != nil {
		if apierrors.IsAlreadyExists(err) {
			return nil
		}
		return err
	}
	volumeType.Status.Conditions = []metav1.Condition{{Type: commonv1.ConditionReady, Status: metav1.ConditionTrue, Reason: "Test", LastTransitionTime: metav1.Now()}}
	return c.Status().Update(context.Background(), volumeType)
}

func sharedFabricIPs() client.Reader {
	ipCacheOnce.Do(func() {
		scheme := runtime.NewScheme()
		if err := clientgoscheme.AddToScheme(scheme); err != nil {
			panic(err)
		}
		var err error
		if ipCache, err = cache.New(sharedConfig, cache.Options{Scheme: scheme}); err != nil {
			panic(err)
		}
		if err := network.IndexFabricIPs(context.Background(), ipCache); err != nil {
			panic(err)
		}
		var ctx context.Context
		ctx, sharedCancel = context.WithCancel(context.Background())
		go func() { _ = ipCache.Start(ctx) }()
		if !ipCache.WaitForCacheSync(ctx) {
			panic("the Fabric IP cache did not sync")
		}
	})
	return ipCache
}

func TestMain(m *testing.M) {
	code := testenv.Run(m)
	if sharedCancel != nil {
		sharedCancel()
	}
	if sharedEnv != nil {
		_ = sharedEnv.Stop()
	}
	os.Exit(code)
}

func newProjectNamespace(t *testing.T, c client.Client, name string) {
	t.Helper()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name:   name,
		Labels: map[string]string{commonv1.LabelTenant: "acme", commonv1.LabelProject: "web"},
	}}
	if err := c.Create(context.Background(), ns); err != nil {
		t.Fatal(err)
	}
}

func uniqueNamespaceSuffix() string {
	namespaceMu.Lock()
	defer namespaceMu.Unlock()
	namespaceSeq++
	return strconv.Itoa(namespaceSeq)
}

func uniqueNamespace(t *testing.T, c client.Client) string {
	t.Helper()
	name := "acme-web-" + uniqueNamespaceSuffix()
	newProjectNamespace(t, c, name)
	return name
}

func fixtureVM(namespace, name string) computev1.VirtualMachine {
	return computev1.VirtualMachine{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Spec: computev1.VirtualMachineSpec{
			InstanceType: "u1.medium",
			Preference:   "ubuntu",
			Image:        &commonv1.ImageRef{Name: "ubuntu-24.04", Scope: commonv1.ImageScopeCluster},
			RootDisk:     computev1.VMRootDisk{SizeGi: 40},
			Disks:        []computev1.VMDisk{{VolumeRef: "data1"}},
			Networks:     []computev1.VMNetwork{{SubnetRef: "default", SecurityGroups: []string{"web"}}},
			CloudInit:    &computev1.VMCloudInit{UserData: "#cloud-config\nhostname: web-1\n"},
			SSHKeys:      []string{"alice"},
			Running:      true,
		},
	}
}

func gvk(group, version, kind string) schema.GroupVersionKind {
	return schema.GroupVersionKind{Group: group, Version: version, Kind: kind}
}

func TestThirdPartyKindsAreServed(t *testing.T) {
	c, _ := startEnv(t)
	kinds := []schema.GroupVersionKind{
		gvk("kubevirt.io", "v1", "VirtualMachine"),
		gvk("kubevirt.io", "v1", "VirtualMachineInstance"),
		gvk("kubevirt.io", "v1", "VirtualMachineInstanceMigration"),
		gvk("snapshot.kubevirt.io", "v1beta1", "VirtualMachineSnapshot"),
		gvk("instancetype.kubevirt.io", "v1beta1", "VirtualMachineClusterInstancetype"),
		gvk("instancetype.kubevirt.io", "v1beta1", "VirtualMachineClusterPreference"),
		gvk("cdi.kubevirt.io", "v1beta1", "DataVolume"),
		gvk("cdi.kubevirt.io", "v1beta1", "DataSource"),
		gvk("snapshot.storage.k8s.io", "v1", "VolumeSnapshot"),
		gvk("snapshot.storage.k8s.io", "v1", "VolumeSnapshotClass"),
		gvk("k8s.cni.cncf.io", "v1", "NetworkAttachmentDefinition"),
	}
	for _, kind := range kinds {
		if _, err := c.RESTMapper().RESTMapping(kind.GroupKind(), kind.Version); err != nil {
			t.Errorf("kind %s is not served: %v", kind, err)
		}
	}
	for _, kind := range []string{"VirtualMachine", "Volume", "VolumeSnapshot", "SSHKey", "Image", "ClusterImage", "Subnet", "SecurityGroup", "ElasticIP"} {
		if _, err := c.RESTMapper().RESTMapping(schema.GroupKind{Group: bedrockapi.GroupVersionOf(kind).Group, Kind: kind}, platformv1.GroupVersion.Version); err != nil {
			t.Errorf("bedrock kind %s is not served: %v", kind, err)
		}
	}
}
