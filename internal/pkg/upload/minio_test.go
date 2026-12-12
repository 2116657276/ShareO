package upload

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

type fakeQuotaExec struct {
	calls atomic.Int64
	reads atomic.Int64
}

func (f *fakeQuotaExec) Exec(_ context.Context, _ string, args ...any) (pgconn.CommandTag, error) {
	f.calls.Add(1)
	if len(args) >= 4 {
		if r, ok := args[3].(int64); ok {
			f.reads.Add(r)
		}
	}
	return pgconn.NewCommandTag("INSERT 0 1"), nil
}

func TestGetImageIssuesSingleGetAndSingleR2QuotaWrite(t *testing.T) {
	var getCount atomic.Int64
	var headCount atomic.Int64
	payload := "RIFF\x1a\x00\x00\x00WEBPVP8 fake-webp-payload"

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			getCount.Add(1)
			w.Header().Set("Content-Type", "image/webp")
			w.Header().Set("ETag", `"etag-123"`)
			w.Header().Set("Last-Modified", "Mon, 02 Jan 2006 15:04:05 GMT")
			w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, payload)
		case http.MethodHead:
			headCount.Add(1)
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer server.Close()

	endpoint := strings.TrimPrefix(server.URL, "https://")
	quotaDB := &fakeQuotaExec{}
	client, err := minio.New(endpoint, &minio.Options{
		Creds:        credentials.NewStaticV4("ak", "sk", ""),
		Secure:       true,
		Region:       "auto",
		BucketLookup: minio.BucketLookupPath,
		MaxRetries:   1,
		Transport: &r2QuotaTransport{
			next:     server.Client().Transport,
			db:       quotaDB,
			endpoint: strings.ToLower(endpoint),
			bucket:   "shareo",
		},
	})
	if err != nil {
		t.Fatalf("minio.New error: %v", err)
	}

	prevClient, prevBucket := Client, bucketName
	Client, bucketName = client, "shareo"
	t.Cleanup(func() {
		Client, bucketName = prevClient, prevBucket
	})

	body, info, err := GetImage(context.Background(), "posts/medium/2026/01/01/sample.webp")
	if err != nil {
		t.Fatalf("GetImage error: %v", err)
	}
	defer body.Close()

	gotBytes, err := io.ReadAll(body)
	if err != nil {
		t.Fatalf("ReadAll error: %v", err)
	}
	if string(gotBytes) != payload {
		t.Fatalf("body = %q, want %q", string(gotBytes), payload)
	}
	if info.ContentType != "image/webp" {
		t.Fatalf("ContentType = %q, want image/webp", info.ContentType)
	}
	if info.Size != int64(len(payload)) {
		t.Fatalf("Size = %d, want %d", info.Size, len(payload))
	}
	if info.ETag == "" {
		t.Fatal("expected non-empty ETag")
	}
	if headCount.Load() != 0 {
		t.Fatalf("HEAD count = %d, want 0", headCount.Load())
	}
	if getCount.Load() != 1 {
		t.Fatalf("GET count = %d, want 1", getCount.Load())
	}
	if quotaDB.calls.Load() != 1 || quotaDB.reads.Load() != 1 {
		t.Fatalf("quota calls=%d reads=%d, want 1 and 1", quotaDB.calls.Load(), quotaDB.reads.Load())
	}
}

func TestRemoveObjectFailsWhenClientNotInitialized(t *testing.T) {
	prevClient := Client
	Client = nil
	t.Cleanup(func() {
		Client = prevClient
	})
	if err := RemoveObject(context.Background(), "posts/original/2026/01/01/missing.jpg"); err == nil {
		t.Fatal("expected error when object storage client is nil")
	}
}
