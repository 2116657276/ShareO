package main

import (
	"html/template"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestNewHTTPServerHasBoundedConnectionResources(t *testing.T) {
	srv := newHTTPServer("127.0.0.1:8080", http.NotFoundHandler())

	if srv.ReadHeaderTimeout != 5*time.Second {
		t.Fatalf("ReadHeaderTimeout = %s, want 5s", srv.ReadHeaderTimeout)
	}
	if srv.ReadTimeout != 2*time.Minute {
		t.Fatalf("ReadTimeout = %s, want 2m", srv.ReadTimeout)
	}
	if srv.WriteTimeout != 60*time.Second {
		t.Fatalf("WriteTimeout = %s, want 60s", srv.WriteTimeout)
	}
	if srv.IdleTimeout != 2*time.Minute {
		t.Fatalf("IdleTimeout = %s, want 2m", srv.IdleTimeout)
	}
	if srv.MaxHeaderBytes != 1<<20 {
		t.Fatalf("MaxHeaderBytes = %d, want 1MiB", srv.MaxHeaderBytes)
	}
}

func TestRunHealthcheckAndEmbeddedTemplates(t *testing.T) {
	okSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer okSrv.Close()
	if err := runHealthcheck(okSrv.URL); err != nil {
		t.Fatalf("runHealthcheck(200) = %v, want nil", err)
	}

	failSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer failSrv.Close()
	if err := runHealthcheck(failSrv.URL); err == nil {
		t.Fatal("runHealthcheck(503) = nil, want error")
	}

	funcs := template.FuncMap{
		"sub":       func(a, b int) int { return a - b },
		"add":       func(a, b int) int { return a + b },
		"iterate":   func(n int) []int { return make([]int, n) },
		"or":        func(a, b string) string { return a + b },
		"thumbURL":  func(v string) string { return v },
		"mediumURL": func(v string) string { return v },
	}
	tmpl, err := loadEmbeddedTemplates(funcs)
	if err != nil {
		t.Fatalf("loadEmbeddedTemplates: %v", err)
	}
	if tmpl.Lookup("feed.html") == nil || tmpl.Lookup("chat.html") == nil {
		t.Fatal("expected feed.html and chat.html in embedded templates")
	}
}
