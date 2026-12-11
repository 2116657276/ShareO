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

func TestClientIPBehindTrustedProxies(t *testing.T) {
	if err := SetTrustedProxies([]string{"127.0.0.1", "::1/128", "172.16.0.0/12"}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := SetTrustedProxies(nil); err != nil {
			t.Error(err)
		}
	})

	tests := []struct {
		name    string
		peer    string
		xff     []string
		xRealIP string
		want    string
	}{
		{
			name: "spoofed prefix",
			peer: "127.0.0.1:1234",
			xff:  []string{"1.1.1.1, 203.0.113.5"},
			want: "203.0.113.5",
		},
		{
			name: "multiple trusted hops across header lines",
			peer: "[::1]:1234",
			xff:  []string{"1.1.1.1, 2001:db8::5, 127.0.0.1", "172.16.0.2, ::ffff:172.16.0.3"},
			want: "2001:db8::5",
		},
		{
			name:    "missing XFF falls back to X-Real-IP",
			peer:    "127.0.0.1:1234",
			xRealIP: "203.0.113.6",
			want:    "203.0.113.6",
		},
		{
			name:    "no valid untrusted XFF falls back to X-Real-IP",
			peer:    "172.16.0.2:1234",
			xff:     []string{"unknown, 127.0.0.1"},
			xRealIP: "203.0.113.6",
			want:    "203.0.113.6",
		},
		{
			name:    "invalid forwarded IPs fall back to peer",
			peer:    "127.0.0.1:1234",
			xff:     []string{"unknown, 127.0.0.1"},
			xRealIP: "invalid",
			want:    "127.0.0.1",
		},
		{
			name:    "untrusted peer ignores headers",
			peer:    "192.0.2.10:1234",
			xff:     []string{"203.0.113.5"},
			xRealIP: "203.0.113.6",
			want:    "192.0.2.10",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/api/v1/test", nil)
			req.RemoteAddr = tc.peer
			for _, value := range tc.xff {
				req.Header.Add("X-Forwarded-For", value)
			}
			req.Header.Set("X-Real-IP", tc.xRealIP)
			if got := rateLimitIdentity(req); got != "ip:"+tc.want {
				t.Fatalf("rateLimitIdentity() = %q, want ip:%s", got, tc.want)
			}
		})
	}
}
