package upload

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

const (
	r2MaxWrites = 20_000
	r2MaxReads  = 200_000
	r2MaxBytes  = 1_000_000_000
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
  AND usage.upload_bytes <= $8 - EXCLUDED.upload_bytes`

type quotaDB interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}

type r2QuotaTransport struct {
	next             http.RoundTripper
	db               quotaDB
	endpoint, bucket string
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
		tag, err := t.db.Exec(ctx, reserveR2Quota, t.endpoint, t.bucket, writes, reads, bytes, r2MaxWrites, r2MaxReads, r2MaxBytes)
		cancel()
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrR2Unavailable, err)
		}
		if tag.RowsAffected() != 1 {
			return nil, ErrR2Unavailable
		}
	}

	forwarded = true
	return t.next.RoundTrip(req)
}
