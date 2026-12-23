package store

import (
	"context"
	"errors"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	bedrockapi "github.com/cloudyfolks-io/bedrock/api"
	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/release"
)

type outsideObjects struct {
	user       *iamv1.User
	credential *iamv1.Credential
	provider   *iamv1.FactorProvider
}

func usableOutside() outsideObjects {
	enrolled := metav1.Now()
	return outsideObjects{
		user: &iamv1.User{
			ObjectMeta: metav1.ObjectMeta{Name: "alice", Namespace: release.SystemNamespace, UID: "user-uid"},
			Spec:       iamv1.UserSpec{Username: "alice", Groups: []string{"ops"}},
		},
		credential: &iamv1.Credential{
			ObjectMeta: metav1.ObjectMeta{
				Name: "alice-saxess", Namespace: release.SystemNamespace, UID: "credential-uid",
				OwnerReferences: []metav1.OwnerReference{{APIVersion: iamv1.GroupVersion.String(), Kind: "User", Name: "alice", UID: "user-uid"}},
			},
			Spec:   iamv1.CredentialSpec{UserRef: "alice", Method: "saxess"},
			Status: iamv1.CredentialStatus{EnrolledAt: &enrolled},
		},
		provider: &iamv1.FactorProvider{
			ObjectMeta: metav1.ObjectMeta{Name: "saxess", Namespace: release.SystemNamespace},
			Spec:       iamv1.FactorProviderSpec{Uses: []string{iamv1.FactorUseSignIn}, Groups: []string{"ops"}},
		},
	}
}

func outsideRequest() iamv1.AuthRequest {
	return iamv1.AuthRequest{Status: iamv1.AuthRequestStatus{
		Subject: "alice",
		Login:   iamv1.LoginState{Username: "alice", Primary: "saxess", PrimaryCredential: "credential-uid"},
	}}
}

func TestAnOutsideSignInIsCheckedAgain(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	if err := bedrockapi.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name    string
		change  func(*outsideObjects)
		missing string
		holds   bool
	}{
		{name: "unchanged", holds: true},
		{name: "user disabled", change: func(o *outsideObjects) { o.user.Spec.Disabled = true }},
		{name: "user recreated", change: func(o *outsideObjects) { o.user.UID = "other" }},
		{name: "user gone", missing: "user"},
		{name: "user renamed", change: func(o *outsideObjects) { o.user.Spec.Username = "bob" }},
		{name: "user out of the groups", change: func(o *outsideObjects) { o.user.Spec.Groups = nil }},
		{name: "credential gone", missing: "credential"},
		{name: "credential replaced", change: func(o *outsideObjects) { o.credential.UID = "other" }},
		{name: "credential pending", change: func(o *outsideObjects) { o.credential.Status.EnrolledAt = nil }},
		{name: "credential without owner", change: func(o *outsideObjects) { o.credential.OwnerReferences = nil }},
		{name: "credential of another user", change: func(o *outsideObjects) { o.credential.Spec.UserRef = "bob" }},
		{name: "credential of another method", change: func(o *outsideObjects) { o.credential.Spec.Method = "duo" }},
		{name: "provider gone", missing: "provider"},
		{name: "use removed", change: func(o *outsideObjects) { o.provider.Spec.Uses = []string{iamv1.FactorUseSecondFactor} }},
		{name: "groups changed", change: func(o *outsideObjects) { o.provider.Spec.Groups = []string{"other"} }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			objects := usableOutside()
			if tc.change != nil {
				tc.change(&objects)
			}
			present := map[string]client.Object{"user": objects.user, "credential": objects.credential, "provider": objects.provider}
			delete(present, tc.missing)
			builder := fake.NewClientBuilder().WithScheme(scheme)
			for _, obj := range present {
				builder = builder.WithObjects(obj)
			}
			reader := builder.Build()
			// The built-in flag says nothing about an outside method.
			for _, builtIn := range []bool{false, true} {
				err := CheckAuthRequestSubject(ctx, reader, outsideRequest(), builtIn)
				if tc.holds && err != nil {
					t.Fatal(err)
				}
				if !tc.holds && !errors.Is(err, ErrOutsideRevoked) {
					t.Fatalf("got %v", err)
				}
			}
		})
	}
}

func TestOnlyASignInWithoutCredentialIsTheBuiltIn(t *testing.T) {
	if !BuiltInSAxess(iamv1.LoginState{Primary: iamv1.MethodSAxess}) {
		t.Fatal("the built-in sign-in")
	}
	if BuiltInSAxess(outsideRequest().Status.Login) {
		t.Fatal("a FactorProvider named saxess is not the built-in")
	}
}
