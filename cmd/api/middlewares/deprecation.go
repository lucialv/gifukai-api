package middlewares

import (
	"fmt"
	"net/http"
	"time"
)

func Deprecated(successorPrefix string, sunset time.Time) func(http.Handler) http.Handler {
	sunsetHeader := sunset.UTC().Format(http.TimeFormat)
	warning := fmt.Sprintf(`299 - "unversioned routes are deprecated, use %s"`, successorPrefix)

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			h := w.Header()
			h.Set("Deprecation", "true")
			h.Set("Sunset", sunsetHeader)
			h.Set("Link", fmt.Sprintf(`<%s://%s%s%s>; rel="successor-version"`,
				requestScheme(r), r.Host, successorPrefix, r.URL.Path))
			h.Set("Warning", warning)
			next.ServeHTTP(w, r)
		})
	}
}

func requestScheme(r *http.Request) string {
	if proto := r.Header.Get("X-Forwarded-Proto"); proto != "" {
		return proto
	}
	if r.TLS != nil {
		return "https"
	}
	return "http"
}
