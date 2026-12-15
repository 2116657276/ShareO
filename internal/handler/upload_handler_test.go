package handler

import (
	"bytes"
	"context"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/minio/minio-go/v7"
	"github.com/zhoujianlin/ShareO/internal/pkg/upload"
)

func TestValidImageObjectName(t *testing.T) {
	tests := []struct {
		name  string
		value string
		valid bool
	}{
		{name: "post medium", value: "posts/medium/2026/08/12/image.jpg", valid: true},
		{name: "wrong prefix", value: "avatars/user.jpg", valid: false},
		{name: "traversal", value: "posts/../../secret", valid: false},
		{name: "query", value: "posts/medium/image.jpg?raw=1", valid: false},
		{name: "empty", value: "", valid: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := validImageObjectName(tt.value); got != tt.valid {
				t.Fatalf("validImageObjectName(%q) = %t, want %t", tt.value, got, tt.valid)
			}
		})
	}
}

func withWildcardParam(req *http.Request, wildcard string) *http.Request {
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("*", wildcard)
	return req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
}

func TestServeImageSetsHeadersAndSupports304(t *testing.T) {
	upload.ClearImageCaches()
	t.Cleanup(upload.ClearImageCaches)
	payload := "webp-binary-bytes"
	h := NewUploadHandler(nil)
	h.isApprovedImage = func(context.Context, string) (bool, error) { return true, nil }
	h.getImage = func(context.Context, string) (io.ReadCloser, minio.ObjectInfo, error) {
		return io.NopCloser(strings.NewReader(payload)), minio.ObjectInfo{
			ContentType: "image/webp",
			Size:        int64(len(payload)),
			ETag:        "abc123",
		}, nil
	}

	req := withWildcardParam(
		httptest.NewRequest(http.MethodGet, "/api/v1/images/posts/medium/2026/01/01/a.webp", nil),
		"posts/medium/2026/01/01/a.webp",
	)
	rec := httptest.NewRecorder()
	h.statImage = func(context.Context, string) (*minio.ObjectInfo, error) {
		return &minio.ObjectInfo{ETag: "abc123"}, nil
	}
	head := httptest.NewRecorder()
	headReq := req.Clone(req.Context())
	headReq.Method = http.MethodHead
	h.ServeImage(head, headReq)
	if head.Code != 200 {
		t.Fatalf("HEAD status %d", head.Code)
	}
	h.ServeImage(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if rec.Header().Get("Content-Type") != "image/webp" {
		t.Fatalf("Content-Type = %q", rec.Header().Get("Content-Type"))
	}
	if rec.Header().Get("Content-Length") != "17" {
		t.Fatalf("Content-Length = %q, want 17", rec.Header().Get("Content-Length"))
	}
	if rec.Header().Get("ETag") != `"abc123"` {
		t.Fatalf("ETag = %q, want %q", rec.Header().Get("ETag"), `"abc123"`)
	}
	if rec.Body.String() != payload {
		t.Fatalf("body = %q, want %q", rec.Body.String(), payload)
	}

	// If-None-Match -> 304 Not Modified without body.
	req304 := withWildcardParam(
		httptest.NewRequest(http.MethodGet, "/api/v1/images/posts/medium/2026/01/01/a.webp", nil),
		"posts/medium/2026/01/01/a.webp",
	)
	req304.Header.Set("If-None-Match", `"abc123"`)
	rec304 := httptest.NewRecorder()
	h.ServeImage(rec304, req304)
	for _, res := range []*httptest.ResponseRecorder{head, rec, rec304} {
		if got := res.Header().Get("Cache-Control"); got != "private, no-cache, must-revalidate" {
			t.Fatalf("status %d Cache-Control %q", res.Code, got)
		}
	}
	if rec304.Code != http.StatusNotModified {
		t.Fatalf("304 status = %d, want 304", rec304.Code)
	}
	if rec304.Body.Len() != 0 {
		t.Fatalf("304 body len = %d, want 0", rec304.Body.Len())
	}
}

func TestServeImageStorageErrors(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want int
	}{
		{"missing object", minio.ErrorResponse{Code: "NoSuchKey", StatusCode: 404}, http.StatusNotFound},
		{"disconnected", errors.New("connection reset by peer"), http.StatusServiceUnavailable},
		{"timeout", context.DeadlineExceeded, http.StatusServiceUnavailable},
		{"R2 unavailable", upload.ErrR2Unavailable, http.StatusServiceUnavailable},
	}

	for _, method := range []string{http.MethodGet, http.MethodHead} {
		for _, tc := range tests {
			t.Run(method+"/"+tc.name, func(t *testing.T) {
				const objectName = "posts/medium/2026/01/01/storage-errors.webp"
				h := &UploadHandler{
					isApprovedImage: func(context.Context, string) (bool, error) { return true, nil },
					statImage: func(context.Context, string) (*minio.ObjectInfo, error) {
						return nil, tc.err
					},
					getImage: func(context.Context, string) (io.ReadCloser, minio.ObjectInfo, error) {
						return nil, minio.ObjectInfo{}, tc.err
					},
				}
				req := withWildcardParam(httptest.NewRequest(method, "/api/v1/images/"+objectName, nil), objectName)
				rec := httptest.NewRecorder()
				h.ServeImage(rec, req)
				if rec.Code != tc.want {
					t.Fatalf("status = %d, want %d", rec.Code, tc.want)
				}
			})
		}
	}
}

type countingReader struct {
	reads atomic.Int32
}

func (r *countingReader) Read(p []byte) (int, error) {
	r.reads.Add(1)
	for i := range p {
		p[i] = 'x'
	}
	return len(p), nil
}

func (r *countingReader) Close() error { return nil }

type failingWriter struct {
	header http.Header
	status int
}

func (w *failingWriter) Header() http.Header        { return w.header }
func (w *failingWriter) WriteHeader(statusCode int) { w.status = statusCode }
func (w *failingWriter) Write([]byte) (int, error)  { return 0, errors.New("client disconnected") }

func TestServeImageStopsUpstreamReadOnDownstreamWriteError(t *testing.T) {
	reader := &countingReader{}
	h := NewUploadHandler(nil)
	h.isApprovedImage = func(context.Context, string) (bool, error) { return true, nil }
	h.getImage = func(context.Context, string) (io.ReadCloser, minio.ObjectInfo, error) {
		return reader, minio.ObjectInfo{ContentType: "image/jpeg", Size: 1024 * 1024, ETag: "e1"}, nil
	}

	req := withWildcardParam(
		httptest.NewRequest(http.MethodGet, "/api/v1/images/posts/medium/2026/01/01/a.jpg", nil),
		"posts/medium/2026/01/01/a.jpg",
	)
	fw := &failingWriter{header: make(http.Header)}
	h.ServeImage(fw, req)

	if reader.reads.Load() != 1 {
		t.Fatalf("upstream reads = %d, want 1 (must stop on first write error)", reader.reads.Load())
	}
}

type failingArtifactStore struct {
	enqueued []string
}

func (f *failingArtifactStore) Register(context.Context, int64, string, []string, time.Time) error {
	return errors.New("db unavailable")
}

func (f *failingArtifactStore) EnqueueCleanupKeys(_ context.Context, keys []string) error {
	f.enqueued = append(f.enqueued, keys...)
	return nil
}

func TestUploadImageAdmissionCancellationAndOrphanFallback(t *testing.T) {
	// 1. Full receiveSem with cancelled context returns 503 before FormFile.
	h := NewUploadHandler(nil)
	h.receiveSem = make(chan struct{}, 1)
	h.receiveSem <- struct{}{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/upload/image", nil).WithContext(ctx)
	rec := httptest.NewRecorder()
	h.UploadImage(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("cancelled admission status = %d, want 503", rec.Code)
	}

	// 2. Register failure uses independent cleanup ctx and enqueues keys if RemoveObjects fails.
	store := &failingArtifactStore{}
	h2 := NewUploadHandler(nil, store)
	var sawSeekable bool
	h2.processUpload = func(_ context.Context, r io.Reader, _ int64, _ string, _ string) (*upload.UploadResult, error) {
		_, sawSeekable = r.(io.ReadSeeker)
		return &upload.UploadResult{
			UploadID: "u1",
			Original: "/api/v1/images/posts/original/2026/01/01/u1.png",
			Medium:   "/api/v1/images/posts/medium/2026/01/01/u1.jpg",
			Thumb:    "/api/v1/images/posts/thumb/2026/01/01/u1.jpg",
		}, nil
	}
	var cleanupCtxAlive bool
	h2.removeObjects = func(c context.Context, _ []string) error {
		cleanupCtxAlive = c.Err() == nil
		return errors.New("storage down")
	}

	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	part, err := mw.CreateFormFile("file", "test.png")
	if err != nil {
		t.Fatal(err)
	}
	// Minimal PNG signature so magic detection accepts image/png.
	_, _ = part.Write([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0, 0, 0, 0})
	_ = mw.Close()

	req2 := httptest.NewRequest(http.MethodPost, "/api/v1/upload/image", &body)
	req2.Header.Set("Content-Type", mw.FormDataContentType())
	rec2 := httptest.NewRecorder()
	h2.UploadImage(rec2, req2)

	if !sawSeekable {
		t.Fatal("expected UploadImage to pass seekable multipart.File without io.ReadAll")
	}
	if !cleanupCtxAlive {
		t.Fatal("expected independent non-cancelled cleanup context")
	}
	if len(store.enqueued) != 3 {
		t.Fatalf("enqueued orphan keys = %v, want 3 keys", store.enqueued)
	}
}

func TestServeImageTwoLayerCacheAndImmediate404OnRevoke(t *testing.T) {
	upload.ClearImageCaches()
	t.Cleanup(upload.ClearImageCaches)

	key := "posts/medium/2026/12/08/hot-cached.jpg"
	upload.PutHotImage(key, []byte("prewarmed-jpeg-bytes"), "image/jpeg", "etag-hot")

	var visCalls, getCalls atomic.Int32
	approved := true
	h := NewUploadHandler(nil)
	h.isApprovedImage = func(context.Context, string) (bool, error) {
		visCalls.Add(1)
		return approved, nil
	}
	h.getImage = func(context.Context, string) (io.ReadCloser, minio.ObjectInfo, error) {
		getCalls.Add(1)
		return nil, minio.ObjectInfo{}, errors.New("should not hit R2")
	}

	// 1st GET: checks visibility once, serves from pre-warmed hot cache with 0 R2 reads.
	req := withWildcardParam(httptest.NewRequest(http.MethodGet, "/api/v1/images/"+key, nil), key)
	rec := httptest.NewRecorder()
	h.ServeImage(rec, req)
	if rec.Code != http.StatusOK || rec.Body.String() != "prewarmed-jpeg-bytes" {
		t.Fatalf("1st GET = (%d, %q), want (200, prewarmed-jpeg-bytes)", rec.Code, rec.Body.String())
	}
	if visCalls.Load() != 1 || getCalls.Load() != 0 {
		t.Fatalf("1st GET calls: vis=%d get=%d, want 1, 0", visCalls.Load(), getCalls.Load())
	}

	// 2nd GET: both visibility LRU and hot cache hit -> 0 DB, 0 R2!
	req2 := withWildcardParam(httptest.NewRequest(http.MethodGet, "/api/v1/images/"+key, nil), key)
	rec2 := httptest.NewRecorder()
	h.ServeImage(rec2, req2)
	if rec2.Code != http.StatusOK || visCalls.Load() != 1 || getCalls.Load() != 0 {
		t.Fatalf("2nd GET = %d, vis=%d get=%d, want 200, 1, 0", rec2.Code, visCalls.Load(), getCalls.Load())
	}

	// Revoke post approval & invalidate visibility LRU -> must immediately 404 even though hot cache still has bytes!
	approved = false
	upload.InvalidateAllImageVisibility()
	req3 := withWildcardParam(httptest.NewRequest(http.MethodGet, "/api/v1/images/"+key, nil), key)
	rec3 := httptest.NewRecorder()
	req3.Header.Set("If-None-Match", rec.Header().Get("ETag"))
	h.ServeImage(rec3, req3)
	if rec3.Code != http.StatusNotFound {
		t.Fatalf("revoked GET status = %d, want 404", rec3.Code)
	}

	// Concurrent invalidation during visibility DB lookup must NOT cache stale visible=true.
	upload.ClearImageCaches()
	upload.PutHotImage(key, []byte("prewarmed-jpeg-bytes"), "image/jpeg", "etag-hot")
	h.isApprovedImage = func(context.Context, string) (bool, error) {
		visCalls.Add(1)
		upload.InvalidateAllImageVisibility()
		return true, nil
	}
	req4 := withWildcardParam(httptest.NewRequest(http.MethodGet, "/api/v1/images/"+key, nil), key)
	rec4 := httptest.NewRecorder()
	h.ServeImage(rec4, req4)
	if _, cached := upload.LookupImageVisibility(key); cached {
		t.Fatal("stale visibility result from concurrent invalidation must not be cached")
	}
}
