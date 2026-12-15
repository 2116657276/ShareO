package middleware

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zhoujianlin/ShareO/internal/pkg/jwt"
	"github.com/zhoujianlin/ShareO/internal/repository"
)

func TestAuthL1CacheHitRevocationAndRefreshThrottling(t *testing.T) {
	repository.SetAuthL1TTL(20 * time.Second)
	t.Cleanup(repository.ReloadAuthL1TTL)
	repository.ClearAuthL1Cache()
	t.Cleanup(repository.ClearAuthL1Cache)

	baseTime := time.Now()
	now := baseTime
	prevNow := authNow
	authNow = func() time.Time { return now }
	t.Cleanup(func() { authNow = prevNow })

	token, err := jwt.GenerateToken(701, "l1user", "user", 3)
	if err != nil {
		t.Fatalf("generate token: %v", err)
	}

	var tokenLookups, versionLookups, refreshCalls atomic.Int32
	prevToken := loginTokenLookup
	prevVer := sessionVersionLookup
	prevRefresh := loginTokenRefresher
	prevTTL := repository.LoginCacheTTL
	repository.LoginCacheTTL = 30 * time.Minute
	loginTokenLookup = func(context.Context, int64) (string, error) {
		tokenLookups.Add(1)
		return token, nil
	}
	sessionVersionLookup = func(context.Context, int64) (int64, error) {
		versionLookups.Add(1)
		return 3, nil
	}
	loginTokenRefresher = func(context.Context, int64, time.Duration) error {
		refreshCalls.Add(1)
		return nil
	}
	t.Cleanup(func() {
		loginTokenLookup = prevToken
		sessionVersionLookup = prevVer
		loginTokenRefresher = prevRefresh
		repository.LoginCacheTTL = prevTTL
	})

	makeReq := func() *http.Request {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/auth/me", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		return req
	}

	// 1st call: cold miss -> hits Redis + PG + refreshes TTL.
	if _, _, err := AuthenticateRequest(makeReq(), true); err != nil {
		t.Fatalf("1st auth failed: %v", err)
	}
	if tokenLookups.Load() != 1 || versionLookups.Load() != 1 || refreshCalls.Load() != 1 {
		t.Fatalf("after 1st call: token=%d ver=%d refresh=%d, want 1,1,1",
			tokenLookups.Load(), versionLookups.Load(), refreshCalls.Load())
	}

	// 2nd call 2 seconds later: L1 hit -> skips Redis GET, PG version, and Redis EXPIRE (< TTL/3).
	now = baseTime.Add(2 * time.Second)
	if _, _, err := AuthenticateRequest(makeReq(), true); err != nil {
		t.Fatalf("2nd auth failed: %v", err)
	}
	if tokenLookups.Load() != 1 || versionLookups.Load() != 1 || refreshCalls.Load() != 1 {
		t.Fatalf("after L1 hit: token=%d ver=%d refresh=%d, want 1,1,1",
			tokenLookups.Load(), versionLookups.Load(), refreshCalls.Load())
	}

	// 3rd call after local revocation -> immediate miss, must re-check store.
	repository.RevokeLocalAuthUser(701)
	if _, _, err := AuthenticateRequest(makeReq(), false); err != nil {
		t.Fatalf("3rd auth after revoke failed: %v", err)
	}
	if tokenLookups.Load() != 2 || versionLookups.Load() != 2 {
		t.Fatalf("after revoke: token=%d ver=%d, want 2,2", tokenLookups.Load(), versionLookups.Load())
	}

	// 4th call under MarkAuthForcePG (simulating Redis delete failure) -> must bypass L1.
	repository.MarkAuthForcePG(701, 60*time.Second)
	if _, _, err := AuthenticateRequest(makeReq(), false); err != nil {
		t.Fatalf("4th auth under force-PG failed: %v", err)
	}
	if tokenLookups.Load() != 3 || versionLookups.Load() != 3 {
		t.Fatalf("under force-PG: token=%d ver=%d, want 3,3", tokenLookups.Load(), versionLookups.Load())
	}
}

func TestAuthRefreshThrottleTriggersAfterOneThirdTTL(t *testing.T) {
	base := time.Now()
	ttl := 30 * time.Minute
	if shouldRefreshLoginTTL(base, base.Add(9*time.Minute), ttl) {
		t.Fatal("should not refresh before TTL/3")
	}
	if !shouldRefreshLoginTTL(base, base.Add(10*time.Minute), ttl) {
		t.Fatal("should refresh at TTL/3")
	}
	if !shouldRefreshLoginTTL(time.Time{}, base, ttl) {
		t.Fatal("should refresh when never refreshed")
	}
}

func TestAuthL1DoesNotCacheRedisOutage(t *testing.T) {
	repository.SetAuthL1TTL(20 * time.Second)
	t.Cleanup(repository.ReloadAuthL1TTL)
	repository.ClearAuthL1Cache()
	t.Cleanup(repository.ClearAuthL1Cache)

	token, err := jwt.GenerateToken(702, "failclosed", "user", 1)
	if err != nil {
		t.Fatalf("generate token: %v", err)
	}
	prevToken := loginTokenLookup
	loginTokenLookup = func(context.Context, int64) (string, error) {
		return "", errors.New("redis down")
	}
	t.Cleanup(func() { loginTokenLookup = prevToken })

	req := httptest.NewRequest(http.MethodGet, "/api/v1/auth/me", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	if _, _, err := AuthenticateRequest(req, true); !errors.Is(err, ErrSessionUnavailable) {
		t.Fatalf("err = %v, want ErrSessionUnavailable", err)
	}
	if _, ok := repository.LookupAuthL1(token, time.Now()); ok {
		t.Fatal("failed auth must never populate L1 cache")
	}
}

func TestAuthL1SkipsPopulateOnConcurrentRevocation(t *testing.T) {
	repository.SetAuthL1TTL(20 * time.Second)
	t.Cleanup(repository.ReloadAuthL1TTL)
	repository.ClearAuthL1Cache()
	t.Cleanup(repository.ClearAuthL1Cache)

	token, err := jwt.GenerateToken(703, "racy", "user", 1)
	if err != nil {
		t.Fatalf("generate token: %v", err)
	}
	prevToken := loginTokenLookup
	prevVer := sessionVersionLookup
	loginTokenLookup = func(context.Context, int64) (string, error) {
		// Simulate logout/ban occurring after auth started verifying against Redis.
		repository.RevokeLocalAuthUser(703)
		return token, nil
	}
	sessionVersionLookup = func(context.Context, int64) (int64, error) { return 1, nil }
	t.Cleanup(func() {
		loginTokenLookup = prevToken
		sessionVersionLookup = prevVer
	})

	req := httptest.NewRequest(http.MethodGet, "/api/v1/auth/me", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	if _, _, err := AuthenticateRequest(req, false); err != nil {
		t.Fatalf("auth request: %v", err)
	}
	if _, ok := repository.LookupAuthL1(token, time.Now()); ok {
		t.Fatal("concurrently revoked token must NOT be inserted into L1 cache")
	}
}

func TestStrictAuthRechecksAfterSuccessfulRequest(t *testing.T) {
	oldGet, oldVer, oldRefresh := loginTokenLookup, sessionVersionLookup, loginTokenRefresher
	t.Cleanup(func() {
		loginTokenLookup, sessionVersionLookup, loginTokenRefresher = oldGet, oldVer, oldRefresh
		repository.ClearAuthL1Cache()
		repository.ReloadAuthL1TTL()
	})
	token, err := jwt.GenerateToken(709, "strict", "user", 1)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/auth/me", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	sessionVersionLookup = func(context.Context, int64) (int64, error) { return 1, nil }
	for _, setting := range []string{"", "0", "invalid"} {
		t.Setenv("SHAREO_AUTH_L1_TTL_SEC", setting)
		repository.ReloadAuthL1TTL()
		loginTokenLookup = func(context.Context, int64) (string, error) { return token, nil }
		loginTokenRefresher = func(context.Context, int64, time.Duration) error { return nil }
		if _, _, err := AuthenticateRequest(req, true); err != nil {
			t.Fatal(err)
		}
		loginTokenRefresher = func(context.Context, int64, time.Duration) error { return errors.New("redis down") }
		if _, _, err := AuthenticateRequest(req, true); !errors.Is(err, ErrSessionUnavailable) {
			t.Fatalf("setting %q accepted refresh outage: %v", setting, err)
		}
		loginTokenLookup = func(context.Context, int64) (string, error) { return "", errors.New("redis down") }
		if _, _, err := AuthenticateRequest(req, false); !errors.Is(err, ErrSessionUnavailable) {
			t.Fatalf("setting %q accepted lookup outage: %v", setting, err)
		}
	}
}
