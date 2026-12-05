package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestInternalTokenAuth(t *testing.T) {
	t.Setenv("SHAREO_INTERNAL_TOKEN", "test-internal-token")
	handler := InternalTokenAuth()(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))

	tests := []struct {
		name   string
		token  string
		status int
	}{
		{name: "missing", status: http.StatusUnauthorized},
		{name: "wrong", token: "wrong", status: http.StatusUnauthorized},
		{name: "valid", token: "test-internal-token", status: http.StatusNoContent},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/internal/test", nil)
			if tt.token != "" {
				req.Header.Set("X-Internal-Token", tt.token)
			}
			handler.ServeHTTP(recorder, req)
			if recorder.Code != tt.status {
				t.Fatalf("status=%d want=%d", recorder.Code, tt.status)
			}
		})
	}

}

func TestInternalTokenAuthRejectsKnownPlaceholder(t *testing.T) {
	for _, token := range []string{"shareo-local-internal", "replace-with-a-random-value"} {
		t.Run(token, func(t *testing.T) {
			t.Setenv("SHAREO_INTERNAL_TOKEN", token)
			handler := InternalTokenAuth()(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusNoContent)
			}))
			recorder := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/internal/test", nil)
			req.Header.Set("X-Internal-Token", token)
			handler.ServeHTTP(recorder, req)
			if recorder.Code != http.StatusServiceUnavailable {
				t.Fatalf("status=%d want=%d", recorder.Code, http.StatusServiceUnavailable)
			}
		})
	}
}
