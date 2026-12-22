package proxy

import (
	"container/list"
	"context"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"sync"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/client"

	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/authn/httpjson"
	"github.com/cloudyfolks-io/bedrock/internal/authn/secret"
	"github.com/cloudyfolks-io/bedrock/internal/tenancy"
)

const (
	maxChecks      = 100
	maxCheckString = 253
	reviewParallel = 8
	projectPage    = 500
	reviewCacheTTL = 30 * time.Second
	reviewCacheMax = 20000
)

var allowedVerbs = []string{"get", "list", "watch", "create", "update", "patch", "delete", "deletecollection"}

type accessCheck struct {
	Verb        string `json:"verb"`
	Group       string `json:"group"`
	Resource    string `json:"resource"`
	Subresource string `json:"subresource"`
	Namespace   string `json:"namespace"`
	Name        string `json:"name"`
}

type authzRequest struct {
	Checks []accessCheck `json:"checks"`
}

type accessResult struct {
	Allowed bool   `json:"allowed"`
	Reason  string `json:"reason,omitempty"`
}

type projectView struct {
	Name        string `json:"name"`
	DisplayName string `json:"displayName"`
	Tenant      string `json:"tenant"`
	Namespace   string `json:"namespace"`
}

func AuthzHandler(u *Upstream) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		caller, found := CallerFrom(r.Context())
		if !found || r.Method != http.MethodPost {
			httpjson.WriteError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		request, err := httpjson.Decode[authzRequest](w, r)
		if err != nil || !validChecks(request.Checks) {
			httpjson.WriteError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		reviews, err := kubernetes.NewForConfig(u.RESTConfig(caller.Token))
		if err != nil {
			upstreamFailure(w, r, "build the review client", err)
			return
		}
		results, err := reviewAll(r.Context(), reviews, attributesOf(request.Checks))
		if err != nil {
			upstreamFailure(w, r, "review the access checks", err)
			return
		}
		httpjson.Write(w, http.StatusOK, map[string]any{"results": results})
	})
}

func ProjectsHandler(u *Upstream, privileged client.Reader) http.Handler {
	cache := newReviewCache(time.Now)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		caller, found := CallerFrom(r.Context())
		if !found || r.Method != http.MethodGet {
			httpjson.WriteError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		reviews, err := kubernetes.NewForConfig(u.RESTConfig(caller.Token))
		if err != nil {
			upstreamFailure(w, r, "build the review client", err)
			return
		}
		projects, err := listAllProjects(r.Context(), privileged)
		if err != nil {
			upstreamFailure(w, r, "list projects", err)
			return
		}
		visible, err := visibleProjects(r.Context(), cache.forToken(reviews, caller.Token), projects)
		if err != nil {
			upstreamFailure(w, r, "probe the projects", err)
			return
		}
		httpjson.Write(w, http.StatusOK, map[string]any{"projects": visible})
	})
}

func listAllProjects(ctx context.Context, reader client.Reader) ([]iamv1.Project, error) {
	var all []iamv1.Project
	options := []client.ListOption{client.Limit(projectPage)}
	for {
		var page iamv1.ProjectList
		if err := reader.List(ctx, &page, options...); err != nil {
			return nil, err
		}
		all = append(all, page.Items...)
		if page.Continue == "" {
			return all, nil
		}
		options = []client.ListOption{client.Limit(projectPage), client.Continue(page.Continue)}
	}
}

func visibleProjects(ctx context.Context, reviews reviewer, projects []iamv1.Project) ([]projectView, error) {
	projects = slices.Clone(projects)
	sort.Slice(projects, func(i, j int) bool { return projects[i].Name < projects[j].Name })
	listAll, err := reviews.all(ctx, []authorizationv1.ResourceAttributes{listProjectsAttributes()})
	if err != nil {
		return nil, err
	}
	if listAll[0].Allowed {
		return viewsOf(projects), nil
	}
	namespaced := make([]iamv1.Project, 0, len(projects))
	attributes := make([]authorizationv1.ResourceAttributes, 0, len(projects))
	for _, project := range projects {
		if namespace := projectListNamespace(project); namespace != "" {
			namespaced = append(namespaced, project)
			attributes = append(attributes, projectProbe(namespace))
		}
	}
	results, err := reviews.all(ctx, attributes)
	if err != nil {
		return nil, err
	}
	allowed := make([]iamv1.Project, 0, len(namespaced))
	for i, result := range results {
		if result.Allowed {
			allowed = append(allowed, namespaced[i])
		}
	}
	return viewsOf(allowed), nil
}

func viewsOf(projects []iamv1.Project) []projectView {
	views := make([]projectView, 0, len(projects))
	for _, project := range projects {
		views = append(views, projectView{
			Name:        project.Name,
			DisplayName: project.Spec.DisplayName,
			Tenant:      project.Spec.TenantRef,
			Namespace:   projectListNamespace(project),
		})
	}
	return views
}

func projectListNamespace(project iamv1.Project) string {
	condition := meta.FindStatusCondition(project.Status.Conditions, tenancy.ConditionNamespaceReady)
	if condition != nil && (condition.Reason == tenancy.ReasonNamespaceConflict || condition.Reason == tenancy.ReasonNamespaceTerminating) {
		return ""
	}
	return project.Status.Namespace
}

func listProjectsAttributes() authorizationv1.ResourceAttributes {
	return authorizationv1.ResourceAttributes{Verb: "list", Group: iamv1.GroupVersion.Group, Resource: "projects"}
}

func projectProbe(namespace string) authorizationv1.ResourceAttributes {
	return authorizationv1.ResourceAttributes{Verb: "list", Group: computev1.GroupVersion.Group, Resource: "virtualmachines", Namespace: namespace}
}

func validChecks(checks []accessCheck) bool {
	if len(checks) > maxChecks {
		return false
	}
	for _, check := range checks {
		if check.Resource == "" || !isOneOf(check.Verb, allowedVerbs...) {
			return false
		}
		for _, text := range []string{check.Verb, check.Group, check.Resource, check.Subresource, check.Namespace, check.Name} {
			if len(text) > maxCheckString {
				return false
			}
		}
	}
	return true
}

func attributesOf(checks []accessCheck) []authorizationv1.ResourceAttributes {
	attributes := make([]authorizationv1.ResourceAttributes, 0, len(checks))
	for _, check := range checks {
		attributes = append(attributes, authorizationv1.ResourceAttributes{
			Verb: check.Verb, Group: check.Group, Resource: check.Resource,
			Subresource: check.Subresource, Namespace: check.Namespace, Name: check.Name,
		})
	}
	return attributes
}

func reviewAll(ctx context.Context, reviews kubernetes.Interface, attributes []authorizationv1.ResourceAttributes) ([]accessResult, error) {
	results := make([]accessResult, len(attributes))
	slots := make(chan struct{}, reviewParallel)
	var wg sync.WaitGroup
	var mu sync.Mutex
	var firstErr error
	for i := range attributes {
		slots <- struct{}{}
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			defer func() { <-slots }()
			result, err := reviewOne(ctx, reviews, attributes[i])
			mu.Lock()
			defer mu.Unlock()
			if err != nil && firstErr == nil {
				firstErr = err
			}
			results[i] = result
		}(i)
	}
	wg.Wait()
	return results, firstErr
}

type reviewer interface {
	all(ctx context.Context, attributes []authorizationv1.ResourceAttributes) ([]accessResult, error)
}

type reviewEntry struct {
	key     string
	result  accessResult
	expires time.Time
}

type reviewCache struct {
	clock   func() time.Time
	max     int
	mu      sync.Mutex
	order   *list.List
	entries map[string]*list.Element
}

func newReviewCache(clock func() time.Time) *reviewCache {
	return newSizedReviewCache(clock, reviewCacheMax)
}

func newSizedReviewCache(clock func() time.Time, max int) *reviewCache {
	return &reviewCache{clock: clock, max: max, order: list.New(), entries: map[string]*list.Element{}}
}

type cachedReviewer struct {
	cache    *reviewCache
	reviews  kubernetes.Interface
	tokenKey string
}

func (c *reviewCache) forToken(reviews kubernetes.Interface, token string) cachedReviewer {
	return cachedReviewer{cache: c, reviews: reviews, tokenKey: secret.SHA256Hex(token)}
}

func (r cachedReviewer) all(ctx context.Context, attributes []authorizationv1.ResourceAttributes) ([]accessResult, error) {
	results := make([]accessResult, len(attributes))
	var missing []authorizationv1.ResourceAttributes
	var missingAt []int
	for i, attribute := range attributes {
		if cached, found := r.cache.get(r.key(attribute)); found {
			results[i] = cached
			continue
		}
		missing = append(missing, attribute)
		missingAt = append(missingAt, i)
	}
	fresh, err := reviewAll(ctx, r.reviews, missing)
	if err != nil {
		return nil, err
	}
	for j, result := range fresh {
		results[missingAt[j]] = result
		r.cache.put(r.key(missing[j]), result)
	}
	return results, nil
}

func (r cachedReviewer) key(attribute authorizationv1.ResourceAttributes) string {
	return fmt.Sprintf("%s|%v", r.tokenKey, attribute)
}

func (c *reviewCache) get(key string) (accessResult, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	element, found := c.entries[key]
	if !found {
		return accessResult{}, false
	}
	entry := element.Value.(reviewEntry)
	if !c.clock().Before(entry.expires) {
		c.order.Remove(element)
		delete(c.entries, key)
		return accessResult{}, false
	}
	c.order.MoveToFront(element)
	return entry.result, true
}

func (c *reviewCache) put(key string, result accessResult) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry := reviewEntry{key: key, result: result, expires: c.clock().Add(reviewCacheTTL)}
	if element, found := c.entries[key]; found {
		element.Value = entry
		c.order.MoveToFront(element)
		return
	}
	c.entries[key] = c.order.PushFront(entry)
	if c.order.Len() > c.max {
		oldest := c.order.Back()
		c.order.Remove(oldest)
		delete(c.entries, oldest.Value.(reviewEntry).key)
	}
}
