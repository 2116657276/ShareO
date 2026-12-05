package middleware

import (
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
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

func ClientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}
