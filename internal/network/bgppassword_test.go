package network

import (
	"context"
	"fmt"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestValidBGPPassword(t *testing.T) {
	for value, valid := range map[string]bool{
		"s3cret-Key_1":          true,
		strings.Repeat("a", 80): true,
		strings.Repeat("a", 81): false,
		"":                      false,
		"two words":             false,
		"tab\tin":               false,
		"line\nbreak":           false,
	} {
		err := ValidBGPPassword(value)
		if (err == nil) != valid {
			t.Errorf("%q: valid=%v err=%v", value, valid, err)
		}
		if err != nil && value != "" && strings.Contains(err.Error(), value) {
			t.Errorf("the error shows the password: %v", err)
		}
	}
}

func TestPasswordNeverPrints(t *testing.T) {
	cfg := BGP{Password: Password("hunter2hunter2")}
	for _, text := range []string{fmt.Sprint(cfg.Password), fmt.Sprintf("%v %+v %#v %s", cfg, cfg, cfg, cfg.Password)} {
		if strings.Contains(text, "hunter2") {
			t.Fatalf("printed: %s", text)
		}
	}
}

func putBGPPasswordSecret(t *testing.T, c client.Client, name, value string) {
	t.Helper()
	ctx := context.Background()
	if err := c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: BGPPasswordNamespace}}); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatal(err)
	}
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: BGPPasswordNamespace, Name: name}, Data: map[string][]byte{BGPPasswordKey: []byte(value)}}
	if err := c.Create(ctx, secret); apierrors.IsAlreadyExists(err) {
		err = c.Update(ctx, secret)
		if err != nil {
			t.Fatal(err)
		}
	} else if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Delete(ctx, secret) })
}

func eventMessages(t *testing.T, c client.Client) string {
	t.Helper()
	var events corev1.EventList
	if err := c.List(context.Background(), &events, client.InNamespace(clusterEventNamespace)); err != nil {
		t.Fatal(err)
	}
	var all []string
	for _, e := range events.Items {
		all = append(all, e.Reason+": "+e.Message)
	}
	return strings.Join(all, "\n")
}

// P7: Fabric supports a TCP-MD5 password on the BgpConf, Bedrock never
// wrote one. The source is a Secret; a Secret that breaks must not drop the
// sessions, and no message shows the password.
func TestUnderlayReconcilerCopiesTheBGPPasswordFromItsSecret(t *testing.T) {
	c, _ := testEnv(t)
	cleanUnderlay(t, c)
	secret := unique(t, "bgp-password")
	putBGPPasswordSecret(t, c, secret, "Md5-Key.one")
	for key, value := range bgpValues(map[string]string{"network.bgp.password-secret": secret}) {
		setSetting(t, key, value)
	}
	result, err := (&UnderlayReconciler{Client: c}).Reconcile(context.Background(), UnderlayRequest)
	if err != nil {
		t.Fatal(err)
	}
	if result.RequeueAfter == 0 {
		t.Fatal("a password Secret is not watched, so the reconciler must read it again later")
	}
	if spec := bgpConfSpecIn(t, c); spec["password"] != "Md5-Key.one" {
		t.Fatalf("spec.password %v", spec["password"])
	}

	putBGPPasswordSecret(t, c, secret, "two words secret")
	reconcileUnderlay(t, c)
	if spec := bgpConfSpecIn(t, c); spec["password"] != "Md5-Key.one" {
		t.Fatalf("a broken Secret must leave the BgpConf as it is: %v", spec["password"])
	}
	messages := eventMessages(t, c)
	if !strings.Contains(messages, "one word without spaces") || strings.Contains(messages, "two words secret") || strings.Contains(messages, "Md5-Key.one") {
		t.Fatalf("events:\n%s", messages)
	}

	setSetting(t, "network.bgp.password-secret", unique(t, "missing"))
	reconcileUnderlay(t, c)
	if spec := bgpConfSpecIn(t, c); spec["password"] != "Md5-Key.one" {
		t.Fatalf("a missing Secret must leave the BgpConf as it is: %v", spec)
	}
	if !strings.Contains(eventMessages(t, c), "which does not exist") {
		t.Fatal("no event for the missing Secret")
	}

	setSetting(t, "network.bgp.password-secret", "")
	reconcileUnderlay(t, c)
	if spec := bgpConfSpecIn(t, c); spec["password"] != nil {
		t.Fatalf("an empty Setting removes the password: %v", spec["password"])
	}
}
