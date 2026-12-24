package registry

import (
	"cmp"
	"context"
	"io"
	"net/http"
	"strings"
	"time"
)

// docker and crane show this to the person who pushes.
const retentionMessage = "the registry removes images by its retention rules now; push again"

// While a manifest is pushed and while retention removes, an entry in the
// bucket says so.
func pushScope(namespace string) string      { return namespace + "/manifests" }
func retentionScope(namespace string) string { return namespace + "/retention" }

// apart holds a manifest push while retention removes images of the Registry:
// Distribution removes every tag of a manifest that is deleted, also one that
// was pushed after the tags were read. It answers the request itself when it
// does not let it pass.
func (g *gate) apart(w http.ResponseWriter, r *http.Request, namespace string) (func(), bool) {
	if g.config.Guard == nil || r.Method != http.MethodPut || !manifestPath.MatchString(r.URL.Path) {
		return func() {}, true
	}
	ctx, cancel := context.WithTimeout(r.Context(), cmp.Or(g.config.RetentionWait, countDeadline))
	defer cancel()
	for pause := 100 * time.Millisecond; ; pause = min(2*pause, time.Second) {
		// Not of ctx: the entry is renewed as long as the push runs.
		busy, release, err := g.config.Guard(r.Context(), pushScope(namespace), retentionScope(namespace))
		if err != nil {
			unchecked(w, r, err, "look for a cleanup by retention")
			return nil, false
		}
		if !busy {
			return release, true
		}
		// A push that waits must not hold up retention.
		release()
		select {
		case <-ctx.Done():
			if !strings.EqualFold(r.Header.Get("Expect"), "100-continue") {
				_, _ = io.Copy(io.Discard, r.Body)
			}
			refuse(w, http.StatusTooManyRequests, "TOOMANYREQUESTS", retentionMessage)
			return nil, false
		case <-time.After(pause):
		}
	}
}
