package middleware

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/zhoujianlin/ShareO/internal/pkg/jwt"
	"github.com/zhoujianlin/ShareO/internal/pkg/response"
	"github.com/zhoujianlin/ShareO/internal/repository"
)

var (
	ErrMissingToken       = errors.New("missing token")
	ErrInvalidToken       = errors.New("invalid token")
	ErrExpiredSession     = errors.New("expired session")
	ErrReplacedToken      = errors.New("replaced token")
	ErrSessionUnavailable = errors.New("session store unavailable")
)

var loginTokenLookup func(context.Context, int64) (string, error) = repository.GetLoginToken
var sessionVersionLookup func(context.Context, int64) (int64, error) = repository.NewUserRepo().GetSessionVersion
var loginTokenRefresher func(context.Context, int64, time.Duration) error = repository.RefreshLoginToken
var authNow = time.Now

type requestIdentity struct {
	userID   int64
	username string
	role     string
}

type requestIdentityKey struct{}

func withIdentity(r *http.Request, userID int64, username, role string) *http.Request {
	identity := requestIdentity{
		userID:   userID,
		username: username,
		role:     role,
	}
	return r.WithContext(context.WithValue(r.Context(), requestIdentityKey{}, identity))
}

func identityFromRequest(r *http.Request) requestIdentity {
	identity, _ := r.Context().Value(requestIdentityKey{}).(requestIdentity)
	return identity
}

func UserID(r *http.Request) int64 {
	return identityFromRequest(r).userID
}

func Username(r *http.Request) string {
	return identityFromRequest(r).username
}

func Role(r *http.Request) string {
	return identityFromRequest(r).role
}

// AuthenticateRequest performs the same JWT and Redis-backed session checks
// for HTTP handlers and WebSocket handshakes.
func AuthenticateRequest(r *http.Request, refresh bool) (*jwt.Claims, string, error) {
	token := ""
	if authHeader := r.Header.Get("Authorization"); strings.HasPrefix(authHeader, "Bearer ") {
		token = strings.TrimSpace(strings.TrimPrefix(authHeader, "Bearer "))
	}
	if token == "" {
		if cookie, err := r.Cookie("token"); err == nil {
			token = cookie.Value
		}
	}
	if token == "" {
		return nil, "", ErrMissingToken
	}

	now := authNow()
	if entry, ok := repository.LookupAuthL1(token, now); ok {
		if refresh && shouldRefreshLoginTTL(entry.LastRefreshedAt, now, repository.LoginCacheTTL) {
			if err := loginTokenRefresher(r.Context(), entry.Claims.UserID, repository.LoginCacheTTL); err != nil {
				slog.Warn("failed to refresh login TTL", "user_id", entry.Claims.UserID, "err", err)
				repository.RevokeLocalAuthUser(entry.Claims.UserID)
				return nil, "", ErrSessionUnavailable
			} else {
				repository.MarkAuthL1Refreshed(token, now)
			}
		}
		return entry.Claims, token, nil
	}

	authGen := repository.AuthL1Generation()
	claims, err := jwt.ParseToken(token)
	if err != nil {
		return nil, "", ErrInvalidToken
	}
	cachedToken, err := loginTokenLookup(r.Context(), claims.UserID)
	if err != nil {
		if errors.Is(err, redis.Nil) {
			return nil, "", ErrExpiredSession
		}
		slog.Warn("Redis error checking login cache", "user_id", claims.UserID, "err", err)
		return nil, "", ErrSessionUnavailable
	}
	if cachedToken != token {
		return nil, "", ErrReplacedToken
	}
	currentVersion, err := sessionVersionLookup(r.Context(), claims.UserID)
	if err != nil {
		slog.Warn("database error checking session version", "user_id", claims.UserID, "err", err)
		return nil, "", ErrSessionUnavailable
	}
	if currentVersion <= 0 || claims.SessionVersion != currentVersion {
		return nil, "", ErrReplacedToken
	}
	var refreshedAt time.Time
	if refresh {
		if err := loginTokenRefresher(r.Context(), claims.UserID, repository.LoginCacheTTL); err != nil {
			slog.Warn("failed to refresh login TTL", "user_id", claims.UserID, "err", err)
			if errors.Is(err, redis.Nil) {
				return nil, "", ErrExpiredSession
			}
			return nil, "", ErrSessionUnavailable
		} else {
			refreshedAt = now
		}
	}
	repository.PutAuthL1IfUnchanged(authGen, token, claims, currentVersion, refreshedAt, now)
	return claims, token, nil
}

func shouldRefreshLoginTTL(lastRefreshedAt, now time.Time, ttl time.Duration) bool {
	if ttl <= 0 {
		return false
	}
	if lastRefreshedAt.IsZero() {
		return true
	}
	return now.Sub(lastRefreshedAt) >= ttl/3
}

// isWebRequest returns true if the request is a browser page visit (not an API call).
func isWebRequest(r *http.Request) bool {
	return !strings.HasPrefix(r.URL.Path, "/api/")
}

func AuthRequired() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			claims, _, err := AuthenticateRequest(r, true)
			if err != nil {
				if errors.Is(err, ErrSessionUnavailable) {
					if isWebRequest(r) {
						w.Header().Set("Content-Type", "text/plain; charset=utf-8")
						w.WriteHeader(http.StatusServiceUnavailable)
						_, _ = w.Write([]byte("登录服务暂时不可用，请稍后重试"))
					} else {
						response.Error(w, http.StatusServiceUnavailable, response.ErrCodeInternal, "登录服务暂时不可用，请稍后重试")
					}
					return
				}
				if isWebRequest(r) {
					secure := os.Getenv("SHAREO_COOKIE_SECURE")
					http.SetCookie(w, &http.Cookie{
						Name:     "token",
						Path:     "/",
						MaxAge:   -1,
						HttpOnly: true,
						Secure:   secure == "true" || secure == "1",
						SameSite: http.SameSiteLaxMode,
					})
					http.Redirect(w, r, "/login", http.StatusFound)
				} else {
					message := "token无效或已过期"
					if errors.Is(err, ErrMissingToken) {
						message = "请先登录"
					} else if errors.Is(err, ErrReplacedToken) {
						message = "账号已在其他设备登录，请重新登录"
					} else if errors.Is(err, ErrExpiredSession) {
						message = "登录已过期，请重新登录"
					}
					response.Unauthorized(w, message)
				}
				return
			}

			next.ServeHTTP(w, withIdentity(r, claims.UserID, claims.Username, claims.Role))
		})
	}
}

func AdminRequired() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if Role(r) != "admin" {
				if isWebRequest(r) {
					http.Redirect(w, r, "/", http.StatusFound)
				} else {
					response.Forbidden(w, "需要管理员权限")
				}
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// OptionalAuth tries to authenticate the request via AuthenticateRequest but falls back to anonymous on failure
func OptionalAuth() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			claims, _, err := AuthenticateRequest(r, false)
			if err != nil {
				next.ServeHTTP(w, withIdentity(r, 0, "", ""))
				return
			}

			next.ServeHTTP(w, withIdentity(r, claims.UserID, claims.Username, claims.Role))
		})
	}
}

// RedirectIfAuth redirects to home if already logged in (for login/register pages)
func RedirectIfAuth() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			claims, _, err := AuthenticateRequest(r, false)
			if err == nil && claims.UserID > 0 {
				http.Redirect(w, r, "/", http.StatusFound)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}
