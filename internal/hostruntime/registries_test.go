package hostruntime

import (
	"context"
	"errors"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func registriesSecret(data string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "bedrock-system", Name: RegistriesSecret},
		Data:       map[string][]byte{RegistriesKey: []byte(data)},
	}
}

func TestHostedRegistry(t *testing.T) {
	ctx := context.Background()
	c := fake.NewClientBuilder().WithObjects(registriesSecret(`[{"Registry":"registry.example.com","CA":"pem"}]`)).Build()
	registry, ca, err := HostedRegistry(ctx, c)
	if err != nil || registry != "registry.example.com" || ca != "pem" {
		t.Fatalf("got %q %q %v", registry, ca, err)
	}
	if mirrors, err := Registries(ctx, fake.NewClientBuilder().Build()); err != nil || len(mirrors) != 0 {
		t.Fatalf("a missing Secret asks for no entry: %v %v", mirrors, err)
	}
	if _, err := Registries(ctx, fake.NewClientBuilder().WithObjects(registriesSecret("x")).Build()); err == nil {
		t.Fatal("a Secret that cannot be parsed is not an empty one")
	}
	broken := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
		return errors.New("forbidden")
	}}).Build()
	if _, err := Registries(ctx, broken); err == nil {
		t.Fatal("a Secret that cannot be read is not an empty one")
	}
}
