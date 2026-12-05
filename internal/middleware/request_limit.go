package middleware

import (
	"net/http"
	"strings"
)

const DefaultRequestBodyLimit int64 = 1 << 20

// RequestBodyLimit bounds non-upload request bodies before JSON/form binding.
// Upload endpoints keep their larger, format-specific limit in the handler.
func RequestBodyLimit(maxBytes int64, excludedPaths ...string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			for _, path := range excludedPaths {
				if r.URL.Path == path {
					next.ServeHTTP(w, r)
					return
				}
			}
			if maxBytes <= 0 || r.Body == nil || strings.EqualFold(r.Method, http.MethodGet) ||
				strings.EqualFold(r.Method, http.MethodHead) || strings.EqualFold(r.Method, http.MethodOptions) {
				next.ServeHTTP(w, r)
				return
			}
			if r.ContentLength > maxBytes {
				w.WriteHeader(http.StatusRequestEntityTooLarge)
				return
			}
			r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
			next.ServeHTTP(w, r)
		})
	}
}
