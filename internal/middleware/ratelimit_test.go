package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestRateLimit_ConfigValidation(t *testing.T) {
	// Verify that the RateLimit factory function accepts reasonable parameters
	// without panicking.
	fn := RateLimit(10, 1*time.Minute)
	if fn == nil {
		t.Error("RateLimit should return a handler function, got nil")
	}
}

func TestRateLimit_DifferentConfigs(t *testing.T) {
	configs := []struct {
		maxRequests int
		window      time.Duration
	}{
		{10, 1 * time.Minute},
		{30, 1 * time.Minute},
		{20, 1 * time.Minute},
		{100, 1 * time.Hour},
		{1, 1 * time.Second},
	}

	for _, c := range configs {
		fn := RateLimit(c.maxRequests, c.window)
		if fn == nil {
			t.Errorf("RateLimit(%d, %v) returned nil", c.maxRequests, c.window)
		}
	}
}

func TestRateLimit_FailOpen(t *testing.T) {
	// When Redis is unavailable (RDB == nil), the middleware should
	// fail-open and allow the request to pass through.
	called := false
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		called = true
		w.WriteHeader(http.StatusNoContent)
	})
	handler := RateLimit(10, 1*time.Minute)(next)

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/test", nil)
	handler.ServeHTTP(w, req)

	// Since Redis is not initialized in tests, the middleware should
	// log the error and pass through (fail-open). The response should
	// not be a 429.
	if !called {
		t.Error("expected fail-open middleware to call the next handler")
	}
	if w.Code == http.StatusTooManyRequests {
		t.Error("expected fail-open (not 429) when Redis is unavailable")
	}
}

func TestRateLimit_HandlerNonNil(t *testing.T) {
	handler := RateLimit(10, 1*time.Minute)
	if handler == nil {
		t.Fatal("RateLimit returned nil handler")
	}

	// Verify the handler can be invoked without panic
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/test", nil)
	handler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})).ServeHTTP(w, req)
}

func TestRateLimitIdentityPrefersAuthenticatedUser(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/api/v1/test", nil)
	req.RemoteAddr = "192.0.2.10:1234"
	req = withIdentity(req, 42, "testuser", "user")

	if got := rateLimitIdentity(req); got != "user:42" {
		t.Fatalf("rateLimitIdentity() = %q, want user:42", got)
	}
}

func TestRateLimitIdentityUsesPeerIPForAnonymousRequest(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/api/v1/test", nil)
	req.RemoteAddr = "192.0.2.10:1234"

	if got := rateLimitIdentity(req); got != "ip:192.0.2.10" {
		t.Fatalf("rateLimitIdentity() = %q, want ip:192.0.2.10", got)
	}
}

func TestClientIPUsesRemoteAddr(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/api/v1/test", nil)
	req.RemoteAddr = "192.0.2.10:1234"
	req.Header.Set("X-Forwarded-For", "203.0.113.5")
	req.Header.Set("X-Real-IP", "203.0.113.6")

	if got := ClientIP(req); got != "192.0.2.10" {
		t.Fatalf("ClientIP() = %q, want direct peer 192.0.2.10", got)
	}
}
