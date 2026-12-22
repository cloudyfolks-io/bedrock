package proxy

import (
	"context"
	"errors"
	"net/http"
	"time"
)

// whileSession cancels a request when its panel session ends. The API server
// and the subresource handlers check a caller only when a request starts, so
// a console, a terminal or a log stream would otherwise outlive the session.
func whileSession(sessions SessionSource, every time.Duration, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cookie, err := r.Cookie(CookieSession)
		if err != nil {
			next.ServeHTTP(w, r)
			return
		}
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		go func() {
			ticker := time.NewTicker(every)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					_, err := sessions.Resolve(ctx, cookie.Value)
					if errors.Is(err, ErrSessionEnded) || errors.Is(err, ErrUnauthenticated) {
						cancel()
						return
					}
				}
			}
		}()
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}
