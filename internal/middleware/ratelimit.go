package middleware

import (
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/zhoujianlin/ShareO/internal/config"
	"github.com/zhoujianlin/ShareO/internal/pkg/response"
	"github.com/zhoujianlin/ShareO/internal/repository"
)

// setExpireScript atomically increments a key and sets expiry on first creation.
var setExpireScript = redis.NewScript(`
	local c = redis.call('INCR', KEYS[1])
	if c == 1 then
		redis.call('EXPIRE', KEYS[1], ARGV[1])
	end
	return c
`)

// RateLimit returns a middleware that limits requests per IP+endpoint using Redis.
// maxRequests: max requests allowed within the window
// window: fixed window (INCR + EXPIRE)
func RateLimit(maxRequests int, window time.Duration) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			key := "ratelimit:" + rateLimitIdentity(r) + ":" + r.URL.Path

			// Fail-open when Redis is not initialized or unavailable
			if repository.RDB == nil {
				slog.Warn("Redis not initialized, rate limiting disabled (fail-open)")
				next.ServeHTTP(w, r)
				return
			}

			count, err := setExpireScript.Run(r.Context(), repository.RDB, []string{key}, int(window.Seconds())).Int64()
			if err != nil {
				// Redis error: allow request to pass through (fail-open)
				slog.Warn("Redis error in rate limiter (fail-open)", "err", err)
				next.ServeHTTP(w, r)
				return
			}

			if count > int64(maxRequests) {
				response.JSON(w, http.StatusTooManyRequests, response.Response{
					Code:    response.ErrCodeRateLimit,
					Message: "请求过于频繁，请稍后再试",
				})
				return
			}

			next.ServeHTTP(w, r)
		})
	}
}

func rateLimitIdentity(r *http.Request) string {
	if userID := UserID(r); userID > 0 {
		return "user:" + strconv.FormatInt(userID, 10)
	}
	return "ip:" + ClientIP(r)
}

var trustedProxyPrefixes atomic.Pointer[[]netip.Prefix]

// SetTrustedProxies replaces the proxy allowlist after all entries are validated.
func SetTrustedProxies(values []string) error {
	prefixes := make([]netip.Prefix, 0, len(values))
	for _, value := range values {
		prefix, err := config.ParseTrustedProxy(value)
		if err != nil {
			return err
		}
		prefixes = append(prefixes, prefix)
	}
	trustedProxyPrefixes.Store(&prefixes)
	return nil
}

func ClientIP(r *http.Request) string {
	peer, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		peer = r.RemoteAddr
	}
	prefixes := trustedProxyPrefixes.Load()
	if prefixes == nil || len(*prefixes) == 0 {
		return peer
	}
	addr, err := netip.ParseAddr(peer)
	if err != nil || !isTrustedProxy(addr.WithZone(""), *prefixes) {
		return peer
	}

	// Proxies append to the right of the chain. Entries before the first
	// untrusted hop can have been supplied by that hop.
	forwarded := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
	for i := len(forwarded) - 1; i >= 0; i-- {
		addr, err := netip.ParseAddr(strings.TrimSpace(forwarded[i]))
		if err == nil && addr.Zone() == "" && !isTrustedProxy(addr, *prefixes) {
			return addr.Unmap().String()
		}
	}
	if addr, err := netip.ParseAddr(strings.TrimSpace(r.Header.Get("X-Real-IP"))); err == nil && addr.Zone() == "" {
		return addr.Unmap().String()
	}
	return peer
}

func isTrustedProxy(addr netip.Addr, prefixes []netip.Prefix) bool {
	unmapped := addr.Unmap()
	for _, prefix := range prefixes {
		if prefix.Contains(addr) || prefix.Contains(unmapped) {
			return true
		}
	}
	return false
}
