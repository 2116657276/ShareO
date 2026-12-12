package middleware

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/zhoujianlin/ShareO/internal/pkg/jwt"
)

func init() {
	jwt.Init("test-secret-for-middleware-tests", 72)
}

func TestAuthRequired_NoToken(t *testing.T) {
	// API path returns JSON 401
	handler := AuthRequired()(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/test", nil)
	handler.ServeHTTP(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Errorf("expected 401, got %d", w.Code)
	}
}

func TestAuthRequired_NoToken_WebRedirect(t *testing.T) {
	// Web path redirects to /login
	handler := AuthRequired()(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/test", nil)
	handler.ServeHTTP(w, req)

	if w.Code != http.StatusFound {
		t.Errorf("expected 302, got %d", w.Code)
	}
	if loc := w.Header().Get("Location"); loc != "/login" {
		t.Errorf("expected Location /login, got %s", loc)
	}
}

func TestAuthRequired_InvalidToken(t *testing.T) {
	// API path with invalid token returns JSON 401
	handler := AuthRequired()(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/test", nil)
	req.Header.Set("Authorization", "Bearer invalid-token")
	handler.ServeHTTP(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Errorf("expected 401, got %d", w.Code)
	}
}

func TestAuthRequired_InvalidToken_WebRedirect(t *testing.T) {
	for _, tc := range []struct {
		name   string
		env    string
		secure bool
	}{
		{name: "default"},
		{name: "true", env: "true", secure: true},
		{name: "one", env: "1", secure: true},
		{name: "false", env: "false"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("SHAREO_COOKIE_SECURE", tc.env)
			handler := AuthRequired()(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
			w := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/home", nil)
			req.AddCookie(&http.Cookie{Name: "token", Value: "invalid-token"})
			handler.ServeHTTP(w, req)

			if w.Code != http.StatusFound || w.Header().Get("Location") != "/login" {
				t.Fatalf("want 302 to /login, got %d to %q", w.Code, w.Header().Get("Location"))
			}
			cookies := w.Result().Cookies()
			if len(cookies) != 1 {
				t.Fatalf("got %d cookies, want 1", len(cookies))
			}
			cookie := cookies[0]
			if cookie.Name != "token" || cookie.Value != "" || cookie.Path != "/" || cookie.MaxAge != -1 {
				t.Fatalf("expected token deletion cookie, got %v", cookie)
			}
			if cookie.SameSite != http.SameSiteLaxMode || !cookie.HttpOnly || cookie.Secure != tc.secure {
				t.Errorf("cookie security = SameSite %v, HttpOnly %v, Secure %v; want Lax, true, %v",
					cookie.SameSite, cookie.HttpOnly, cookie.Secure, tc.secure)
			}
		})
	}
}

func TestAuthRequired_ValidToken(t *testing.T) {
	token, err := jwt.GenerateToken(1, "testuser", "user")
	if err != nil {
		t.Fatalf("failed to generate token: %v", err)
	}
	allowTestSession(t, token)

	handler := AuthRequired()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := UserID(r); got != 1 {
			t.Errorf("UserID = %d, want 1", got)
		}
		if got := Username(r); got != "testuser" {
			t.Errorf("Username = %q, want testuser", got)
		}
		if got := Role(r); got != "user" {
			t.Errorf("Role = %q, want user", got)
		}
	}))
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/test", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	handler.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
}

func TestAuthRequired_CookieToken(t *testing.T) {
	token, err := jwt.GenerateToken(2, "cookieuser", "user")
	if err != nil {
		t.Fatalf("failed to generate token: %v", err)
	}
	allowTestSession(t, token)

	handler := AuthRequired()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := UserID(r); got != 2 {
			t.Errorf("UserID = %d, want 2", got)
		}
	}))
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/test", nil)
	req.AddCookie(&http.Cookie{Name: "token", Value: token})
	handler.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("expected 200, got %d", w.Code)
	}
}

func TestAdminRequired_AsUser(t *testing.T) {
	handler := AdminRequired()(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	w := httptest.NewRecorder()
	req := withIdentity(httptest.NewRequest(http.MethodGet, "/api/v1/admin/test", nil), 1, "testuser", "user")
	handler.ServeHTTP(w, req)

	if w.Code != http.StatusForbidden {
		t.Errorf("expected 403, got %d", w.Code)
	}
}

func TestAdminRequired_AsUser_WebRedirect(t *testing.T) {
	// Web path with non-admin role redirects to /
	handler := AdminRequired()(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	w := httptest.NewRecorder()
	req := withIdentity(httptest.NewRequest(http.MethodGet, "/admin/", nil), 1, "testuser", "user")
	handler.ServeHTTP(w, req)

	if w.Code != http.StatusFound {
		t.Errorf("expected 302, got %d", w.Code)
	}
	if loc := w.Header().Get("Location"); loc != "/" {
		t.Errorf("expected Location /, got %s", loc)
	}
}

func TestAdminRequired_AsAdmin(t *testing.T) {
	handler := AdminRequired()(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	w := httptest.NewRecorder()
	req := withIdentity(httptest.NewRequest(http.MethodGet, "/admin/test", nil), 1, "admin", "admin")
	handler.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("expected 200, got %d", w.Code)
	}
}

func TestOptionalAuth_NoToken(t *testing.T) {
	handler := OptionalAuth()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := UserID(r); got != 0 {
			t.Errorf("UserID = %d, want 0", got)
		}
		if got := Username(r); got != "" {
			t.Errorf("Username = %q, want empty", got)
		}
		if got := Role(r); got != "" {
			t.Errorf("Role = %q, want empty", got)
		}
	}))
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/test", nil)
	handler.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("expected 200, got %d", w.Code)
	}
}

func TestOptionalAuth_WithToken(t *testing.T) {
	token, err := jwt.GenerateToken(3, "optuser", "user")
	if err != nil {
		t.Fatalf("failed to generate token: %v", err)
	}
	allowTestSession(t, token)

	handler := OptionalAuth()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := UserID(r); got != 3 {
			t.Errorf("UserID = %d, want 3", got)
		}
	}))
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/test", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	handler.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("expected 200, got %d", w.Code)
	}
}

func TestOptionalAuth_RevokedSessionFallsBackToAnonymous(t *testing.T) {
	token, err := jwt.GenerateToken(31, "revokedopt", "user", 1)
	if err != nil {
		t.Fatalf("failed to generate token: %v", err)
	}
	previousTokenLookup := loginTokenLookup
	previousVersionLookup := sessionVersionLookup
	loginTokenLookup = func(context.Context, int64) (string, error) { return token, nil }
	sessionVersionLookup = func(context.Context, int64) (int64, error) { return 2, nil }
	t.Cleanup(func() {
		loginTokenLookup = previousTokenLookup
		sessionVersionLookup = previousVersionLookup
	})

	handler := OptionalAuth()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := UserID(r); got != 0 {
			t.Errorf("UserID = %d, want 0", got)
		}
		if got := Username(r); got != "" {
			t.Errorf("Username = %q, want empty", got)
		}
		if got := Role(r); got != "" {
			t.Errorf("Role = %q, want empty", got)
		}
	}))
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/test", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	handler.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
}

func TestRedirectIfAuth_LoggedIn(t *testing.T) {
	token, err := jwt.GenerateToken(4, "redirectuser", "user")
	if err != nil {
		t.Fatalf("failed to generate token: %v", err)
	}
	allowTestSession(t, token)

	handler := RedirectIfAuth()(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/login", nil)
	req.AddCookie(&http.Cookie{Name: "token", Value: token})
	handler.ServeHTTP(w, req)

	if w.Code != http.StatusFound {
		t.Errorf("expected 302 redirect, got %d", w.Code)
	}
}

func TestRedirectIfAuth_RevokedSessionDoesNotRedirect(t *testing.T) {
	token, err := jwt.GenerateToken(41, "revokedredirect", "user", 1)
	if err != nil {
		t.Fatalf("failed to generate token: %v", err)
	}
	previousTokenLookup := loginTokenLookup
	previousVersionLookup := sessionVersionLookup
	loginTokenLookup = func(context.Context, int64) (string, error) { return "", nil }
	sessionVersionLookup = func(context.Context, int64) (int64, error) { return 1, nil }
	t.Cleanup(func() {
		loginTokenLookup = previousTokenLookup
		sessionVersionLookup = previousVersionLookup
	})

	handler := RedirectIfAuth()(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/login", nil)
	req.AddCookie(&http.Cookie{Name: "token", Value: token})
	handler.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 login page for revoked cookie, got %d", w.Code)
	}
}

func TestRedirectIfAuth_NotLoggedIn(t *testing.T) {
	handler := RedirectIfAuth()(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/login", nil)
	handler.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("expected 200, got %d", w.Code)
	}
}

func TestJWT_RoundTrip(t *testing.T) {
	token, err := jwt.GenerateToken(100, "roundtrip", "admin")
	if err != nil {
		t.Fatalf("generate: %v", err)
	}

	claims, err := jwt.ParseToken(token)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}

	if claims.UserID != 100 {
		t.Errorf("UserID = %d, want 100", claims.UserID)
	}
	if claims.Username != "roundtrip" {
		t.Errorf("Username = %s, want roundtrip", claims.Username)
	}
	if claims.Role != "admin" {
		t.Errorf("Role = %s, want admin", claims.Role)
	}
}

func TestJWT_Expired(t *testing.T) {
	// Temporarily set short expiry
	oldDuration := time.Duration(72) * time.Hour
	jwt.Init("expiry-test-secret", -1) // force expired
	defer func() { jwt.Init("test-secret-for-middleware-tests", 72) }()
	_ = oldDuration

	token, err := jwt.GenerateToken(1, "expired", "user")
	if err != nil {
		t.Fatalf("generate: %v", err)
	}

	_, err = jwt.ParseToken(token)
	if err == nil {
		t.Error("expected error for expired token, got nil")
	}
}
