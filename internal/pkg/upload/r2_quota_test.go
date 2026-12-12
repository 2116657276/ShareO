package upload

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

type quotaExecFunc func(context.Context, string, ...any) (pgconn.CommandTag, error)

func (f quotaExecFunc) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	return f(ctx, sql, args...)
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestR2QuotaTransport(t *testing.T) {
	for _, tc := range []struct {
		name, method, path, rows string
		writes, reads, bytes     int64
		dbError, blocked         bool
	}{
		{name: "write", method: "PUT", path: "/shareo/photo", rows: "INSERT 0 1", writes: 1, bytes: 4},
		{name: "write at byte limit", method: "PUT", path: "/shareo/photo", rows: "INSERT 0 1", writes: 1, bytes: 2_000_000_000},
		{name: "single write over byte limit", method: "PUT", path: "/shareo/photo", bytes: 2_000_000_001, blocked: true},
		{name: "read", method: "GET", path: "/shareo/photo", rows: "INSERT 0 1", reads: 1},
		{name: "list", method: "GET", path: "/shareo/?list-type=2", rows: "INSERT 0 1", writes: 1},
		{name: "exhausted", method: "HEAD", path: "/shareo/photo", rows: "INSERT 0 0", reads: 1, blocked: true},
		{name: "database down", method: "GET", path: "/shareo/photo", reads: 1, dbError: true, blocked: true},
		{name: "cleanup", method: "DELETE", path: "/shareo/photo"},
		{name: "other bucket", method: "GET", path: "/shareoo/photo", blocked: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			forwards, reservations := 0, 0
			transport := r2QuotaTransport{
				endpoint: "account.r2.cloudflarestorage.com", bucket: "shareo",
				next: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					forwards++
					req.Body.Close()
					return &http.Response{StatusCode: http.StatusOK}, nil
				}),
				db: quotaExecFunc(func(_ context.Context, _ string, args ...any) (pgconn.CommandTag, error) {
					reservations++
					if args[2] != tc.writes || args[3] != tc.reads || args[4] != tc.bytes {
						t.Fatalf("unexpected charges: %v", args[2:5])
					}
					if args[7] != 2_000_000_000 {
						t.Fatalf("PostgreSQL byte limit = %v, want 2000000000", args[7])
					}
					if tc.dbError {
						return pgconn.CommandTag{}, errors.New("database down")
					}
					return pgconn.NewCommandTag(tc.rows), nil
				}),
			}
			req := httptest.NewRequest(tc.method, "https://"+transport.endpoint+tc.path, strings.NewReader("test"))
			// The transport reserves quota from ContentLength without reading the body.
			req.ContentLength = tc.bytes
			_, err := transport.RoundTrip(req)
			if (tc.blocked && (!errors.Is(err, ErrR2Unavailable) || forwards != 0)) ||
				(!tc.blocked && (err != nil || forwards != 1)) {
				t.Fatalf("forwards=%d error=%v", forwards, err)
			}
			if (reservations == 1) != (tc.writes+tc.reads == 1) {
				t.Fatalf("reservations=%d", reservations)
			}
		})
	}
}
