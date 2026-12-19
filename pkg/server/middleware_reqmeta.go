package server

import (
	"net/http"

	"prohibitorum/pkg/audit"
	"prohibitorum/pkg/authn"
	"prohibitorum/pkg/configx"
	sessstore "prohibitorum/pkg/session"
)

// requestMetaMW stashes the resolved client IP + User-Agent into the request ctx so
// audit records auto-carry them (see audit.WithRequestMeta). Mounted for every route
// via router.Use, before LoadSession.
func requestMetaMW(ipOf func(*http.Request) string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx := audit.WithRequestMeta(r.Context(), ipOf(r), r.UserAgent())
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// browserKeyMW puts the request's browser cookie digest in the context, where
// the sign-in throttle reads it to pick the failure count of an account this
// browser has signed in to (PHB-245).
func browserKeyMW(cfg *configx.Config) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if key := sessstore.BrowserKeyFromRequest(cfg, r); key != "" {
				r = r.WithContext(authn.WithBrowserKey(r.Context(), key))
			}
			next.ServeHTTP(w, r)
		})
	}
}
