package testenv

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestMain(m *testing.M) { Main(m) }

func testClient(t *testing.T, config *rest.Config) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := errors.Join(clientgoscheme.AddToScheme(scheme), apiextensionsv1.AddToScheme(scheme)); err != nil {
		t.Fatal(err)
	}
	c, err := client.New(config, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func mustCreate(t *testing.T, c client.Client, objects ...client.Object) {
	t.Helper()
	for _, obj := range objects {
		if err := c.Create(t.Context(), obj); err != nil {
			t.Fatalf("create %T %s: %v", obj, obj.GetName(), err)
		}
	}
}

func eventually(t *testing.T, done func() bool) {
	t.Helper()
	if err := poll(10*time.Second, func(context.Context) (bool, error) { return done(), nil }); err != nil {
		t.Fatal(err)
	}
}

func meta(namespace, name string) metav1.ObjectMeta {
	return metav1.ObjectMeta{Namespace: namespace, Name: name}
}

func options() Options { return Options{CRDPaths: CRDPaths()[:1]} }

func TestStartUndoesWhatTheLastTestDid(t *testing.T) {
	var host string
	var leaked client.Client
	t.Run("first", func(t *testing.T) {
		config := Start(t, options())
		host = config.Host
		c := testClient(t, config)
		leaked = c
		held := &corev1.ConfigMap{ObjectMeta: meta("held", "held")}
		held.Finalizers = []string{"testenv.test/held"}
		mustCreate(t, c,
			&corev1.Namespace{ObjectMeta: meta("", "held")}, held,
			&corev1.Service{ObjectMeta: meta("held", "web"), Spec: corev1.ServiceSpec{ClusterIP: "10.0.0.77", Ports: []corev1.ServicePort{{Port: 80}}}},
			&corev1.Node{ObjectMeta: meta("", "host-1")},
			&corev1.ConfigMap{ObjectMeta: meta("kube-system", "extra")})
		var namespace corev1.Namespace
		if err := c.Get(t.Context(), client.ObjectKey{Name: "default"}, &namespace); err != nil {
			t.Fatal(err)
		}
		namespace.Labels["changed"] = "yes"
		if err := c.Update(t.Context(), &namespace); err != nil {
			t.Fatal(err)
		}
		for _, obj := range []client.Object{
			&corev1.Namespace{ObjectMeta: meta("", "held")}, held,
			&rbacv1.ClusterRole{ObjectMeta: meta("", "view")},
		} {
			if err := c.Delete(t.Context(), obj); err != nil {
				t.Fatal(err)
			}
		}
	})
	if err := leaked.Create(t.Context(), &corev1.ConfigMap{ObjectMeta: meta("default", "late")}); !errors.Is(err, errTestEnded) {
		t.Fatalf("a client of an ended test still writes: %v", err)
	}
	t.Run("second", func(t *testing.T) {
		config := Start(t, options())
		if config.Host != host {
			t.Fatal("the second test got another control plane")
		}
		c := testClient(t, config)
		var namespace corev1.Namespace
		if err := c.Get(t.Context(), client.ObjectKey{Name: "default"}, &namespace); err != nil {
			t.Fatal(err)
		}
		if namespace.Labels["changed"] != "" {
			t.Error("the label on the default namespace is still there")
		}
		if err := c.Get(t.Context(), client.ObjectKey{Name: "view"}, &rbacv1.ClusterRole{}); err != nil {
			t.Errorf("the deleted cluster role is not back: %v", err)
		}
		var configMaps corev1.ConfigMapList
		if err := c.List(t.Context(), &configMaps); err != nil {
			t.Fatal(err)
		}
		for _, item := range configMaps.Items {
			if item.Name == "held" || item.Name == "extra" || item.Name == "late" {
				t.Errorf("config map %s/%s is still there", item.Namespace, item.Name)
			}
		}
		mustCreate(t, c,
			&corev1.Namespace{ObjectMeta: meta("", "held")},
			&corev1.Service{ObjectMeta: meta("held", "web"), Spec: corev1.ServiceSpec{ClusterIP: "10.0.0.77", Ports: []corev1.ServicePort{{Port: 80}}}},
			&corev1.Node{ObjectMeta: meta("", "host-1")})
	})
}

func TestStartForgetsAccessRulesAndPolicies(t *testing.T) {
	review := &authorizationv1.SubjectAccessReview{Spec: authorizationv1.SubjectAccessReviewSpec{
		User: "alice", ResourceAttributes: &authorizationv1.ResourceAttributes{Namespace: "default", Verb: "get", Resource: "secrets"},
	}}
	allowed := func(t *testing.T, c client.Client) bool {
		answer := review.DeepCopy()
		if err := c.Create(t.Context(), answer); err != nil {
			t.Fatal(err)
		}
		return answer.Status.Allowed
	}
	denied := func(t *testing.T, c client.Client) bool {
		err := c.Create(t.Context(), &corev1.ConfigMap{ObjectMeta: meta("default", "probe")}, client.DryRunAll)
		if err != nil && !apierrors.IsInvalid(err) && !apierrors.IsForbidden(err) {
			t.Fatal(err)
		}
		return err != nil
	}
	for round := range 5 {
		t.Run(fmt.Sprint(round), func(t *testing.T) {
			c := testClient(t, Start(t, options()))
			if allowed(t, c) {
				t.Fatal("the access of the last test still counts")
			}
			if denied(t, c) {
				t.Fatal("the policy of the last test still counts")
			}
			fail := admissionv1.Fail
			mustCreate(t, c,
				&rbacv1.ClusterRoleBinding{
					ObjectMeta: meta("", "alice"),
					Subjects:   []rbacv1.Subject{{Kind: "User", APIGroup: rbacv1.GroupName, Name: "alice"}},
					RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "cluster-admin"},
				},
				&admissionv1.ValidatingAdmissionPolicy{ObjectMeta: meta("", "refuse"), Spec: admissionv1.ValidatingAdmissionPolicySpec{
					FailurePolicy: &fail,
					MatchConstraints: &admissionv1.MatchResources{ResourceRules: []admissionv1.NamedRuleWithOperations{{
						RuleWithOperations: admissionv1.RuleWithOperations{
							Operations: []admissionv1.OperationType{admissionv1.Create},
							Rule:       admissionv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"configmaps"}},
						},
					}}},
					Validations: []admissionv1.Validation{{Expression: "false"}},
				}},
				&admissionv1.ValidatingAdmissionPolicyBinding{ObjectMeta: meta("", "refuse"), Spec: admissionv1.ValidatingAdmissionPolicyBindingSpec{
					PolicyName: "refuse", ValidationActions: []admissionv1.ValidationAction{admissionv1.Deny},
				}})
			eventually(t, func() bool { return allowed(t, c) && denied(t, c) })
		})
	}
}

func TestStartKeepsPoliciesWithParametersWorking(t *testing.T) {
	for round := range 3 {
		t.Run(fmt.Sprint(round), func(t *testing.T) {
			c := testClient(t, Start(t, options()))
			policy, binding := refusal("limits", admissionv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"configmaps"}})
			policy.Spec.MatchConstraints.ResourceRules[0].ResourceNames = nil
			policy.Spec.ParamKind = &admissionv1.ParamKind{APIVersion: "v1", Kind: "ConfigMap"}
			policy.Spec.Validations = []admissionv1.Validation{{Expression: "object.metadata.name != params.data.refused"}}
			deny := admissionv1.DenyAction
			binding.Spec.ParamRef = &admissionv1.ParamRef{Name: "limits", Namespace: "default", ParameterNotFoundAction: &deny}
			refused := fmt.Sprintf("name-%d", round)
			mustCreate(t, c, &corev1.ConfigMap{ObjectMeta: meta("default", "limits"), Data: map[string]string{"refused": refused}}, policy, binding)
			eventually(t, func() bool {
				return c.Create(t.Context(), &corev1.ConfigMap{ObjectMeta: meta("default", refused)}, client.DryRunAll) != nil &&
					c.Create(t.Context(), &corev1.ConfigMap{ObjectMeta: meta("default", "other")}, client.DryRunAll) == nil
			})
		})
	}
}

func TestStartRemovesDefinitionsThatTheLastTestAdded(t *testing.T) {
	kind := schema.GroupVersionKind{Group: "testenv.test", Version: "v1", Kind: "Widget"}
	var host string
	for round := range 3 {
		t.Run(fmt.Sprint(round), func(t *testing.T) {
			config := Start(t, options())
			if round > 0 && config.Host != host {
				t.Fatal("an added definition cost a control plane")
			}
			host = config.Host
			c := testClient(t, config)
			field := []string{"first", "second", "third"}[round]
			preserve := apiextensionsv1.JSONSchemaProps{Type: "object", Properties: map[string]apiextensionsv1.JSONSchemaProps{field: {Type: "string"}}}
			mustCreate(t, c, &apiextensionsv1.CustomResourceDefinition{
				ObjectMeta: meta("", "widgets.testenv.test"),
				Spec: apiextensionsv1.CustomResourceDefinitionSpec{
					Group: kind.Group, Scope: apiextensionsv1.ClusterScoped,
					Names:    apiextensionsv1.CustomResourceDefinitionNames{Plural: "widgets", Singular: "widget", Kind: kind.Kind, ListKind: "WidgetList"},
					Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{Name: kind.Version, Served: true, Storage: true, Schema: &apiextensionsv1.CustomResourceValidation{OpenAPIV3Schema: &preserve}}},
				},
			})
			widget := &unstructured.Unstructured{Object: map[string]any{field: "kept"}}
			widget.SetGroupVersionKind(kind)
			widget.SetName("one")
			eventually(t, func() bool { return testClient(t, config).Create(t.Context(), widget.DeepCopy()) == nil })
			if err := testClient(t, config).Get(t.Context(), client.ObjectKey{Name: "one"}, widget); err != nil {
				t.Fatal(err)
			}
			if widget.Object[field] != "kept" {
				t.Fatalf("the definition of an earlier test is still in use: %v", widget.Object)
			}
		})
	}
}

func TestStartReplacesAControlPlaneItCannotUndo(t *testing.T) {
	changes := map[string]func(*testing.T, client.Client){
		"deleted definition": func(t *testing.T, c client.Client) {
			var crds apiextensionsv1.CustomResourceDefinitionList
			if err := c.List(t.Context(), &crds); err != nil {
				t.Fatal(err)
			}
			if err := c.Delete(t.Context(), &crds.Items[0]); err != nil {
				t.Fatal(err)
			}
		},
		"webhook": func(t *testing.T, c client.Client) {
			mustCreate(t, c, &admissionv1.ValidatingWebhookConfiguration{ObjectMeta: meta("", "hook")})
		},
		"API service": func(t *testing.T, c client.Client) {
			mustCreate(t, c, &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "apiregistration.k8s.io/v1", "kind": "APIService",
				"metadata": map[string]any{"name": "v1.left.test"},
				"spec": map[string]any{
					"group": "left.test", "version": "v1", "groupPriorityMinimum": int64(100), "versionPriority": int64(100),
					"service": map[string]any{"namespace": "default", "name": "missing"}, "insecureSkipTLSVerify": true,
				},
			}})
		},
	}
	for name, change := range changes {
		t.Run(name, func(t *testing.T) {
			var host string
			t.Run("change", func(t *testing.T) {
				config := Start(t, options())
				host = config.Host
				change(t, testClient(t, config))
			})
			t.Run("next", func(t *testing.T) {
				if Start(t, options()).Host == host {
					t.Fatal("the changed control plane is used again")
				}
			})
		})
	}
}

func TestStartSeparatesTestsThatRunTogether(t *testing.T) {
	first, second := Start(t, options()), Start(t, options())
	if first.Host == second.Host {
		t.Fatal("two users got one control plane")
	}
}

func TestStartNeedsMain(t *testing.T) {
	if _, err := newPool().acquire(options()); err == nil {
		t.Fatal("a package without testenv.Main would leave its control planes running")
	}
}
