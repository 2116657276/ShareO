package repository

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestAuthL1TTLCachedAndReloadable(t *testing.T) {
	t.Cleanup(func() {
		ReloadAuthL1TTL()
	})
	t.Setenv("SHAREO_AUTH_L1_TTL_SEC", "12")
	ReloadAuthL1TTL()
	if got := authL1TTL(); got != 12*time.Second {
		t.Fatalf("authL1TTL() = %v, want 12s", got)
	}
	SetAuthL1TTL(0)
	if got := authL1TTL(); got != 0 {
		t.Fatalf("authL1TTL() = %v, want 0", got)
	}
	SetAuthL1TTL(15 * time.Second)
	if got := authL1TTL(); got != 15*time.Second {
		t.Fatalf("authL1TTL() = %v, want 15s", got)
	}
}

func TestLoginCacheOperationsFailClosedWhenRedisIsNotInitialized(t *testing.T) {
	previous := RDB
	RDB = nil
	t.Cleanup(func() { RDB = previous })

	if err := CacheLoginToken(context.Background(), 1, "token", LoginCacheTTL); !errors.Is(err, ErrSessionStoreUnavailable) {
		t.Fatalf("CacheLoginToken error = %v, want ErrSessionStoreUnavailable", err)
	}
	if _, err := GetLoginToken(context.Background(), 1); !errors.Is(err, ErrSessionStoreUnavailable) {
		t.Fatalf("GetLoginToken error = %v, want ErrSessionStoreUnavailable", err)
	}
	if err := DeleteLoginToken(context.Background(), 1); !errors.Is(err, ErrSessionStoreUnavailable) {
		t.Fatalf("DeleteLoginToken error = %v, want ErrSessionStoreUnavailable", err)
	}
	if err := RefreshLoginToken(context.Background(), 1, LoginCacheTTL); !errors.Is(err, ErrSessionStoreUnavailable) {
		t.Fatalf("RefreshLoginToken error = %v, want ErrSessionStoreUnavailable", err)
	}
}
