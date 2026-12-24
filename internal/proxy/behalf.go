package proxy

import (
	"context"
	"maps"
	"net/http"
	"net/url"
	"strings"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
)

// maxOnBehalfOfBytes keeps the User-Agent below the 1024 bytes that the API
// server records, whoever the actor is.
const maxOnBehalfOfBytes = 128

type userAgentKey struct{}

// WithUserAgent sets the User-Agent of every request that a client of
// AttributedConfig sends with ctx.
func WithUserAgent(ctx context.Context, agent string) context.Context {
	return context.WithValue(ctx, userAgentKey{}, agent)
}

// AttributedConfig is cfg for a client that acts for users with the service
// account of the proxy. The audit event of such a request names the service
// account, so only its User-Agent can name the user.
func AttributedConfig(cfg *rest.Config) *rest.Config {
	attributed := rest.CopyConfig(cfg)
	attributed.Wrap(func(next http.RoundTripper) http.RoundTripper {
		return roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if agent, found := r.Context().Value(userAgentKey{}).(string); found {
				r = r.Clone(r.Context())
				r.Header.Set("User-Agent", agent)
			}
			return next.RoundTrip(r)
		})
	})
	return attributed
}

// subresourceAgent names who the proxy acts for. The extras of an API token are
// those of the caller: an impersonated user has none of them.
func subresourceAgent(actor User, onBehalf []string) string {
	agent := proxyUserAgent + " actor=" + url.PathEscape(actor.Name)
	for _, value := range onBehalf {
		agent += " on-behalf-of=" + url.PathEscape(value)
	}
	for _, extra := range []struct{ field, key string }{{"api-token", iamv1.ExtraAPIToken}, {"token-user", iamv1.ExtraTokenUser}} {
		for _, value := range actor.Extra[extra.key] {
			agent += " " + extra.field + "=" + url.PathEscape(value)
		}
	}
	return agent
}

func hasImpersonationHeaders(headers http.Header) bool {
	for name := range headers {
		if strings.HasPrefix(strings.ToLower(name), "impersonate-") {
			return true
		}
	}
	return false
}

// impersonating is cfg with the impersonation headers of header, as the
// pass-through would send them.
func impersonating(cfg *rest.Config, header http.Header) *rest.Config {
	sent := http.Header{}
	for name, values := range header {
		if strings.HasPrefix(http.CanonicalHeaderKey(name), "Impersonate-") {
			sent[name] = values
		}
	}
	cfg.Wrap(func(next http.RoundTripper) http.RoundTripper {
		return roundTripFunc(func(r *http.Request) (*http.Response, error) {
			r = r.Clone(r.Context())
			maps.Copy(r.Header, sent)
			return next.RoundTrip(r)
		})
	})
	return cfg
}

// mayImpersonate asks for the verb impersonate of Kubernetes on everything that
// as names. A constrained impersonation covers only the requests that it names,
// and the API server never sees what the proxy does for the impersonated user.
func mayImpersonate(ctx context.Context, reviews kubernetes.Interface, as rest.ImpersonationConfig) (bool, error) {
	for _, right := range rightToImpersonate(as) {
		if allowed, err := reviewAccess(ctx, reviews, right); err != nil || !allowed {
			return false, err
		}
	}
	return true, nil
}

// onBehalfOf returns the customers that extra names, and false when it names
// none. The keys may be escaped as in a header.
func onBehalfOf(extra map[string][]string) ([]string, bool) {
	var values []string
	named := false
	for key, listed := range extra {
		if name, err := url.PathUnescape(key); err == nil && name == iamv1.ExtraOnBehalfOf {
			values, named = append(values, listed...), true
		}
	}
	return values, named
}

// acceptsOnBehalfOf says whether a request names at most one customer, with a
// name that the logs can take.
func acceptsOnBehalfOf(header http.Header) bool {
	values, named := onBehalfOf(impersonationOf(header).Extra)
	return !named || len(values) == 1 && values[0] != "" && len(values[0]) <= maxOnBehalfOfBytes
}
