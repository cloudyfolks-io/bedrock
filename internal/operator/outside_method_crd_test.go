package operator

import (
	"context"
	"testing"

	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
)

func TestCredentialOfAnOutsideMethod(t *testing.T) {
	c, _ := StartTestEnv(t)
	ctx := context.Background()
	credential := func(name, method string) *iamv1.Credential {
		return &iamv1.Credential{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
			Spec:       iamv1.CredentialSpec{UserRef: "carol", Method: method},
		}
	}

	outside := credential("carol-saxess", "saxess")
	createValid(t, c, outside)
	for _, method := range []string{"my-factor", "a", "Totp"} {
		createInvalid(t, c, credential("carol-bad", method), "spec.method")
	}
	var stored iamv1.Credential
	if err := c.Get(ctx, client.ObjectKeyFromObject(outside), &stored); err != nil {
		t.Fatal(err)
	}
	if stored.Spec.SecondFactor {
		t.Fatal("secondFactor must default to false")
	}
	stored.Spec.SecondFactor = true
	if err := c.Update(ctx, &stored); err == nil {
		t.Fatal("secondFactor must be immutable")
	}

	second := credential("carol-duo", "duo")
	second.Spec.SecondFactor = true
	createValid(t, c, second)
	if err := c.Get(ctx, client.ObjectKeyFromObject(second), &stored); err != nil {
		t.Fatal(err)
	}
	stored.Spec.SecondFactor = false
	if err := c.Update(ctx, &stored); err == nil {
		t.Fatal("secondFactor must be immutable")
	}
}

func TestAuthRequestKeepsTheOutsideSignIn(t *testing.T) {
	c, _ := StartTestEnv(t)
	ctx := context.Background()
	expiresAt := metav1.Now().Rfc3339Copy()
	request := &iamv1.AuthRequest{
		ObjectMeta: metav1.ObjectMeta{Name: "outsidesignin0000000000001", Namespace: "default"},
		Spec:       iamv1.AuthRequestSpec{ClientID: "bedrock-console", ExpiresAt: expiresAt},
	}
	createValid(t, c, request)
	factor := &iamv1.LoginFactor{Method: "saxess", Challenge: "c", Subject: "s", Code: "0042", ExpiresAt: expiresAt}
	request.Status.Login = iamv1.LoginState{Step: "factor", Factor: factor, PrimaryCredential: "uid"}
	if err := c.Status().Update(ctx, request); err != nil {
		t.Fatal(err)
	}
	var stored iamv1.AuthRequest
	if err := c.Get(ctx, client.ObjectKeyFromObject(request), &stored); err != nil {
		t.Fatal(err)
	}
	if got := stored.Status.Login; got.PrimaryCredential != "uid" || !equality.Semantic.DeepEqual(got.Factor, factor) {
		t.Fatalf("the API server pruned the outside sign-in: %+v", got)
	}
}
