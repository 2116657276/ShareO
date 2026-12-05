package middleware

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestRequestBodyLimitRejectsOversizedNonUploadRequest(t *testing.T) {
	handler := RequestBodyLimit(32, "/api/v1/upload")(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))

	recorder := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/posts", bytes.NewReader(bytes.Repeat([]byte("x"), 64)))
	handler.ServeHTTP(recorder, req)

	if recorder.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want %d", recorder.Code, http.StatusRequestEntityTooLarge)
	}
}

func TestRequestBodyLimitSkipsUploadEndpoint(t *testing.T) {
	handler := RequestBodyLimit(32, "/api/v1/upload")(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))

	recorder := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/upload", bytes.NewReader(bytes.Repeat([]byte("x"), 64)))
	handler.ServeHTTP(recorder, req)

	if recorder.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want upload endpoint to remain available", recorder.Code)
	}
}
