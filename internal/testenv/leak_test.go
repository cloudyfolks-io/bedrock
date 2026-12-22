package testenv

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestCloseWaitsForAWriteThatItsCallerGaveUp(t *testing.T) {
	var stored atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		time.Sleep(300 * time.Millisecond)
		stored.Store(true)
	}))
	t.Cleanup(server.Close)
	access := newGate()
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, server.URL, strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	answer := make(chan error, 1)
	go func() {
		resp, err := access.wrap(http.DefaultTransport).RoundTrip(req)
		if err == nil {
			_ = resp.Body.Close()
		}
		answer <- err
	}()
	<-ctx.Done()
	if err := access.close(); err != nil {
		t.Fatal(err)
	}
	if !stored.Load() {
		t.Fatal("the write can still be stored after the test")
	}
	if err := <-answer; !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("the caller that gave up got %v", err)
	}
}

func TestAWriteThatItsCallerGaveUpBeforehandIsNotSent(t *testing.T) {
	var sent atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { sent.Store(true) }))
	t.Cleanup(server.Close)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL, strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := newGate().wrap(http.DefaultTransport).RoundTrip(req)
	if err == nil {
		_ = resp.Body.Close()
	}
	if !errors.Is(err, context.Canceled) || sent.Load() {
		t.Fatalf("sent %t, error %v", sent.Load(), err)
	}
}

func TestStartUndoesTheLabelsOfADefinition(t *testing.T) {
	var hosts []string
	for range 2 {
		t.Run("", func(t *testing.T) {
			config := Start(t, options())
			hosts = append(hosts, config.Host)
			c := testClient(t, config)
			var definitions apiextensionsv1.CustomResourceDefinitionList
			if err := c.List(t.Context(), &definitions); err != nil {
				t.Fatal(err)
			}
			for _, definition := range definitions.Items {
				if definition.Labels["left"] != "behind" {
					before := definition.DeepCopy()
					metav1.SetMetaDataLabel(&definition.ObjectMeta, "left", "behind")
					if err := c.Patch(t.Context(), &definition, client.MergeFrom(before)); err != nil {
						t.Fatal(err)
					}
					continue
				}
				t.Fatalf("%s still has the label of the last test", definition.Name)
			}
		})
	}
	if hosts[0] != hosts[1] {
		t.Error("a label needed a new control plane")
	}
}

// What a test removes itself leaves no trace in etcd, but the API server can still act on it for a while.
func TestStartForgetsAPolicyThatTheLastTestRemoved(t *testing.T) {
	for range 3 {
		t.Run("", func(t *testing.T) {
			config := Start(t, options())
			c := testClient(t, config)
			object := &corev1.ConfigMap{ObjectMeta: meta("default", "probe")}
			if err := c.Create(t.Context(), object.DeepCopy(), client.DryRunAll); err != nil {
				t.Fatalf("the policy of the last test still counts: %v", err)
			}
			policy, binding := refusal("probe", admissionv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"configmaps"}})
			clientset, err := kubernetes.NewForConfig(config)
			if err != nil {
				t.Fatal(err)
			}
			if err := createPolicy(clientset, policy, binding); err != nil {
				t.Fatal(err)
			}
			eventually(t, func() bool { return c.Create(t.Context(), object.DeepCopy(), client.DryRunAll) != nil })
			for _, removed := range []client.Object{binding, policy} {
				if err := c.Delete(t.Context(), removed); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestStartRefusesALateChange(t *testing.T) {
	p := &plane{baseline: map[string]record{"/registry/a": {revision: 5}}}
	for name, records := range map[string]map[string]record{
		"changed": {"/registry/a": {revision: 6}},
		"removed": {},
		"added":   {"/registry/a": {revision: 5}, "/registry/b": {revision: 6}},
	} {
		if err := p.takeOver(records, nil); err == nil {
			t.Errorf("an object that was %s after the reset was accepted", name)
		}
	}
	if err := p.takeOver(map[string]record{"/registry/a": {revision: 9}}, map[string]int64{"/registry/a": 9}); err != nil {
		t.Errorf("the restored object was refused: %v", err)
	}
}
