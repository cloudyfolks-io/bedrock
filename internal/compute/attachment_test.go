package compute

import (
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	networkv1 "github.com/cloudyfolks-io/bedrock/api/network/v1alpha1"
)

func readySubnet(status metav1.ConditionStatus) networkv1.Subnet {
	subnet := networkv1.Subnet{ObjectMeta: metav1.ObjectMeta{Namespace: "acme-web", Name: "default"}}
	subnet.Status.Conditions = []metav1.Condition{{Type: commonv1.ConditionReady, Status: status}}
	return subnet
}

func TestSubnetReady(t *testing.T) {
	if err := SubnetReady(readySubnet(metav1.ConditionTrue)); err != nil {
		t.Fatal(err)
	}
	if err := SubnetReady(readySubnet(metav1.ConditionFalse)); err != ErrSubnetNotReady {
		t.Fatal(err)
	}
	if err := SubnetReady(networkv1.Subnet{}); err != ErrSubnetNotReady {
		t.Fatal(err)
	}
}
