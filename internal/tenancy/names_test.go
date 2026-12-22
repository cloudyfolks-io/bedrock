package tenancy

import (
	"reflect"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
)

func TestProjectObjectLabels(t *testing.T) {
	project := iamv1.Project{ObjectMeta: metav1.ObjectMeta{Name: "shop"}, Spec: iamv1.ProjectSpec{TenantRef: "acme"}}
	want := commonv1.TenantLabels("Project", "shop", "acme", "shop")
	if got := ProjectObjectLabels(project); !reflect.DeepEqual(got, want) {
		t.Fatalf("labels = %v, want %v", got, want)
	}
}

func TestTenantObjectLabels(t *testing.T) {
	tenant := iamv1.Tenant{ObjectMeta: metav1.ObjectMeta{Name: "acme"}}
	got := TenantObjectLabels(tenant)
	if want := commonv1.TenantLabels("Tenant", "acme", "acme", ""); !reflect.DeepEqual(got, want) {
		t.Fatalf("labels = %v, want %v", got, want)
	}
	if _, found := got[commonv1.LabelProject]; found {
		t.Fatalf("tenant labels carry a project label: %v", got)
	}
}
