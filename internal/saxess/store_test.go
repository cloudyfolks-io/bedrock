package saxess

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/cloudyfolks-io/bedrock/internal/testenv"
)

func TestMain(m *testing.M) { testenv.Main(m) }

func TestSecretStoreRetriesAgainstNewResourceVersion(t *testing.T) {
	ctx := context.Background()
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "bedrock-system", Name: "saxess-state"},
		Data:       map[string][]byte{stateKey: []byte("{}\n")},
	}
	c := fake.NewClientBuilder().WithObjects(secret).Build()
	key := client.ObjectKeyFromObject(secret)
	w := &conflictingWriter{Client: c}
	s := NewSecretStore(c, w, key)
	calls := 0
	err := s.Update(ctx, func(*State) error {
		calls++
		return nil
	})
	if !errors.Is(err, errInvalidState) || calls != 1 || w.writes != 1 {
		t.Fatalf("result = %v, callbacks = %d, writes = %d", err, calls, w.writes)
	}
	if err := c.Get(ctx, key, secret); err != nil || string(secret.Data[stateKey]) != "null" {
		t.Fatalf("competing update lost or rejected update committed: %+v, %v", secret, err)
	}
}

type conflictingWriter struct {
	client.Client
	writes int
}

func (w *conflictingWriter) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	w.writes++
	if w.writes == 1 {
		var competing corev1.Secret
		if err := w.Get(ctx, client.ObjectKeyFromObject(obj), &competing); err != nil {
			return err
		}
		competing.Data[stateKey] = []byte("null")
		if err := w.Client.Update(ctx, &competing); err != nil {
			return err
		}
	}
	return w.Client.Update(ctx, obj, opts...)
}

func TestSecretStoreCreatesMissingSecretOnlyWhenAsked(t *testing.T) {
	ctx := context.Background()
	c := fake.NewClientBuilder().Build()
	key := client.ObjectKey{Namespace: "saxess", Name: "saxess-state"}
	if err := NewSecretStore(c, c, key).View(ctx, func(*State) error { return nil }); !apierrors.IsNotFound(err) {
		t.Fatalf("a store that may not create: %v", err)
	}
	store := NewSecretStore(c, c, key).CreateIfMissing()
	if err := store.View(ctx, func(*State) error { return nil }); err != nil {
		t.Fatal(err)
	}
	var secret corev1.Secret
	if err := c.Get(ctx, key, &secret); err != nil || string(secret.Data[stateKey]) != "{}" {
		t.Fatalf("created Secret: %v, %q", err, secret.Data[stateKey])
	}
}

func TestSecretStoreAtItsSizeLimit(t *testing.T) {
	ctx := context.Background()
	c := fake.NewClientBuilder().Build()
	store := NewSecretStore(c, c, client.ObjectKey{Namespace: "saxess", Name: "saxess-state"}).CreateIfMissing()
	filler := strings.Repeat("x", 1000)
	audits := func(s *State, count int) {
		s.Audit = map[string]ApprovalAudit{}
		for i := range count {
			s.Audit[fmt.Sprint(i)] = ApprovalAudit{Proof: filler, ApprovedAt: time.Unix(int64(i), 0)}
		}
	}
	// History goes first, the oldest before the newest.
	if err := store.Update(ctx, func(s *State) error { audits(s, 600); return nil }); err != nil {
		t.Fatal(err)
	}
	var newest, oldest bool
	var kept int
	if err := store.View(ctx, func(s *State) error {
		_, newest = s.Audit["599"]
		_, oldest = s.Audit["0"]
		kept = len(s.Audit)
		return nil
	}); err != nil || !newest || oldest || kept == 0 {
		t.Fatalf("audit after the limit: %v, %d kept, newest %v, oldest %v", err, kept, newest, oldest)
	}
	devices := func(s *State, count int) {
		s.Devices = map[string]Device{}
		for i := range count {
			s.Devices[fmt.Sprint(i)] = Device{OperatorID: filler}
		}
	}
	if err := store.Update(ctx, func(s *State) error { devices(s, 600); return nil }); !errors.Is(err, ErrStateFull) {
		t.Fatalf("growth over the limit: %v", err)
	}
	// A state that is over the limit can still shrink, such as by a revocation.
	var secret corev1.Secret
	if err := c.Get(ctx, client.ObjectKey{Namespace: "saxess", Name: "saxess-state"}, &secret); err != nil {
		t.Fatal(err)
	}
	over := State{}
	devices(&over, 600)
	encoded, err := json.Marshal(over)
	if err != nil {
		t.Fatal(err)
	}
	secret.Data[stateKey] = encoded
	if err := c.Update(ctx, &secret); err != nil {
		t.Fatal(err)
	}
	if err := store.Update(ctx, func(s *State) error { delete(s.Devices, "0"); return nil }); err != nil {
		t.Fatalf("shrinking a state over the limit: %v", err)
	}
}

func TestSecretStoreTakesWritesOfTwoReplicas(t *testing.T) {
	ctx := context.Background()
	c, err := client.New(testenv.Start(t, testenv.Options{}), client.Options{})
	if err != nil {
		t.Fatal(err)
	}
	key := client.ObjectKey{Namespace: "default", Name: "two-replicas"}
	replicas := []*SecretStore{
		NewSecretStore(c, c, key).CreateIfMissing(),
		NewSecretStore(c, c, key).CreateIfMissing(),
	}
	const each = 20
	results := make(chan error, 2*each)
	for r, store := range replicas {
		for i := range each {
			go func() {
				results <- store.Update(ctx, func(s *State) error {
					if s.Tokens == nil {
						s.Tokens = map[string]string{}
					}
					s.Tokens[fmt.Sprintf("%d-%d", r, i)] = "x"
					return nil
				})
			}()
		}
	}
	for range 2 * each {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
	if err := replicas[0].View(ctx, func(s *State) error {
		if len(s.Tokens) != 2*each {
			t.Errorf("%d of %d writes are kept", len(s.Tokens), 2*each)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
