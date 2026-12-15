//go:build integration

package upload

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

func TestR2QuotaReservationAndRejection(t *testing.T) {
	dsn := os.Getenv("SHAREO_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("requires test PostgreSQL")
	}
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	if !strings.HasSuffix(conn.Config().Database, "_test") {
		t.Fatal("requires disposable test database")
	}
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	_, err = tx.Exec(ctx, "INSERT INTO public.r2_usage VALUES ('quota.invalid','test',15999,189999,1999999996)")
	if err != nil {
		t.Fatal(err)
	}
	forwarded := 0
	tr := &r2QuotaTransport{db: tx, endpoint: "quota.invalid", bucket: "test", next: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		forwarded++
		r.Body.Close()
		return &http.Response{StatusCode: 200}, nil
	})}
	for i, method := range []string{"PUT", "HEAD", "PUT"} {
		req := httptest.NewRequest(method, "https://quota.invalid/test/photo", strings.NewReader("data"))
		_, err := tr.RoundTrip(req)
		if (i < 2 && err != nil) || (i == 2 && !errors.Is(err, ErrR2Unavailable)) {
			t.Fatalf("step %d: %v", i, err)
		}
	}
	if forwarded != 2 || !tr.blocked.Load() {
		t.Fatalf("forwarded %d", forwarded)
	}
	for i, level := range []int32{80, 95, 100} {
		if got := tr.warned[i].Load(); got != level {
			t.Fatalf("resource %d level %d want %d", i, got, level)
		}
	}
}
