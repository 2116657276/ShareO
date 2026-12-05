package middleware

import (
	"crypto/subtle"
	"net/http"
	"os"
	"strings"
)

// InternalTokenAuth validates the X-Internal-Token header for ai-service communication.
// Returns 503 if internal token is not configured, 401 if token doesn't match.
func InternalTokenAuth() func(http.Handler) http.Handler {
	token := strings.TrimSpace(os.Getenv("SHAREO_INTERNAL_TOKEN"))
	configured := token != "" && !isKnownUnsafeInternalToken(token)
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !configured {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			provided := r.Header.Get("X-Internal-Token")
			if subtle.ConstantTimeCompare([]byte(provided), []byte(token)) != 1 {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

func isKnownUnsafeInternalToken(token string) bool {
	switch token {
	case "shareo-local-internal", "replace-with-a-random-value":
		return true
	default:
		return false
	}
}
