package testenv

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apiextensionsclient "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/metadata"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/util/flowcontrol"
)

const crdRegistry = registry + "apiextensions.k8s.io/customresourcedefinitions/"

// The API server writes these on its own schedule, so they say nothing about the test.
var serverOwned = []string{
	registry + "apiregistration.k8s.io/",
	registry + "configmaps/kube-system/kube-apiserver-legacy-service-account-token-tracking",
	registry + "endpointslices/default/kubernetes",
	registry + "events/default/kubernetes.",
	registry + "flowschemas/",
	registry + "leases/kube-system/apiserver-",
	registry + "masterleases/",
	registry + "peerserverleases/",
	registry + "prioritylevelconfigurations/",
	registry + "servicecidrs/kubernetes",
	registry + "services/endpoints/default/kubernetes",
}

// The API server writes these after it reports that it is healthy.
var startupKeys = []string{
	registry + "configmaps/kube-system/extension-apiserver-authentication",
	registry + "namespaces/default",
	registry + "namespaces/kube-node-lease",
	registry + "namespaces/kube-public",
	registry + "namespaces/kube-system",
	registry + "services/specs/default/kubernetes",
}

var (
	accessRules = []string{
		registry + "clusterrolebindings/", registry + "clusterroles/",
		registry + "rolebindings/", registry + "roles/",
	}
	admissionPolicies = []string{
		registry + "validatingadmissionpolicies/", registry + "validatingadmissionpolicybindings/",
	}
	// The API server caches what these did, and nothing tells when it has forgotten them.
	irreversible = []string{
		registry + "mutatingadmissionpolicies/", registry + "mutatingadmissionpolicybindings/",
		registry + "mutatingwebhookconfigurations/", registry + "validatingwebhookconfigurations/",
	}
)

// The API server starts the informer of a built-in kind only once, and stops it when no policy takes that
// kind as its parameter any more. One policy per kind that never matches keeps the informer running.
var keptParamKinds = []admissionv1.ParamKind{{APIVersion: "v1", Kind: "ConfigMap"}, {APIVersion: "v1", Kind: "Node"}}

func hasAnyPrefix(key string, prefixes []string) bool {
	for _, prefix := range prefixes {
		if strings.HasPrefix(key, prefix) {
			return true
		}
	}
	return false
}

func (p *plane) remember() error {
	if err := p.keepParamKinds(); err != nil {
		return err
	}
	var known map[string]record
	err := poll(30*time.Second, func(context.Context) (bool, error) {
		records, err := p.store.records(false)
		if err != nil {
			return false, err
		}
		for _, key := range startupKeys {
			if _, ok := records[key]; !ok {
				return false, nil
			}
		}
		settled := maps.EqualFunc(known, records, func(a, b record) bool { return a.revision == b.revision })
		known = records
		return settled, nil
	})
	if err != nil {
		return err
	}
	p.baseline = known
	p.crds, err = p.crdVersions()
	return err
}

func (p *plane) keepParamKinds() error {
	c, err := kubernetes.NewForConfig(p.adminConfig())
	if err != nil {
		return err
	}
	for _, kind := range keptParamKinds {
		name := "testenv-keeps-" + strings.ToLower(kind.Kind)
		policy, binding := refusal(name, admissionv1.Rule{APIGroups: []string{"testenv"}, APIVersions: []string{"v1"}, Resources: []string{"none"}})
		allow := admissionv1.AllowAction
		policy.Spec.ParamKind = &kind
		binding.Spec.ParamRef = &admissionv1.ParamRef{Name: name, ParameterNotFoundAction: &allow}
		if kind.Kind == "ConfigMap" {
			binding.Spec.ParamRef.Namespace = metav1.NamespaceDefault
		}
		if err := createPolicy(c, policy, binding); err != nil {
			return err
		}
	}
	return nil
}

// builtInParamKind returns the kind of a parameter whose informer would not start again.
func (p *plane) builtInParamKind() (string, error) {
	c, err := kubernetes.NewForConfig(p.adminConfig())
	if err != nil {
		return "", err
	}
	policies, err := c.AdmissionregistrationV1().ValidatingAdmissionPolicies().List(context.Background(), metav1.ListOptions{})
	if err != nil {
		return "", err
	}
	for _, policy := range policies.Items {
		kind := policy.Spec.ParamKind
		if kind == nil || slices.Contains(keptParamKinds, *kind) {
			continue
		}
		group, _, grouped := strings.Cut(kind.APIVersion, "/")
		if !grouped || !strings.Contains(group, ".") || strings.HasSuffix(group, ".k8s.io") {
			return kind.APIVersion + " " + kind.Kind, nil
		}
	}
	return "", nil
}

// crdVersions returns what changes when a definition gets another spec, is deleted or is created again.
func (p *plane) crdVersions() (map[string]string, error) {
	c, err := metadata.NewForConfig(p.adminConfig())
	if err != nil {
		return nil, err
	}
	resource := schema.GroupVersionResource{Group: "apiextensions.k8s.io", Version: "v1", Resource: "customresourcedefinitions"}
	list, err := c.Resource(resource).List(context.Background(), metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	versions := make(map[string]string, len(list.Items))
	for _, crd := range list.Items {
		versions[crd.Name] = fmt.Sprint(crd.UID, crd.Generation, crd.DeletionTimestamp != nil)
	}
	return versions, nil
}

func (p *plane) adminConfig() *rest.Config {
	config := rest.CopyConfig(p.config)
	config.RateLimiter = flowcontrol.NewFakeAlwaysRateLimiter()
	return config
}

// reset undoes everything that the last test changed. After an error the control plane must not be used again.
func (p *plane) reset(seen traces) error {
	if seen.lasting != "" {
		return fmt.Errorf("the test did %s", seen.lasting)
	}
	records, err := p.store.records(true)
	if err != nil {
		return err
	}
	var undo []operation
	var added []string
	var crdsTouched bool
	accessTouched, policiesTouched := seen.access, seen.policies
	note := func(key string) error {
		if hasAnyPrefix(key, irreversible) {
			return fmt.Errorf("the test changed %s", key)
		}
		accessTouched = accessTouched || hasAnyPrefix(key, accessRules)
		policiesTouched = policiesTouched || hasAnyPrefix(key, admissionPolicies)
		return nil
	}
	for key, current := range records {
		before, known := p.baseline[key]
		if hasAnyPrefix(key, serverOwned) || known && before.revision == current.revision {
			continue
		}
		if name, isCRD := strings.CutPrefix(key, crdRegistry); isCRD && known {
			// Its spec is checked below. The rest, such as labels, can be put back.
			crdsTouched = true
		} else if isCRD {
			added = append(added, name)
		}
		if err := note(key); err != nil {
			return err
		}
		if known {
			undo = append(undo, putKey(key, before.value))
		} else {
			undo = append(undo, deleteKey(key))
		}
	}
	for key, before := range p.baseline {
		if _, ok := records[key]; ok || hasAnyPrefix(key, serverOwned) {
			continue
		}
		if strings.HasPrefix(key, crdRegistry) {
			return fmt.Errorf("the test deleted %s", key)
		}
		if err := note(key); err != nil {
			return err
		}
		undo = append(undo, putKey(key, before.value))
	}
	if crdsTouched {
		versions, err := p.crdVersions()
		if err != nil {
			return err
		}
		for name, version := range p.crds {
			if versions[name] != version {
				return fmt.Errorf("the test changed the custom resource definition %s", name)
			}
		}
	}
	if policiesTouched {
		kind, err := p.builtInParamKind()
		if err != nil {
			return err
		}
		if kind != "" {
			return fmt.Errorf("the test used a policy with the parameter kind %s", kind)
		}
	}
	served, err := p.servedPaths(added)
	if err != nil {
		return err
	}
	restored, err := p.store.apply(undo)
	if err != nil {
		return err
	}
	if err := p.settleDefinitions(served); err != nil {
		return fmt.Errorf("wait for the removed definitions: %w", err)
	}
	if accessTouched {
		if err := p.settleAccess(); err != nil {
			return fmt.Errorf("wait for the access rules: %w", err)
		}
	}
	if policiesTouched {
		if err := p.settlePolicies(); err != nil {
			return fmt.Errorf("wait for the admission policies: %w", err)
		}
	}
	records, err = p.store.records(true)
	if err != nil {
		return err
	}
	return p.takeOver(records, restored)
}

// takeOver makes the revisions of the restored objects the new baseline. Any other difference is a late change.
func (p *plane) takeOver(records map[string]record, restored map[string]int64) error {
	for key := range records {
		if _, known := p.baseline[key]; !known && !hasAnyPrefix(key, serverOwned) {
			return fmt.Errorf("%s appeared after the reset", key)
		}
	}
	for key, before := range p.baseline {
		if hasAnyPrefix(key, serverOwned) {
			continue
		}
		if revision, ok := restored[key]; ok {
			before.revision = revision
		}
		if records[key].revision != before.revision {
			return fmt.Errorf("%s changed after the reset", key)
		}
		p.baseline[key] = before
	}
	return nil
}

func poll(limit time.Duration, done wait.ConditionWithContextFunc) error {
	return wait.PollUntilContextTimeout(context.Background(), 20*time.Millisecond, limit, true, done)
}

func (p *plane) servedPaths(crds []string) ([]string, error) {
	if len(crds) == 0 {
		return nil, nil
	}
	c, err := apiextensionsclient.NewForConfig(p.adminConfig())
	if err != nil {
		return nil, err
	}
	var paths []string
	for _, name := range crds {
		crd, err := c.ApiextensionsV1().CustomResourceDefinitions().Get(context.Background(), name, metav1.GetOptions{})
		if err != nil {
			return nil, err
		}
		for _, version := range crd.Spec.Versions {
			if version.Served {
				paths = append(paths, "/apis/"+crd.Spec.Group+"/"+version.Name+"/"+crd.Spec.Names.Plural)
			}
		}
	}
	return paths, nil
}

// settleDefinitions returns when the API server no longer serves the kinds that the test added.
func (p *plane) settleDefinitions(paths []string) error {
	if len(paths) == 0 {
		return nil
	}
	c, err := kubernetes.NewForConfig(p.adminConfig())
	if err != nil {
		return err
	}
	for _, path := range paths {
		err := poll(10*time.Second, func(ctx context.Context) (bool, error) {
			err := c.RESTClient().Get().AbsPath(path).Do(ctx).Error()
			return apierrors.IsNotFound(err), nil
		})
		if err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
	}
	return nil
}

// settleAccess returns when the authorizer has seen the undone rules. It reads every kind of rule in order,
// so it has seen them once it knows a newer rule of each kind.
func (p *plane) settleAccess() error {
	ctx := context.Background()
	c, err := kubernetes.NewForConfig(p.adminConfig())
	if err != nil {
		return err
	}
	p.sentinels++
	name := fmt.Sprintf("testenv-%d", p.sentinels)
	meta := metav1.ObjectMeta{Name: name}
	subjects := []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: name}}
	rule := func(resource string) []rbacv1.PolicyRule {
		return []rbacv1.PolicyRule{{Verbs: []string{"get"}, APIGroups: []string{"testenv"}, Resources: []string{resource}}}
	}
	ref := func(kind string) rbacv1.RoleRef {
		return rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: kind, Name: name}
	}
	rbac, options := c.RbacV1(), metav1.CreateOptions{}
	_, err = rbac.ClusterRoles().Create(ctx, &rbacv1.ClusterRole{ObjectMeta: meta, Rules: rule("cluster")}, options)
	if err == nil {
		_, err = rbac.ClusterRoleBindings().Create(ctx, &rbacv1.ClusterRoleBinding{ObjectMeta: meta, Subjects: subjects, RoleRef: ref("ClusterRole")}, options)
	}
	if err == nil {
		_, err = rbac.Roles(metav1.NamespaceDefault).Create(ctx, &rbacv1.Role{ObjectMeta: meta, Rules: rule("namespace")}, options)
	}
	if err == nil {
		_, err = rbac.RoleBindings(metav1.NamespaceDefault).Create(ctx, &rbacv1.RoleBinding{ObjectMeta: meta, Subjects: subjects, RoleRef: ref("Role")}, options)
	}
	if err != nil {
		return err
	}
	for _, resource := range []string{"cluster", "namespace"} {
		review := &authorizationv1.SubjectAccessReview{Spec: authorizationv1.SubjectAccessReviewSpec{
			User:               name,
			ResourceAttributes: &authorizationv1.ResourceAttributes{Namespace: metav1.NamespaceDefault, Verb: "get", Group: "testenv", Resource: resource},
		}}
		err := poll(10*time.Second, func(ctx context.Context) (bool, error) {
			answer, err := c.AuthorizationV1().SubjectAccessReviews().Create(ctx, review, options)
			return err == nil && answer.Status.Allowed, err
		})
		if err != nil {
			return err
		}
	}
	return p.store.remove(
		registry+"clusterroles/"+name, registry+"clusterrolebindings/"+name,
		registry+"roles/default/"+name, registry+"rolebindings/default/"+name,
	)
}

func refusal(name string, rule admissionv1.Rule) (*admissionv1.ValidatingAdmissionPolicy, *admissionv1.ValidatingAdmissionPolicyBinding) {
	fail := admissionv1.Fail
	policy := &admissionv1.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: admissionv1.ValidatingAdmissionPolicySpec{
			FailurePolicy: &fail,
			MatchConstraints: &admissionv1.MatchResources{ResourceRules: []admissionv1.NamedRuleWithOperations{{
				ResourceNames:      []string{name},
				RuleWithOperations: admissionv1.RuleWithOperations{Operations: []admissionv1.OperationType{admissionv1.Create}, Rule: rule},
			}}},
			Validations: []admissionv1.Validation{{Expression: "false", Message: name}},
		},
	}
	binding := &admissionv1.ValidatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: admissionv1.ValidatingAdmissionPolicyBindingSpec{
			PolicyName: name, ValidationActions: []admissionv1.ValidationAction{admissionv1.Deny},
		},
	}
	return policy, binding
}

func createPolicy(c kubernetes.Interface, policy *admissionv1.ValidatingAdmissionPolicy, binding *admissionv1.ValidatingAdmissionPolicyBinding) error {
	admission := c.AdmissionregistrationV1()
	if _, err := admission.ValidatingAdmissionPolicies().Create(context.Background(), policy, metav1.CreateOptions{}); err != nil {
		return err
	}
	_, err := admission.ValidatingAdmissionPolicyBindings().Create(context.Background(), binding, metav1.CreateOptions{})
	return err
}

// settlePolicies returns when admission has dropped the undone policies, which it does up to a second later.
func (p *plane) settlePolicies() error {
	c, err := kubernetes.NewForConfig(p.adminConfig())
	if err != nil {
		return err
	}
	p.sentinels++
	name := fmt.Sprintf("testenv-%d", p.sentinels)
	policy, binding := refusal(name, admissionv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"configmaps"}})
	if err := createPolicy(c, policy, binding); err != nil {
		return err
	}
	probe := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name}}
	dryRun := metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}}
	err = poll(30*time.Second, func(ctx context.Context) (bool, error) {
		_, err := c.CoreV1().ConfigMaps(metav1.NamespaceDefault).Create(ctx, probe, dryRun)
		if apierrors.IsInvalid(err) || apierrors.IsForbidden(err) {
			// An undone policy can refuse the probe too, as long as admission still knows it.
			return strings.Contains(err.Error(), "'"+name+"'"), nil
		}
		return false, err
	})
	if err != nil {
		return err
	}
	return p.store.remove(registry+"validatingadmissionpolicies/"+name, registry+"validatingadmissionpolicybindings/"+name)
}
