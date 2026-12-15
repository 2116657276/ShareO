package upload

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	r2MaxWrites = 20_000
	r2MaxReads  = 200_000
	r2MaxBytes  = 2_000_000_000
)

var ErrR2Unavailable = errors.New("R2 quota unavailable or exhausted")

// The counters are cumulative. Restarts and failed or retried requests must
// never refund quota, since Cloudflare may have accepted the request.
const reserveR2Quota = `
INSERT INTO public.r2_usage AS usage (endpoint, bucket, class_a_requests, class_b_requests, upload_bytes)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (endpoint, bucket) DO UPDATE SET
    class_a_requests = usage.class_a_requests + EXCLUDED.class_a_requests,
    class_b_requests = usage.class_b_requests + EXCLUDED.class_b_requests,
    upload_bytes = usage.upload_bytes + EXCLUDED.upload_bytes
WHERE usage.class_a_requests <= $6 - EXCLUDED.class_a_requests
  AND usage.class_b_requests <= $7 - EXCLUDED.class_b_requests
  AND usage.upload_bytes <= $8 - EXCLUDED.upload_bytes
RETURNING class_a_requests, class_b_requests, upload_bytes`

type quotaDB interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

type r2QuotaTransport struct {
	next             http.RoundTripper
	db               quotaDB
	endpoint, bucket string
	warned           [3]atomic.Int32
	blocked          atomic.Bool
}

func (t *r2QuotaTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	forwarded := false
	defer func() {
		if !forwarded && req.Body != nil {
			req.Body.Close()
		}
	}()
	bucketPath := "/" + t.bucket
	if req.URL.Scheme != "https" || !strings.EqualFold(req.URL.Host, t.endpoint) ||
		(req.URL.Path != bucketPath && !strings.HasPrefix(req.URL.Path, bucketPath+"/")) {
		return nil, ErrR2Unavailable
	}
	var writes, reads, bytes int64
	switch req.Method {
	case http.MethodHead:
		reads = 1
	case http.MethodGet:
		if strings.TrimSuffix(req.URL.Path, "/") == bucketPath || req.URL.Query().Has("uploadId") {
			writes = 1 // ListObjects and ListParts are Class A.
		} else {
			reads = 1
		}
	case http.MethodPut, http.MethodPost:
		writes = 1
		bytes = req.ContentLength
		if bytes < 0 || bytes > r2MaxBytes || (bytes == 0 && req.Body != nil && req.Body != http.NoBody) {
			return nil, ErrR2Unavailable
		}
	case http.MethodDelete:
		// DeleteObject and AbortMultipartUpload are free. Keep cleanup available
		// even when the quota is exhausted.
	default:
		return nil, ErrR2Unavailable
	}
	if writes+reads != 0 {
		ctx, cancel := context.WithTimeout(req.Context(), 2*time.Second)
		var a, b, total int64
		err := t.db.QueryRow(ctx, reserveR2Quota, t.endpoint, t.bucket, writes, reads, bytes, r2MaxWrites, r2MaxReads, r2MaxBytes).Scan(&a, &b, &total)
		cancel()
		if errors.Is(err, pgx.ErrNoRows) {
			if t.blocked.CompareAndSwap(false, true) {
				slog.Warn("R2 quota rejected request", "method", req.Method)
			}
			return nil, ErrR2Unavailable
		}
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrR2Unavailable, err)
		}
		t.warnQuota(0, a, r2MaxWrites)
		t.warnQuota(1, b, r2MaxReads)
		t.warnQuota(2, total, r2MaxBytes)
	}

	forwarded = true
	return t.next.RoundTrip(req)
}

// Counters are cumulative. Report each new level once per process and
// dimension, even when concurrent reservations finish out of order.
func (t *r2QuotaTransport) warnQuota(index int, used, limit int64) {
	var level int32
	switch {
	case used >= limit:
		level = 100
	case used*100 >= limit*95:
		level = 95
	case used*100 >= limit*80:
		level = 80
	default:
		return
	}
	last := &t.warned[index]
	for old := last.Load(); old < level; old = last.Load() {
		if last.CompareAndSwap(old, level) {
			slog.Warn("R2 quota threshold", "resource", [...]string{"class_a", "class_b", "upload_bytes"}[index], "percent", level, "remaining", limit-used)
			return
		}
	}
}
