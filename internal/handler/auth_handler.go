package handler

import (
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"os"

	"github.com/zhoujianlin/ShareO/internal/middleware"
	"github.com/zhoujianlin/ShareO/internal/pkg/jwt"
	"github.com/zhoujianlin/ShareO/internal/pkg/response"
	"github.com/zhoujianlin/ShareO/internal/repository"
	"github.com/zhoujianlin/ShareO/internal/service"
)

func cookieSecure(mode string) bool {
	switch os.Getenv("SHAREO_COOKIE_SECURE") {
	case "false", "0":
		return false
	case "true", "1":
		return true
	default:
		return mode == "release"
	}
}

type AuthHandler struct {
	svc          *service.AuthService
	mode         string
	disconnector interface{ DisconnectUser(int64) }
}

func NewAuthHandler(mode string, disconnector ...interface{ DisconnectUser(int64) }) *AuthHandler {
	h := &AuthHandler{svc: service.NewAuthService(), mode: mode}
	if len(disconnector) > 0 {
		h.disconnector = disconnector[0]
	}
	return h
}

func (h *AuthHandler) disconnectUser(userID int64) {
	if h.disconnector != nil && userID > 0 {
		h.disconnector.DisconnectUser(userID)
	}
}

const registrationSessionUnavailableMessage = "账号已创建，登录服务暂不可用，请稍后直接登录"

func (h *AuthHandler) Register(w http.ResponseWriter, r *http.Request) {
	var req service.RegisterReq
	if err := bindJSON(r, &req); err != nil {
		response.BadRequest(w, "请求参数格式错误")
		return
	}
	resp, err := h.svc.Register(req)
	if err != nil {
		if errors.Is(err, service.ErrRegistrationSessionUnavailable) {
			response.Error(w, http.StatusServiceUnavailable, response.ErrCodeInternal, registrationSessionUnavailableMessage)
			return
		}
		if service.IsAuthClientError(err) {
			response.BadRequest(w, err.Error())
		} else {
			slog.Warn("registration failed", "err", err)
			response.InternalError(w, "注册暂时无法完成，请稍后重试")
		}
		return
	}
	// Set cookie for web
	http.SetCookie(w, &http.Cookie{
		Name:     "token",
		Value:    resp.Token,
		Path:     "/",
		MaxAge:   int(jwt.ExpireDuration().Seconds()),
		HttpOnly: true,
		Secure:   cookieSecure(h.mode),
		SameSite: http.SameSiteLaxMode,
	})
	response.Success(w, resp)
}

func (h *AuthHandler) Login(w http.ResponseWriter, r *http.Request) {
	var req service.LoginReq
	if err := bindJSON(r, &req); err != nil {
		response.BadRequest(w, "请求参数格式错误")
		return
	}
	resp, err := h.svc.Login(req)
	if err != nil {
		if errors.Is(err, service.ErrAuthSessionUnavailable) {
			response.Error(w, http.StatusServiceUnavailable, response.ErrCodeInternal, "登录服务暂不可用，请稍后重试")
			return
		}
		if service.IsAuthClientError(err) {
			response.BadRequest(w, err.Error())
		} else {
			slog.Warn("login failed", "err", err)
			response.InternalError(w, "登录暂时无法完成，请稍后重试")
		}
		return
	}
	// Replacing the Redis session must also revoke old live sockets; otherwise
	// an old browser tab can continue receiving private messages.
	h.disconnectUser(resp.User.ID)
	http.SetCookie(w, &http.Cookie{
		Name:     "token",
		Value:    resp.Token,
		Path:     "/",
		MaxAge:   int(jwt.ExpireDuration().Seconds()),
		HttpOnly: true,
		Secure:   cookieSecure(h.mode),
		SameSite: http.SameSiteLaxMode,
	})
	response.Success(w, resp)
}

func (h *AuthHandler) Logout(w http.ResponseWriter, r *http.Request) {
	// Delete login cache to immediately invalidate the session
	userID := middleware.UserID(r)
	if userID > 0 {
		if err := h.svc.RevokeSessions(userID); err != nil {
			slog.Warn("failed to persist logout revocation", "user_id", userID, "err", err)
			response.InternalError(w, "退出登录暂时无法完成，请稍后重试")
			return
		}
		if err := repository.DeleteLoginToken(r.Context(), userID); err != nil {
			slog.Warn("failed to delete login cache", "user_id", userID, "err", err)
		}
		h.disconnectUser(userID)
	}
	http.SetCookie(w, &http.Cookie{
		Name:     "token",
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   cookieSecure(h.mode),
		SameSite: http.SameSiteLaxMode,
	})
	response.Success(w, nil)
}

func (h *AuthHandler) Me(w http.ResponseWriter, r *http.Request) {
	userID := middleware.UserID(r)
	user, err := h.svc.GetProfile(userID)
	if err != nil {
		slog.Warn("profile lookup failed", "user_id", userID, "err", err)
		response.InternalError(w, "个人资料暂时无法加载，请稍后重试")
		return
	}
	response.Success(w, user)
}

func (h *AuthHandler) UpdateProfile(w http.ResponseWriter, r *http.Request) {
	userID := middleware.UserID(r)
	var req struct {
		AvatarURL string `json:"avatar_url"`
		Bio       string `json:"bio"`
		Email     string `json:"email"`
	}
	if err := bindJSON(r, &req); err != nil {
		response.BadRequest(w, "请求参数格式错误")
		return
	}
	if err := h.svc.UpdateProfile(userID, req.AvatarURL, req.Bio, req.Email); err != nil {
		slog.Warn("profile update failed", "user_id", userID, "err", err)
		response.InternalError(w, "个人资料暂时无法保存，请稍后重试")
		return
	}
	response.Success(w, nil)
}

// --- Web page handlers ---

func (h *AuthHandler) LoginPage(w http.ResponseWriter, r *http.Request) {
	renderHTML(w, r, http.StatusOK, "login.html", userData(r, map[string]any{"title": "登录 - ShareO"}))
}

func (h *AuthHandler) RegisterPage(w http.ResponseWriter, r *http.Request) {
	renderHTML(w, r, http.StatusOK, "register.html", userData(r, map[string]any{"title": "注册 - ShareO"}))
}

// handle web form login
func (h *AuthHandler) WebLogin(w http.ResponseWriter, r *http.Request) {
	username := postForm(r, "username")
	password := postForm(r, "password")
	resp, err := h.svc.Login(service.LoginReq{Username: username, Password: password})
	if err != nil {
		status := http.StatusOK
		if errors.Is(err, service.ErrAuthSessionUnavailable) {
			status = http.StatusServiceUnavailable
		}
		message := "登录暂时无法完成，请稍后重试"
		if service.IsAuthClientError(err) {
			message = err.Error()
		} else {
			slog.Warn("web login failed", "err", err)
		}
		renderHTML(w, r, status, "login.html", userData(r, map[string]any{"title": "登录 - ShareO", "Error": message}))
		return
	}
	h.disconnectUser(resp.User.ID)
	http.SetCookie(w, &http.Cookie{
		Name:     "token",
		Value:    resp.Token,
		Path:     "/",
		MaxAge:   int(jwt.ExpireDuration().Seconds()),
		HttpOnly: true,
		Secure:   cookieSecure(h.mode),
		SameSite: http.SameSiteLaxMode,
	})
	if resp.User.Role == "admin" {
		http.Redirect(w, r, "/admin", http.StatusFound)
	} else {
		http.Redirect(w, r, "/home", http.StatusFound)
	}
}

func (h *AuthHandler) WebRegister(w http.ResponseWriter, r *http.Request) {
	username := postForm(r, "username")
	password := postForm(r, "password")
	email := postForm(r, "email")
	resp, err := h.svc.Register(service.RegisterReq{Username: username, Password: password, Email: email})
	if err != nil {
		status := http.StatusOK
		message := "注册暂时无法完成，请稍后重试"
		if errors.Is(err, service.ErrRegistrationSessionUnavailable) {
			status = http.StatusServiceUnavailable
			message = registrationSessionUnavailableMessage
		} else if service.IsAuthClientError(err) {
			message = err.Error()
		} else {
			slog.Warn("web registration failed", "err", err)
		}
		renderHTML(w, r, status, "register.html", userData(r, map[string]any{"title": "注册 - ShareO", "Error": message}))
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     "token",
		Value:    resp.Token,
		Path:     "/",
		MaxAge:   int(jwt.ExpireDuration().Seconds()),
		HttpOnly: true,
		Secure:   cookieSecure(h.mode),
		SameSite: http.SameSiteLaxMode,
	})
	http.Redirect(w, r, "/home", http.StatusFound)
}

func (h *AuthHandler) SettingsPage(w http.ResponseWriter, r *http.Request) {
	userID := middleware.UserID(r)
	user, err := h.svc.GetProfile(userID)
	email, bio := "", ""
	if err == nil && user != nil {
		email = user.Email
		bio = user.Bio
	}
	renderHTML(w, r, http.StatusOK, "settings.html", userData(r, map[string]any{
		"title": "设置 - ShareO",
		"Email": email,
		"Bio":   bio,
	}))
}

func (h *AuthHandler) WebSettings(w http.ResponseWriter, r *http.Request) {
	userID := middleware.UserID(r)
	email := postForm(r, "email")
	bio := postForm(r, "bio")
	if err := h.svc.UpdateProfileWeb(userID, email, bio); err != nil {
		slog.Warn("web profile update failed", "user_id", userID, "err", err)
		renderHTML(w, r, http.StatusOK, "settings.html", userData(r, map[string]any{
			"title": "设置 - ShareO",
			"Email": email, "Bio": bio,
			"Error": "保存失败，请稍后重试",
		}))
		return
	}
	// Re-fetch profile to show updated values
	user, err := h.svc.GetProfile(userID)
	userEmail, userBio := email, bio
	if err == nil && user != nil {
		userEmail = user.Email
		userBio = user.Bio
	}
	renderHTML(w, r, http.StatusOK, "settings.html", userData(r, map[string]any{
		"title":   "设置 - ShareO",
		"Email":   userEmail,
		"Bio":     userBio,
		"Success": "设置已保存",
	}))
}

func (h *AuthHandler) WebLogout(w http.ResponseWriter, r *http.Request) {
	// Delete login cache to immediately invalidate the session
	userID := middleware.UserID(r)
	if userID > 0 {
		if err := h.svc.RevokeSessions(userID); err != nil {
			slog.Warn("failed to persist web logout revocation", "user_id", userID, "err", err)
			renderHTML(w, r, http.StatusServiceUnavailable, "settings.html", userData(r, map[string]any{
				"title": "设置 - ShareO", "Error": "退出登录暂时无法完成，请稍后重试",
			}))
			return
		}
		if err := repository.DeleteLoginToken(r.Context(), userID); err != nil {
			slog.Warn("failed to delete login cache on web logout", "user_id", userID, "err", err)
		}
		h.disconnectUser(userID)
	}
	http.SetCookie(w, &http.Cookie{
		Name:     "token",
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   cookieSecure(h.mode),
		SameSite: http.SameSiteLaxMode,
	})
	http.Redirect(w, r, "/login", http.StatusFound)
}

// ChangePassword handles API password change (JSON).
func (h *AuthHandler) ChangePassword(w http.ResponseWriter, r *http.Request) {
	userID := middleware.UserID(r)
	var req struct {
		OldPassword string `json:"old_password" binding:"required"`
		NewPassword string `json:"new_password" binding:"required,min=6"`
	}
	if err := bindJSON(r, &req); err != nil {
		response.BadRequest(w, "请求参数格式错误")
		return
	}
	if err := h.svc.ChangePassword(userID, req.OldPassword, req.NewPassword); err != nil {
		if service.IsAuthClientError(err) {
			response.BadRequest(w, err.Error())
		} else {
			slog.Warn("password change failed", "user_id", userID, "err", err)
			response.InternalError(w, "密码暂时无法修改，请稍后重试")
		}
		return
	}
	h.disconnectUser(userID)
	response.Success(w, nil)
}

// WebChangePassword handles Web form password change.
func (h *AuthHandler) WebChangePassword(w http.ResponseWriter, r *http.Request) {
	userID := middleware.UserID(r)
	oldPassword := postForm(r, "old_password")
	newPassword := postForm(r, "new_password")
	if err := h.svc.ChangePassword(userID, oldPassword, newPassword); err != nil {
		message := "密码暂时无法修改，请稍后重试"
		if service.IsAuthClientError(err) {
			message = "密码修改失败: " + err.Error()
		} else {
			slog.Warn("web password change failed", "user_id", userID, "err", err)
		}
		renderHTML(w, r, http.StatusOK, "settings.html", userData(r, map[string]any{
			"title": "设置 - ShareO",
			"Error": message,
		}))
		return
	}
	h.disconnectUser(userID)
	// Force re-login: clear cookie and redirect
	http.SetCookie(w, &http.Cookie{
		Name: "token", Value: "", Path: "/", MaxAge: -1,
		HttpOnly: true, Secure: cookieSecure(h.mode), SameSite: http.SameSiteLaxMode,
	})
	http.Redirect(w, r, "/login?message="+url.QueryEscape("密码已修改，请重新登录"), http.StatusFound)
}
