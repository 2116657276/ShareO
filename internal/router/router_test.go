package router

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zhoujianlin/ShareO/internal/middleware"
)

func TestRemovedFeatureRoutesReturnNotFound(t *testing.T) {
	oldWorkingDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	repoRoot := filepath.Clean(filepath.Join(oldWorkingDir, "../.."))
	if err := os.Chdir(repoRoot); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldWorkingDir) })

	engine := SetupRouter()
	tests := []struct {
		method string
		path   string
	}{
		{http.MethodPost, "/api/v1/posts/1/favorite"},
		{http.MethodGet, "/api/v1/users/1/favorites"},
		{http.MethodPost, "/api/v1/posts/1/repost"},
		{http.MethodPost, "/api/v1/conversations/1/members"},
		{http.MethodDelete, "/api/v1/conversations/1/members/me"},
		{http.MethodDelete, "/api/v1/conversations/1"},
		{http.MethodGet, "/topic/1"},
	}
	for _, tt := range tests {
		t.Run(tt.method+" "+tt.path, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			engine.ServeHTTP(recorder, httptest.NewRequest(tt.method, tt.path, nil))
			if recorder.Code != http.StatusNotFound {
				t.Fatalf("status = %d, want 404", recorder.Code)
			}
		})
	}
}

func TestFavoriteRoutesRequireAuthentication(t *testing.T) {
	engine := SetupRouter()
	for _, request := range []struct {
		method string
		path   string
	}{
		{http.MethodPut, "/api/v1/posts/1/favorite"},
		{http.MethodDelete, "/api/v1/posts/1/favorite"},
		{http.MethodGet, "/api/v1/favorites"},
	} {
		recorder := httptest.NewRecorder()
		engine.ServeHTTP(recorder, httptest.NewRequest(request.method, request.path, nil))
		if recorder.Code != http.StatusUnauthorized {
			t.Fatalf("%s %s status = %d, want %d", request.method, request.path, recorder.Code, http.StatusUnauthorized)
		}
	}
}

func TestFollowingPageRequiresAuthentication(t *testing.T) {
	engine := SetupRouter()
	recorder := httptest.NewRecorder()
	engine.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/following", nil))
	if recorder.Code != http.StatusFound {
		t.Fatalf("status = %d, want %d", recorder.Code, http.StatusFound)
	}
	if location := recorder.Header().Get("Location"); location != "/login" {
		t.Fatalf("location = %q, want /login", location)
	}
}

func TestFollowingFeedRequiresAuthentication(t *testing.T) {
	engine := SetupRouter()
	recorder := httptest.NewRecorder()
	engine.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/v1/feed/following?page=1&page_size=12", nil))
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want %d", recorder.Code, http.StatusUnauthorized)
	}
}

func TestSetupRouterDoesNotTrustForwardedClientIPByDefault(t *testing.T) {
	engine := SetupRouter()
	engine.Get("/__test/client-ip", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(middleware.ClientIP(r)))
	})

	req := httptest.NewRequest(http.MethodGet, "/__test/client-ip", nil)
	req.RemoteAddr = "192.0.2.10:1234"
	req.Header.Set("X-Forwarded-For", "198.51.100.20")
	recorder := httptest.NewRecorder()
	engine.ServeHTTP(recorder, req)

	if got := recorder.Body.String(); got != "192.0.2.10" {
		t.Fatalf("client IP = %q, want direct peer IP", got)
	}
}

func TestImageProxyBypassesNoCacheAndGzipForWebp(t *testing.T) {
	handler := dynamicResponse(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/webp")
		w.Header().Set("Cache-Control", "public, max-age=86400, immutable")
		w.Header().Set("Content-Length", "16")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("RIFF0000WEBPVP8 "))
	}))

	req := httptest.NewRequest(http.MethodGet, "/api/v1/images/posts/medium/2026/01/01/pic.webp", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if ce := rec.Header().Get("Content-Encoding"); ce != "" {
		t.Fatalf("Content-Encoding = %q, want empty (no gzip for .webp)", ce)
	}
	if pragma := rec.Header().Get("Pragma"); pragma != "" {
		t.Fatalf("Pragma = %q, want empty (no NoCache header)", pragma)
	}
	if expires := rec.Header().Get("Expires"); expires != "" {
		t.Fatalf("Expires = %q, want empty (no NoCache header)", expires)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "public, max-age=86400, immutable" {
		t.Fatalf("Cache-Control = %q, want immutable public cache", cc)
	}
	if cl := rec.Header().Get("Content-Length"); cl != "16" {
		t.Fatalf("Content-Length = %q, want 16", cl)
	}
}

func TestShouldLogAccessHandlesCaseInsensitiveEnvOverride(t *testing.T) {
	t.Setenv("SHAREO_DISABLE_ACCESS_LOG", "TRUE")
	if shouldLogAccess("debug") {
		t.Fatal("expected SHAREO_DISABLE_ACCESS_LOG=TRUE to disable access log")
	}
	t.Setenv("SHAREO_DISABLE_ACCESS_LOG", "false")
	if !shouldLogAccess("release") {
		t.Fatal("expected SHAREO_DISABLE_ACCESS_LOG=false to enable access log even in release mode")
	}
}

func TestDynamicResponseGzipThresholdAndPassthrough(t *testing.T) {
	// 1. Small (<1KB) JSON response should NOT be gzipped.
	smallH := dynamicResponse(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	req := httptest.NewRequest(http.MethodGet, "/api/v1/small", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	rec := httptest.NewRecorder()
	smallH.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("small status = %d, want 200", rec.Code)
	}
	if ce := rec.Header().Get("Content-Encoding"); ce != "" {
		t.Fatalf("small Content-Encoding = %q, want empty (<1KB skipped)", ce)
	}
	if rec.Body.String() != `{"ok":true}` {
		t.Fatalf("small body = %q", rec.Body.String())
	}

	// 2. Large (>=1KB) JSON response MUST be gzipped and decompress cleanly.
	payload := strings.Repeat(`{"hello":"world"},`, 100)
	largeH := dynamicResponse(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(payload))
	}))
	req2 := httptest.NewRequest(http.MethodGet, "/api/v1/large", nil)
	req2.Header.Set("Accept-Encoding", "gzip")
	rec2 := httptest.NewRecorder()
	largeH.ServeHTTP(rec2, req2)
	if rec2.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("large Content-Encoding = %q, want gzip", rec2.Header().Get("Content-Encoding"))
	}
	gr, err := gzip.NewReader(rec2.Body)
	if err != nil {
		t.Fatalf("gzip.NewReader: %v", err)
	}
	defer gr.Close()
	decoded, err := io.ReadAll(gr)
	if err != nil {
		t.Fatalf("read gzip: %v", err)
	}
	if string(decoded) != payload {
		t.Fatalf("decompressed mismatch: len=%d want %d", len(decoded), len(payload))
	}

	// 3. Pre-compressed response (Content-Encoding already set) must pass through untouched.
	preH := dynamicResponse(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Encoding", "gzip")
		_, _ = w.Write([]byte("raw-precompressed"))
	}))
	req3 := httptest.NewRequest(http.MethodGet, "/api/v1/pre", nil)
	req3.Header.Set("Accept-Encoding", "gzip")
	rec3 := httptest.NewRecorder()
	preH.ServeHTTP(rec3, req3)
	if rec3.Body.String() != "raw-precompressed" {
		t.Fatalf("precompressed body = %q, want raw-precompressed", rec3.Body.String())
	}

	// 4. Unset Content-Type with binary PNG payload (>=1KB) must NOT be gzipped.
	pngPayload := append([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}, bytes.Repeat([]byte{0x42}, 2048)...)
	binH := dynamicResponse(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(pngPayload)
	}))
	req4 := httptest.NewRequest(http.MethodGet, "/api/v1/bin", nil)
	req4.Header.Set("Accept-Encoding", "gzip")
	rec4 := httptest.NewRecorder()
	binH.ServeHTTP(rec4, req4)
	if ce := rec4.Header().Get("Content-Encoding"); ce != "" {
		t.Fatalf("binary response Content-Encoding = %q, want empty", ce)
	}
	if !bytes.Equal(rec4.Body.Bytes(), pngPayload) {
		t.Fatalf("binary payload corrupted: len=%d want %d", rec4.Body.Len(), len(pngPayload))
	}
}

func TestTrailingSlashRedirectAndEmbeddedStaticGzip(t *testing.T) {
	engine := SetupRouter()

	// Trailing slash on unmatched /healthz/ should 301 redirect via NotFound handler.
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz/", nil))
	if rec.Code != http.StatusMovedPermanently {
		t.Fatalf("trailing slash status = %d, want 301", rec.Code)
	}
	if loc := rec.Header().Get("Location"); loc != "/healthz" {
		t.Fatalf("Location = %q, want /healthz", loc)
	}

	// Embedded static CSS should serve pre-compressed gzip when client accepts gzip.
	req := httptest.NewRequest(http.MethodGet, "/static/css/style.css", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	recCSS := httptest.NewRecorder()
	engine.ServeHTTP(recCSS, req)
	if recCSS.Code != http.StatusOK {
		t.Fatalf("static css status = %d, want 200", recCSS.Code)
	}
	if ce := recCSS.Header().Get("Content-Encoding"); ce != "gzip" {
		t.Fatalf("static css Content-Encoding = %q, want gzip", ce)
	}
}
