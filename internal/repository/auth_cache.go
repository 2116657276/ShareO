package repository

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/zhoujianlin/ShareO/internal/pkg/jwt"
)

var ErrSessionStoreUnavailable = errors.New("session store unavailable")

// LoginCacheTTL is the TTL for login state cache entries.
// Set via InitLoginCache after config loading.
var LoginCacheTTL = 30 * time.Minute

// InitLoginCache sets the login cache TTL from config.
func InitLoginCache(ttlMin int) {
	if ttlMin > 0 {
		LoginCacheTTL = time.Duration(ttlMin) * time.Minute
	}
}

// keyPrefix for login state cache keys. Kept unchanged for rolling compatibility.
const (
	loginCacheKeyPrefix = "auth:login:"
	authRevokeChannel   = "auth:revoke"

	defaultAuthL1MaxEntries = 4096
	defaultAuthL1TTL        = 0 // Strict session checks unless explicitly opted into L1.
	defaultForcePGWindow    = 60 * time.Second
)

func loginCacheKey(userID int64) string {
	return loginCacheKeyPrefix + strconv.FormatInt(userID, 10)
}

var (
	authL1TTLNanos               atomic.Int64
	authRevokeReconnectBaseDelay = 100 * time.Millisecond
	authRevokeReconnectMaxDelay  = 5 * time.Second
)

func init() {
	ReloadAuthL1TTL()
}

func parseAuthL1TTLFromEnv() time.Duration {
	if raw := strings.TrimSpace(os.Getenv("SHAREO_AUTH_L1_TTL_SEC")); raw != "" {
		if sec, err := strconv.Atoi(raw); err == nil {
			if sec <= 0 {
				return 0
			}
			if sec < 5 {
				sec = 5
			}
			if sec > 30 {
				sec = 30
			}
			return time.Duration(sec) * time.Second
		}
	}
	return defaultAuthL1TTL
}

// ReloadAuthL1TTL refreshes the cached L1 auth TTL from SHAREO_AUTH_L1_TTL_SEC.
func ReloadAuthL1TTL() {
	authL1TTLNanos.Store(int64(parseAuthL1TTLFromEnv()))
}

// SetAuthL1TTL overrides the in-process L1 auth TTL (primarily for tests).
func SetAuthL1TTL(ttl time.Duration) {
	if ttl <= 0 {
		authL1TTLNanos.Store(0)
		return
	}
	authL1TTLNanos.Store(int64(ttl))
}

func authL1TTL() time.Duration {
	return time.Duration(authL1TTLNanos.Load())
}

type AuthL1Entry struct {
	Token           string
	Claims          *jwt.Claims
	SessionVersion  int64
	ExpiresAt       time.Time
	LastRefreshedAt time.Time
}

type authL1Cache struct {
	mu           sync.Mutex
	maxEntries   int
	revokeGen    uint64
	entries      map[string]*list.Element
	userTokens   map[int64]map[string]struct{}
	forcePGUntil map[int64]time.Time
	lru          *list.List
}

func newAuthL1Cache(maxEntries int) *authL1Cache {
	return &authL1Cache{
		maxEntries:   maxEntries,
		entries:      make(map[string]*list.Element, min(maxEntries, 256)),
		userTokens:   make(map[int64]map[string]struct{}),
		forcePGUntil: make(map[int64]time.Time),
		lru:          list.New(),
	}
}

var defaultAuthL1 = newAuthL1Cache(defaultAuthL1MaxEntries)

func (c *authL1Cache) lookup(token string, now time.Time) (*AuthL1Entry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	elem, ok := c.entries[token]
	if !ok {
		return nil, false
	}
	entry := elem.Value.(*AuthL1Entry)
	if !entry.ExpiresAt.After(now) {
		c.removeElementLocked(elem)
		return nil, false
	}
	if until, forced := c.forcePGUntil[entry.Claims.UserID]; forced {
		if until.After(now) {
			c.removeElementLocked(elem)
			return nil, false
		}
		delete(c.forcePGUntil, entry.Claims.UserID)
	}
	c.lru.MoveToFront(elem)
	copyEntry := *entry
	return &copyEntry, true
}

func (c *authL1Cache) generation() uint64 {
	c.mu.Lock()
	gen := c.revokeGen
	c.mu.Unlock()
	return gen
}

func (c *authL1Cache) put(token string, claims *jwt.Claims, sessionVersion int64, lastRefreshedAt, now time.Time, ttl time.Duration, checkGen bool, expectedGen uint64) {
	if ttl <= 0 || token == "" || claims == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if checkGen && c.revokeGen != expectedGen {
		return
	}
	if until, forced := c.forcePGUntil[claims.UserID]; forced {
		if until.After(now) {
			return
		}
		delete(c.forcePGUntil, claims.UserID)
	}
	expiresAt := now.Add(ttl)
	if claims.ExpiresAt != nil && claims.ExpiresAt.Time.Before(expiresAt) {
		expiresAt = claims.ExpiresAt.Time
	}
	if !expiresAt.After(now) {
		return
	}
	if elem, exists := c.entries[token]; exists {
		c.removeElementLocked(elem)
	}
	entry := &AuthL1Entry{
		Token:           token,
		Claims:          claims,
		SessionVersion:  sessionVersion,
		ExpiresAt:       expiresAt,
		LastRefreshedAt: lastRefreshedAt,
	}
	elem := c.lru.PushFront(entry)
	c.entries[token] = elem
	if c.userTokens[claims.UserID] == nil {
		c.userTokens[claims.UserID] = make(map[string]struct{}, 1)
	}
	c.userTokens[claims.UserID][token] = struct{}{}
	for len(c.entries) > c.maxEntries {
		back := c.lru.Back()
		if back == nil {
			break
		}
		c.removeElementLocked(back)
	}
}

func (c *authL1Cache) markRefreshed(token string, refreshedAt time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, ok := c.entries[token]; ok {
		elem.Value.(*AuthL1Entry).LastRefreshedAt = refreshedAt
	}
}

func (c *authL1Cache) revokeUser(userID int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.revokeGen++
	tokens, ok := c.userTokens[userID]
	if !ok {
		return
	}
	for tok := range tokens {
		if elem, exists := c.entries[tok]; exists {
			c.removeElementLocked(elem)
		}
	}
	delete(c.userTokens, userID)
}

func (c *authL1Cache) markForcePG(userID int64, until time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.revokeGen++
	// Also immediately evict any cached entries for this user.
	if tokens, ok := c.userTokens[userID]; ok {
		for tok := range tokens {
			if elem, exists := c.entries[tok]; exists {
				c.removeElementLocked(elem)
			}
		}
		delete(c.userTokens, userID)
	}
	if len(c.forcePGUntil) > 1024 {
		now := time.Now()
		for uid, exp := range c.forcePGUntil {
			if !exp.After(now) {
				delete(c.forcePGUntil, uid)
			}
		}
	}
	c.forcePGUntil[userID] = until
}

func (c *authL1Cache) clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.revokeGen++
	c.entries = make(map[string]*list.Element, 256)
	c.userTokens = make(map[int64]map[string]struct{})
	c.forcePGUntil = make(map[int64]time.Time)
	c.lru.Init()
}

func (c *authL1Cache) removeElementLocked(elem *list.Element) {
	entry := elem.Value.(*AuthL1Entry)
	delete(c.entries, entry.Token)
	if entry.Claims != nil {
		if tokens, ok := c.userTokens[entry.Claims.UserID]; ok {
			delete(tokens, entry.Token)
			if len(tokens) == 0 {
				delete(c.userTokens, entry.Claims.UserID)
			}
		}
	}
	c.lru.Remove(elem)
}

// LookupAuthL1 returns a cached verified session entry if present and unexpired.
func LookupAuthL1(token string, now time.Time) (*AuthL1Entry, bool) {
	if authL1TTL() <= 0 {
		return nil, false
	}
	return defaultAuthL1.lookup(token, now)
}

// AuthL1Generation returns a monotonic revocation generation counter.
// Callers snapshot this before verifying credentials and pass it to
// PutAuthL1IfUnchanged so concurrent revocations cannot be overwritten.
func AuthL1Generation() uint64 {
	return defaultAuthL1.generation()
}

// PutAuthL1 stores a verified session in the bounded process-local L1 cache.
func PutAuthL1(token string, claims *jwt.Claims, sessionVersion int64, lastRefreshedAt, now time.Time) {
	defaultAuthL1.put(token, claims, sessionVersion, lastRefreshedAt, now, authL1TTL(), false, 0)
}

// PutAuthL1IfUnchanged stores a verified session only if no revocation occurred
// since expectedGen was snapshotted.
func PutAuthL1IfUnchanged(expectedGen uint64, token string, claims *jwt.Claims, sessionVersion int64, lastRefreshedAt, now time.Time) {
	defaultAuthL1.put(token, claims, sessionVersion, lastRefreshedAt, now, authL1TTL(), true, expectedGen)
}

// MarkAuthL1Refreshed updates the sliding-window refresh timestamp for a cached token.
func MarkAuthL1Refreshed(token string, refreshedAt time.Time) {
	defaultAuthL1.markRefreshed(token, refreshedAt)
}

// RevokeLocalAuthUser evicts all cached tokens for userID from the process-local L1 cache.
func RevokeLocalAuthUser(userID int64) {
	defaultAuthL1.revokeUser(userID)
}

// MarkAuthForcePG forces subsequent authentications for userID to bypass L1 and
// verify against Redis and PostgreSQL until the window elapses.
func MarkAuthForcePG(userID int64, window time.Duration) {
	if window <= 0 {
		window = defaultForcePGWindow
	}
	defaultAuthL1.markForcePG(userID, time.Now().Add(window))
}

// ClearAuthL1Cache clears the entire in-process auth L1 cache (primarily for tests).
func ClearAuthL1Cache() {
	defaultAuthL1.clear()
}

// PublishAuthRevoke broadcasts a cross-instance auth revocation event for userID.
func PublishAuthRevoke(ctx context.Context, userID int64) {
	if RDB == nil || userID <= 0 {
		return
	}
	pubCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	if err := RDB.Publish(pubCtx, authRevokeChannel, strconv.FormatInt(userID, 10)).Err(); err != nil {
		slog.Debug("failed to publish auth revocation", "user_id", userID, "err", err)
	}
}

// StartAuthRevokeSubscriber listens on Redis Pub/Sub for cross-instance auth
// revocations and evicts the affected user from the process-local L1 cache.
// On connection drop it reconnects with exponential backoff until ctx is canceled,
// clearing the local L1 cache after each reconnect to avoid serving stale tokens
// whose revocation message might have been missed while disconnected.
func StartAuthRevokeSubscriber(ctx context.Context) <-chan struct{} {
	done := make(chan struct{})
	rdb := RDB
	if rdb == nil {
		close(done)
		return done
	}
	baseDelay := authRevokeReconnectBaseDelay
	if baseDelay <= 0 {
		baseDelay = 100 * time.Millisecond
	}
	maxDelay := authRevokeReconnectMaxDelay
	if maxDelay < baseDelay {
		maxDelay = baseDelay
	}
	go func() {
		defer close(done)
		backoff := baseDelay
		needsClearOnConnect := false

		for {
			if ctx.Err() != nil {
				return
			}
			pubsub := rdb.Subscribe(ctx, authRevokeChannel)
			stopClose := context.AfterFunc(ctx, func() { _ = pubsub.Close() })
			if _, err := pubsub.Receive(ctx); err != nil {
				stopClose()
				_ = pubsub.Close()
				if ctx.Err() != nil {
					return
				}
				needsClearOnConnect = true
				slog.Warn("auth revoke subscriber failed to subscribe; retrying", "err", err, "backoff", backoff)
				timer := time.NewTimer(backoff)
				select {
				case <-ctx.Done():
					timer.Stop()
					return
				case <-timer.C:
				}
				backoff = min(backoff*2, maxDelay)
				continue
			}

			if needsClearOnConnect {
				// Connected after a disconnect or initial subscribe failure:
				// clear L1 so any revocation missed while disconnected cannot linger.
				ClearAuthL1Cache()
			}
			needsClearOnConnect = true
			backoff = baseDelay

			for {
				rawMsg, err := pubsub.Receive(ctx)
				if err != nil {
					break
				}
				if msg, ok := rawMsg.(*redis.Message); ok {
					if uid, parseErr := strconv.ParseInt(strings.TrimSpace(msg.Payload), 10, 64); parseErr == nil && uid > 0 {
						RevokeLocalAuthUser(uid)
					}
				}
			}
			stopClose()
			_ = pubsub.Close()
			if ctx.Err() != nil {
				return
			}
			slog.Warn("auth revoke subscriber disconnected; reconnecting", "backoff", backoff)
			timer := time.NewTimer(backoff)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			backoff = min(backoff*2, maxDelay)
		}
	}()
	return done
}

// CacheLoginToken stores the JWT token for a user in Redis with the given TTL.
// This enables server-side login state tracking and allows forced logout.
// Local L1 is cleared both before and after the Redis write so concurrent
// in-flight authentications that read the previous token cannot repopulate L1.
func CacheLoginToken(ctx context.Context, userID int64, token string, ttl time.Duration) error {
	RevokeLocalAuthUser(userID)
	if RDB == nil {
		return fmt.Errorf("%w: redis not initialized", ErrSessionStoreUnavailable)
	}
	if err := RDB.Set(ctx, loginCacheKey(userID), token, ttl).Err(); err != nil {
		return fmt.Errorf("%w: %v", ErrSessionStoreUnavailable, err)
	}
	RevokeLocalAuthUser(userID)
	PublishAuthRevoke(ctx, userID)
	return nil
}

// GetLoginToken retrieves the cached JWT token for a user.
// Returns ("", redis.Nil) if the key does not exist (login expired).
func GetLoginToken(ctx context.Context, userID int64) (string, error) {
	if RDB == nil {
		return "", fmt.Errorf("%w: redis not initialized", ErrSessionStoreUnavailable)
	}
	val, err := RDB.Get(ctx, loginCacheKey(userID)).Result()
	if err != nil {
		return "", err // redis.Nil means key not found
	}
	return val, nil
}

// LoginDeadline reads the matching session and remaining TTL together.
// WebSocket liveness must not extend the sliding HTTP login window.
func LoginDeadline(ctx context.Context, userID int64, token string) time.Time {
	if RDB == nil || token == "" {
		return time.Time{}
	}
	key := loginCacheKey(userID)
	start := time.Now()
	pipe := RDB.TxPipeline()
	current := pipe.Get(ctx, key)
	ttl := pipe.PTTL(ctx, key)
	if _, err := pipe.Exec(ctx); err != nil || current.Val() != token || ttl.Val() <= 0 {
		return time.Time{}
	}
	return start.Add(ttl.Val())
}

// DeleteLoginToken removes the login cache entry, effectively logging the user out.
// Local L1 is evicted both before and after Redis deletion so concurrent reads
// cannot repopulate stale tokens; if Redis deletion fails, the user is marked
// force-PG so L1 cannot serve stale credentials.
func DeleteLoginToken(ctx context.Context, userID int64) error {
	RevokeLocalAuthUser(userID)
	if RDB == nil {
		MarkAuthForcePG(userID, defaultForcePGWindow)
		return fmt.Errorf("%w: redis not initialized", ErrSessionStoreUnavailable)
	}
	if err := RDB.Del(ctx, loginCacheKey(userID)).Err(); err != nil {
		MarkAuthForcePG(userID, defaultForcePGWindow)
		return fmt.Errorf("%w: %v", ErrSessionStoreUnavailable, err)
	}
	RevokeLocalAuthUser(userID)
	PublishAuthRevoke(ctx, userID)
	return nil
}

// RefreshLoginToken extends the TTL of an existing login cache entry.
func RefreshLoginToken(ctx context.Context, userID int64, ttl time.Duration) error {
	if RDB == nil {
		return fmt.Errorf("%w: redis not initialized", ErrSessionStoreUnavailable)
	}
	ok, err := RDB.Expire(ctx, loginCacheKey(userID), ttl).Result()
	if err != nil {
		return fmt.Errorf("%w: %v", ErrSessionStoreUnavailable, err)
	}
	if !ok {
		return redis.Nil
	}
	return nil
}
