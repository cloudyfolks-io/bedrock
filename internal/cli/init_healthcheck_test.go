package cli

import (
	"context"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	bedrockapi "github.com/cloudyfolks-io/bedrock/api"
	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/network"
)

func healthCheckClient(t *testing.T, objects ...client.Object) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := bedrockapi.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
}

func healthCheckSetting(t *testing.T, c client.Client) (string, bool) {
	t.Helper()
	var setting platformv1.Setting
	err := c.Get(context.Background(), client.ObjectKey{Name: network.SettingDefaultHealthCheck}, &setting)
	if apierrors.IsNotFound(err) {
		return "", false
	}
	if err != nil {
		t.Fatal(err)
	}
	return setting.Spec.Value, true
}

func TestFreshInstallChecksOmittedTCPListeners(t *testing.T) {
	c := healthCheckClient(t)
	if err := recordFreshInstallHealthCheck(context.Background(), c); err != nil {
		t.Fatal(err)
	}
	if value, found := healthCheckSetting(t, c); !found || value != "true" {
		t.Fatalf("setting %q found %v", value, found)
	}
	checked, err := network.DefaultHealthCheck(context.Background(), c)
	if err != nil || !checked {
		t.Fatalf("default %v %v", checked, err)
	}
}

func TestInitOnAnInstalledClusterKeepsTheHealthCheckDefault(t *testing.T) {
	cluster := &platformv1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: platformv1.ClusterName}}
	c := healthCheckClient(t, cluster)
	if err := recordFreshInstallHealthCheck(context.Background(), c); err != nil {
		t.Fatal(err)
	}
	if value, found := healthCheckSetting(t, c); found {
		t.Fatalf("an installed cluster must keep its listeners: setting %q", value)
	}
	checked, err := network.DefaultHealthCheck(context.Background(), c)
	if err != nil || checked {
		t.Fatalf("a cluster without the Setting keeps omitted checks off: %v %v", checked, err)
	}
}

func TestFreshInstallKeepsAnExplicitHealthCheckDefault(t *testing.T) {
	explicit := &platformv1.Setting{ObjectMeta: metav1.ObjectMeta{Name: network.SettingDefaultHealthCheck}, Spec: platformv1.SettingSpec{Value: "false"}}
	c := healthCheckClient(t, explicit)
	if err := recordFreshInstallHealthCheck(context.Background(), c); err != nil {
		t.Fatal(err)
	}
	if value, _ := healthCheckSetting(t, c); value != "false" {
		t.Fatalf("setting %q", value)
	}
}
