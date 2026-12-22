package operator

import (
	"context"
	"encoding/json"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
)

func TestCRDsRoundTrip(t *testing.T) {
	c, _ := StartTestEnv(t)
	ctx := context.Background()

	setting := &platformv1.Setting{ObjectMeta: metav1.ObjectMeta{Name: "platform.host"}, Spec: platformv1.SettingSpec{Value: "lab.example"}}
	if err := c.Create(ctx, setting); err != nil {
		t.Fatal(err)
	}
	host := &platformv1.Host{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}, Spec: platformv1.HostSpec{Roles: []string{platformv1.RoleControlPlane}}}
	if err := c.Create(ctx, host); err != nil {
		t.Fatal(err)
	}
	bad := &platformv1.Host{ObjectMeta: metav1.ObjectMeta{Name: "node-2"}, Spec: platformv1.HostSpec{Roles: []string{"storage"}}}
	if err := c.Create(ctx, bad); err == nil {
		t.Fatal("invalid role must be rejected by the CRD schema")
	}
	var got platformv1.Setting
	if err := c.Get(ctx, client.ObjectKey{Name: "platform.host"}, &got); err != nil {
		t.Fatal(err)
	}
	if got.Spec.Value != "lab.example" {
		t.Fatalf("value %q", got.Spec.Value)
	}
}

func TestClusterJoinCIDRDefaultsAndIsImmutable(t *testing.T) {
	c, _ := StartTestEnv(t)
	ctx := context.Background()
	cluster := &platformv1.Cluster{
		ObjectMeta: metav1.ObjectMeta{Name: platformv1.ClusterName},
		Spec:       platformv1.ClusterSpec{API: platformv1.APISpec{VIP: "10.0.0.10"}},
	}
	if err := c.Create(ctx, cluster); err != nil {
		t.Fatal(err)
	}
	if cluster.Spec.JoinCIDR != "100.64.0.0/16" {
		t.Fatalf("joinCIDR must default to the kube-ovn join subnet: %q", cluster.Spec.JoinCIDR)
	}
	cluster.Spec.Registry.Mirror = "mirror.example.com"
	if err := c.Update(ctx, cluster); err != nil {
		t.Fatalf("updating another field must not trip the joinCIDR immutability rule: %v", err)
	}
	cluster.Spec.JoinCIDR = "100.99.0.0/16"
	if err := c.Update(ctx, cluster); err == nil {
		t.Fatal("joinCIDR must be immutable")
	}
}

func TestClusterPodMTUMustBeFrom576To9000(t *testing.T) {
	c, _ := StartTestEnv(t)
	ctx := context.Background()
	for _, mtu := range []int32{575, 9001} {
		cluster := newCluster()
		cluster.Spec.PodMTU = mtu
		if err := c.Create(ctx, cluster); err == nil {
			t.Fatalf("podMTU %d must be rejected", mtu)
		}
	}
	cluster := newCluster()
	cluster.Spec.PodMTU = 1500
	if err := c.Create(ctx, cluster); err != nil {
		t.Fatal(err)
	}
	if cluster.Spec.PodMTU != 1500 {
		t.Fatalf("podMTU %d", cluster.Spec.PodMTU)
	}
}

func clusterWithEncryption(encryption platformv1.EncryptionSpec) *platformv1.Cluster {
	return &platformv1.Cluster{
		ObjectMeta: metav1.ObjectMeta{Name: platformv1.ClusterName},
		Spec:       platformv1.ClusterSpec{API: platformv1.APISpec{VIP: "10.0.0.10"}, Encryption: encryption},
	}
}

func currentCluster(t *testing.T, c client.Client) *platformv1.Cluster {
	t.Helper()
	var cluster platformv1.Cluster
	if err := c.Get(context.Background(), client.ObjectKey{Name: platformv1.ClusterName}, &cluster); err != nil {
		t.Fatal(err)
	}
	return &cluster
}

func kmsEncryption(endpoint string) platformv1.EncryptionSpec {
	return platformv1.EncryptionSpec{KMS: &platformv1.KMSSpec{Endpoint: endpoint}}
}

func TestClusterKMSIsImmutable(t *testing.T) {
	c, _ := StartTestEnv(t)
	ctx := context.Background()
	createValid(t, c, clusterWithEncryption(kmsEncryption("unix:///run/kms/kms.sock")))

	changed := currentCluster(t, c)
	changed.Spec.Encryption.KMS.Endpoint = "unix:///run/kms/other.sock"
	updateInvalid(t, c, changed, "encryption.kms is set at install and is immutable")

	removed := currentCluster(t, c)
	removed.Spec.Encryption = platformv1.EncryptionSpec{}
	updateInvalid(t, c, removed, "encryption.kms is set at install and is immutable")

	window := currentCluster(t, c)
	window.Spec.Registry.Mirror = "mirror.example.com"
	if err := c.Update(ctx, window); err != nil {
		t.Fatalf("updating another field must not trip the KMS immutability rule: %v", err)
	}
}

func TestClusterKMSCannotBeAdded(t *testing.T) {
	c, _ := StartTestEnv(t)
	ctx := context.Background()
	createValid(t, c, clusterWithEncryption(platformv1.EncryptionSpec{}))

	added := currentCluster(t, c)
	added.Spec.Encryption = kmsEncryption("unix:///run/kms/kms.sock")
	updateInvalid(t, c, added, "encryption.kms is set at install and is immutable")

	concurrency := currentCluster(t, c)
	concurrency.Spec.Registry.Mirror = "mirror.example.com"
	if err := c.Update(ctx, concurrency); err != nil {
		t.Fatalf("updating another field must not trip the KMS immutability rule: %v", err)
	}
}

func TestClusterKMSEndpointPattern(t *testing.T) {
	c, _ := StartTestEnv(t)
	createInvalid(t, c, clusterWithEncryption(kmsEncryption("/run/kms.sock")), "should match")
}

const adoptImmutableMessage = "storage.adopt cannot be added or removed after install and its fsid is immutable"

func clusterWithAdopt(adopt *platformv1.AdoptSpec) *platformv1.Cluster {
	cluster := clusterWithEncryption(platformv1.EncryptionSpec{})
	cluster.Spec.Storage.Adopt = adopt
	return cluster
}

func TestClusterAdoptKeepsItsFSID(t *testing.T) {
	c, _ := StartTestEnv(t)
	ctx := context.Background()
	createValid(t, c, clusterWithAdopt(adoptSpec()))

	fsid := currentCluster(t, c)
	fsid.Spec.Storage.Adopt.FSID = "0f1e2d3c-4b5a-4968-8776-655443322110"
	updateInvalid(t, c, fsid, adoptImmutableMessage)

	removed := currentCluster(t, c)
	removed.Spec.Storage = platformv1.ClusterStorageSpec{}
	updateInvalid(t, c, removed, adoptImmutableMessage)

	changes := map[string]func(*platformv1.AdoptSpec){
		"block pool": func(adopt *platformv1.AdoptSpec) { adopt.Pools.Block = "other-block" },
		"device":     func(adopt *platformv1.AdoptSpec) { adopt.Hosts[0].Devices = []string{"/dev/disk/by-id/wwn-0x9"} },
		"cephx": func(adopt *platformv1.AdoptSpec) {
			adopt.Cephx = &runtime.RawExtension{Raw: []byte(`{"daemon":{"keyType":"aes"}}`)}
		},
	}
	for name, change := range changes {
		t.Run(name, func(t *testing.T) {
			changed := currentCluster(t, c)
			change(changed.Spec.Storage.Adopt)
			if err := c.Update(ctx, changed); err != nil {
				t.Fatalf("a change of %s must pass: %v", name, err)
			}
		})
	}
	if got := currentCluster(t, c).Spec.Storage.Adopt; got.Pools.Block != "other-block" || got.FSID != adoptFSID {
		t.Fatalf("adopt %+v", got)
	}
}

func storedClusterWithoutStorage(t *testing.T, c client.Client) *unstructured.Unstructured {
	t.Helper()
	stored := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": platformv1.GroupVersion.String(),
		"kind":       "Cluster",
		"metadata":   map[string]any{"name": platformv1.ClusterName},
		"spec":       map[string]any{"api": map[string]any{"vip": "10.0.0.10"}},
	}}
	createValid(t, c, stored)
	current := &unstructured.Unstructured{}
	current.SetGroupVersionKind(stored.GroupVersionKind())
	if err := c.Get(context.Background(), client.ObjectKey{Name: platformv1.ClusterName}, current); err != nil {
		t.Fatal(err)
	}
	if _, found, _ := unstructured.NestedMap(current.Object, "spec", "storage"); found {
		t.Fatal("the stored Cluster must have no storage key")
	}
	return current
}

func TestClusterStoredWithoutStorageCannotGainAdopt(t *testing.T) {
	c, _ := StartTestEnv(t)
	ctx := context.Background()
	current := storedClusterWithoutStorage(t, c)

	raw, err := json.Marshal(adoptSpec())
	if err != nil {
		t.Fatal(err)
	}
	var adopt map[string]any
	if err := json.Unmarshal(raw, &adopt); err != nil {
		t.Fatal(err)
	}
	added := current.DeepCopy()
	if err := unstructured.SetNestedMap(added.Object, map[string]any{"adopt": adopt}, "spec", "storage"); err != nil {
		t.Fatal(err)
	}
	updateInvalid(t, c, added, adoptImmutableMessage)

	concurrency := current.DeepCopy()
	if err := unstructured.SetNestedField(concurrency.Object, "mirror.example.com", "spec", "registry", "mirror"); err != nil {
		t.Fatal(err)
	}
	if err := c.Update(ctx, concurrency); err != nil {
		t.Fatalf("updating another field of a Cluster without storage must pass: %v", err)
	}
}

func TestClusterAdoptCannotBeAdded(t *testing.T) {
	c, _ := StartTestEnv(t)
	ctx := context.Background()
	createValid(t, c, clusterWithAdopt(nil))

	added := currentCluster(t, c)
	added.Spec.Storage.Adopt = adoptSpec()
	updateInvalid(t, c, added, adoptImmutableMessage)

	concurrency := currentCluster(t, c)
	concurrency.Spec.Registry.Mirror = "mirror.example.com"
	if err := c.Update(ctx, concurrency); err != nil {
		t.Fatalf("updating another field must not trip the adopt immutability rule: %v", err)
	}
}
