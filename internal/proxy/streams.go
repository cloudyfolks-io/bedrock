package proxy

import (
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apiserver/pkg/endpoints/request"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// guardStreams ends what a caller opened at the API server when the right to it
// ends. The API server checks a request only when it starts.
//
// An exec, an attach, a port forward, a followed log and a proxy to a workload
// are reviewed while they are open. A watch is not: thousands can be open, so it
// ends after defaultWatchTimeout and the API server authorizes the next one.
func guardStreams(u *Upstream, privileged client.Client, identities *identityCache, next http.Handler) http.Handler {
	requests := &request.RequestInfoFactory{APIPrefixes: sets.NewString("api", "apis"), GrouplessAPIPrefixes: sets.NewString("api")}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		caller, found := CallerFrom(r.Context())
		info, err := requests.NewRequestInfo(r)
		if !found || caller.Token == "" || err != nil || !info.IsResourceRequest {
			next.ServeHTTP(w, r)
			return
		}
		if info.Verb == "watch" {
			next.ServeHTTP(w, boundedWatch(r))
			return
		}
		upgrade := r.Header.Get("Upgrade") != ""
		if !upgrade && info.Verb != "proxy" && info.Subresource != "log" && info.Subresource != "proxy" {
			next.ServeHTTP(w, r)
			return
		}
		config := u.RESTConfig(caller.Token)
		reviews, err := kubernetes.NewForConfig(config)
		if err != nil {
			upstreamFailure(w, r, "build the review client", err)
			return
		}
		user, err := identities.userOf(r.Context(), reviews, caller)
		if apierrors.IsUnauthorized(err) {
			// The API server refuses the request itself.
			next.ServeHTTP(w, r)
			return
		}
		if err != nil {
			upstreamFailure(w, r, "review the identity", err)
			return
		}
		noteUser(r.Context(), user.Name)
		attributes := []authorizationv1.ResourceAttributes{{
			Namespace: info.Namespace, Verb: info.Verb, Group: info.APIGroup, Version: info.APIVersion,
			Resource: info.Resource, Subresource: info.Subresource, Name: info.Name,
		}}
		// The API server asks for create too when a WebSocket, which is a GET,
		// opens one of these.
		if upgrade && info.Verb == "get" && info.APIGroup == "" && info.Resource == "pods" && slices.Contains([]string{"exec", "attach", "portforward"}, info.Subresource) {
			create := attributes[0]
			create.Verb = "create"
			attributes = append(attributes, create)
		}
		// The panel pass-through drops the impersonation headers.
		var as rest.ImpersonationConfig
		if caller.Principal == nil {
			as = impersonationOf(r.Header)
		}
		check := accessLeft(privileged, reviews, caller.Token, user, attributes...)
		if as.UserName != "" {
			check, err = impersonatedAccessLeft(privileged, config, caller.Token, user, as, attributes)
			if err != nil {
				upstreamFailure(w, r, "build the review client", err)
				return
			}
		}
		w, r, stop := guard(w, r, check, []any{"user", user.Name, "path", r.URL.Path})
		defer stop()
		next.ServeHTTP(w, r)
	})
}

// boundedWatch asks the API server to end the watch of r in time.
func boundedWatch(r *http.Request) *http.Request {
	limit := int64(defaultWatchTimeout / time.Second)
	query := r.URL.Query()
	if asked, err := strconv.ParseInt(query.Get("timeoutSeconds"), 10, 64); err == nil && asked > 0 && asked <= limit {
		return r
	}
	query.Set("timeoutSeconds", strconv.FormatInt(limit, 10))
	bounded := r.Clone(r.Context())
	bounded.URL.RawQuery = query.Encode()
	return bounded
}

func impersonationOf(header http.Header) rest.ImpersonationConfig {
	as := rest.ImpersonationConfig{UserName: header.Get("Impersonate-User"), UID: header.Get("Impersonate-Uid"), Groups: header.Values("Impersonate-Group")}
	for name, values := range header {
		if key, found := strings.CutPrefix(name, "Impersonate-Extra-"); found {
			if as.Extra == nil {
				as.Extra = map[string][]string{}
			}
			as.Extra[strings.ToLower(key)] = values
		}
	}
	return as
}
