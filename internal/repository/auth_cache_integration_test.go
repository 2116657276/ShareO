//go:build integration

package repository

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/zhoujianlin/ShareO/internal/pkg/jwt"
)

func openTestRedisForAuth(t *testing.T) *redis.Client {
	t.Helper()
	redisURL := strings.TrimSpace(os.Getenv("SHAREO_TEST_REDIS_URL"))
	if redisURL == "" {
		t.Skip("SHAREO_TEST_REDIS_URL not set")
	}
	opt, err := redis.ParseURL(redisURL)
	if err != nil {
		t.Fatalf("parse redis url: %v", err)
	}
	client := redis.NewClient(opt)
	t.Cleanup(func() { _ = client.Close() })
	if err := client.Ping(context.Background()).Err(); err != nil {
		t.Fatalf("redis ping: %v", err)
	}
	return client
}

func TestAuthRevokeSubscriberReconnectsAndClearsL1(t *testing.T) {
	SetAuthL1TTL(20 * time.Second)
	t.Cleanup(ReloadAuthL1TTL)
	client := openTestRedisForAuth(t)
	prevRDB := RDB
	prevBase := authRevokeReconnectBaseDelay
	prevMax := authRevokeReconnectMaxDelay
	RDB = client
	authRevokeReconnectBaseDelay = 20 * time.Millisecond
	authRevokeReconnectMaxDelay = 100 * time.Millisecond
	t.Cleanup(func() {
		RDB = prevRDB
		authRevokeReconnectBaseDelay = prevBase
		authRevokeReconnectMaxDelay = prevMax
		ClearAuthL1Cache()
	})
	ClearAuthL1Cache()

	ctx, cancel := context.WithCancel(context.Background())
	done := StartAuthRevokeSubscriber(ctx)
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
		}
	})

	// Wait for subscriber to register on auth:revoke channel.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		subs, err := client.PubSubNumSub(ctx, authRevokeChannel).Result()
		if err == nil && subs[authRevokeChannel] >= 1 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	now := time.Now()
	PutAuthL1("tok-before-drop", &jwt.Claims{UserID: 777}, 1, now, now)
	if _, ok := LookupAuthL1("tok-before-drop", now); !ok {
		t.Fatal("expected token in L1 before drop")
	}

	// Force disconnect pubsub clients from Redis server side.
	if err := client.Do(ctx, "CLIENT", "KILL", "TYPE", "pubsub").Err(); err != nil {
		t.Fatalf("CLIENT KILL TYPE pubsub: %v", err)
	}

	// Subscriber must reconnect and clear L1 as a safety net.
	cleared := false
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, ok := LookupAuthL1("tok-before-drop", time.Now()); !ok {
			cleared = true
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !cleared {
		t.Fatal("expected L1 cache to be cleared after Pub/Sub reconnect")
	}

	// Wait for re-subscription and verify subsequent revoke messages still work.
	PutAuthL1("tok-after-reconnect", &jwt.Claims{UserID: 888}, 1, time.Now(), time.Now())
	PublishAuthRevoke(ctx, 888)
	revoked := false
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, ok := LookupAuthL1("tok-after-reconnect", time.Now()); !ok {
			revoked = true
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !revoked {
		t.Fatal("expected subscriber to process revocations after reconnect")
	}

	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("subscriber did not exit on ctx cancel")
	}
}

func TestCacheAndDeleteLoginTokenClearL1AfterRedisOp(t *testing.T) {
	SetAuthL1TTL(20 * time.Second)
	t.Cleanup(ReloadAuthL1TTL)
	client := openTestRedisForAuth(t)
	prevRDB := RDB
	RDB = client
	t.Cleanup(func() {
		RDB = prevRDB
		ClearAuthL1Cache()
	})
	ClearAuthL1Cache()

	ctx := context.Background()
	now := time.Now()
	PutAuthL1("old-tok", &jwt.Claims{UserID: 901}, 1, now, now)
	genBefore := AuthL1Generation()
	if err := CacheLoginToken(ctx, 901, "new-tok", time.Minute); err != nil {
		t.Fatalf("CacheLoginToken: %v", err)
	}
	if _, ok := LookupAuthL1("old-tok", time.Now()); ok {
		t.Fatal("old token must be evicted after CacheLoginToken")
	}
	// A stale reader that snapshotted genBefore cannot write old-tok back.
	PutAuthL1IfUnchanged(genBefore, "old-tok", &jwt.Claims{UserID: 901}, 1, now, now)
	if _, ok := LookupAuthL1("old-tok", time.Now()); ok {
		t.Fatal("stale PutAuthL1IfUnchanged must be rejected after CacheLoginToken")
	}

	PutAuthL1("new-tok", &jwt.Claims{UserID: 901}, 1, now, now)
	genBeforeDel := AuthL1Generation()
	if err := DeleteLoginToken(ctx, 901); err != nil {
		t.Fatalf("DeleteLoginToken: %v", err)
	}
	if _, ok := LookupAuthL1("new-tok", time.Now()); ok {
		t.Fatal("new token must be evicted after DeleteLoginToken")
	}
	PutAuthL1IfUnchanged(genBeforeDel, "new-tok", &jwt.Claims{UserID: 901}, 1, now, now)
	if _, ok := LookupAuthL1("new-tok", time.Now()); ok {
		t.Fatal("stale PutAuthL1IfUnchanged must be rejected after DeleteLoginToken")
	}
}

func TestLoginDeadlineTracksOnlyMatchingSession(t *testing.T) {
	client := openTestRedisForAuth(t)
	prev := RDB
	RDB = client
	t.Cleanup(func() { RDB = prev })
	ctx := context.Background()
	id := time.Now().UnixNano()
	key := loginCacheKey(id)
	defer client.Del(ctx, key)
	if err := client.Set(ctx, key, "first", time.Minute).Err(); err != nil {
		t.Fatal(err)
	}
	end := LoginDeadline(ctx, id, "first")
	if left := time.Until(end); left < 55*time.Second || left > time.Minute {
		t.Fatalf("deadline %v", left)
	}
	if !LoginDeadline(ctx, id, "other").IsZero() {
		t.Fatal("replaced token accepted")
	}
	if err := client.Expire(ctx, key, 2*time.Minute).Err(); err != nil {
		t.Fatal(err)
	}
	if !LoginDeadline(ctx, id, "first").After(end) {
		t.Fatal("renewal ignored")
	}
	if err := client.Del(ctx, key).Err(); err != nil {
		t.Fatal(err)
	}
	if !LoginDeadline(ctx, id, "first").IsZero() {
		t.Fatal("missing session accepted")
	}
}
