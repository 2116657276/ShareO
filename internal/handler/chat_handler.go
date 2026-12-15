package handler

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/gorilla/websocket"
	"github.com/zhoujianlin/ShareO/internal/middleware"
	"github.com/zhoujianlin/ShareO/internal/model"
	"github.com/zhoujianlin/ShareO/internal/pkg/response"
	"github.com/zhoujianlin/ShareO/internal/repository"
	"github.com/zhoujianlin/ShareO/internal/service"
	"github.com/zhoujianlin/ShareO/internal/ws"
)

type ChatHandler struct {
	chatSvc       *service.ChatService
	hub           *ws.Hub
	trustedOrigin map[string]struct{}
}

func NewChatHandler(chatSvc *service.ChatService, hub *ws.Hub, trustedOrigins []string) *ChatHandler {
	origins := make(map[string]struct{}, len(trustedOrigins))
	for _, origin := range trustedOrigins {
		origin = strings.TrimRight(strings.TrimSpace(origin), "/")
		if origin != "" {
			origins[origin] = struct{}{}
		}
	}
	return &ChatHandler{chatSvc: chatSvc, hub: hub, trustedOrigin: origins}
}

func (h *ChatHandler) originAllowed(r *http.Request) bool {
	origin := strings.TrimRight(r.Header.Get("Origin"), "/")
	if origin == "" {
		return true
	}
	parsed, err := url.Parse(origin)
	expectedScheme := "http"
	if r.TLS != nil {
		expectedScheme = "https"
	}
	if err == nil && strings.EqualFold(parsed.Scheme, expectedScheme) && strings.EqualFold(parsed.Host, r.Host) {
		return true
	}
	_, ok := h.trustedOrigin[origin]
	return ok
}

func (h *ChatHandler) ServeWS(w http.ResponseWriter, r *http.Request) {
	claims, token, err := middleware.AuthenticateRequest(r, true)
	if err != nil || claims.ExpiresAt == nil || !time.Now().Before(claims.ExpiresAt.Time) {
		response.Unauthorized(w, "登录已失效，请重新登录")
		return
	}
	if err := h.chatSvc.ValidateUser(r.Context(), claims.UserID); err != nil {
		response.Unauthorized(w, "账号不可用，请重新登录")
		return
	}
	upgrader := websocket.Upgrader{
		ReadBufferSize: 1024, WriteBufferSize: 1024, CheckOrigin: h.originAllowed,
	}
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		slog.Warn("websocket upgrade failed", "user_id", claims.UserID, "err", err)
		return
	}
	pulse := func(userID int64) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := h.chatSvc.SetUserOnline(ctx, userID); err != nil {
			slog.Warn("failed to refresh websocket presence", "user_id", userID, "err", err)
		}
	}
	offline := func(userID int64) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := h.chatSvc.SetUserOffline(ctx, userID); err != nil {
			slog.Warn("failed to clear websocket presence", "user_id", userID, "err", err)
		}
	}
	deadline := func() time.Time {
		if !time.Now().Before(claims.ExpiresAt.Time) {
			return time.Time{}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		loginEnd := repository.LoginDeadline(ctx, claims.UserID, token)
		if loginEnd.Before(claims.ExpiresAt.Time) {
			return loginEnd
		}
		return claims.ExpiresAt.Time
	}
	client := ws.NewClient(h.hub, conn, claims.UserID, deadline, pulse, offline)
	client.Start()
}

func (h *ChatHandler) ListConversations(w http.ResponseWriter, r *http.Request) {
	jsonBytes, gzipBytes, err := h.chatSvc.ListConversationsEncoded(r.Context(), middleware.UserID(r))
	if err != nil {
		handleChatError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if len(gzipBytes) > 0 && strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Add("Vary", "Accept-Encoding")
		w.Header().Set("Content-Length", strconv.Itoa(len(gzipBytes)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(gzipBytes)
		return
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(jsonBytes)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(jsonBytes)
}

func (h *ChatHandler) CreateConversation(w http.ResponseWriter, r *http.Request) {
	userID := middleware.UserID(r)
	var req struct {
		UserID int64 `json:"user_id" binding:"required"`
	}
	if err := bindJSON(r, &req); err != nil {
		response.BadRequest(w, "请求格式无效")
		return
	}
	conversation, err := h.chatSvc.EnsureDM(r.Context(), userID, req.UserID)
	if err != nil {
		handleChatError(w, err)
		return
	}
	response.Success(w, service.ToPublicConversationModel(conversation))
}

func (h *ChatHandler) GetMessages(w http.ResponseWriter, r *http.Request) {
	convID := getInt64Param(r, "id")
	beforeID, ok := parsePositiveQuery(r, "before_id")
	if !ok {
		response.BadRequest(w, "before_id 必须为正整数")
		return
	}
	afterID, ok := parsePositiveQuery(r, "after_id")
	if !ok {
		response.BadRequest(w, "after_id 必须为正整数")
		return
	}
	limit := 30
	if raw := r.URL.Query().Get("limit"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed <= 0 || parsed > 100 {
			response.BadRequest(w, "limit 必须为 1-100 的整数")
			return
		}
		limit = parsed
	}
	messages, err := h.chatSvc.GetMessages(
		r.Context(), convID, middleware.UserID(r), beforeID, afterID, limit,
	)
	if err != nil {
		handleChatError(w, err)
		return
	}
	response.Success(w, map[string]any{"messages": service.ToPublicMessages(messages), "has_more": afterID == 0 && len(messages) >= limit})
}

func (h *ChatHandler) SendMessage(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Content string       `json:"content" binding:"required"`
		AIMode  model.AIMode `json:"ai_mode"`
	}
	if err := bindJSON(r, &req); err != nil {
		response.BadRequest(w, "消息内容不能为空")
		return
	}
	message, err := h.chatSvc.SendMessage(
		r.Context(), middleware.UserID(r), getInt64Param(r, "id"), req.Content, req.AIMode,
	)
	if err != nil {
		handleChatError(w, err)
		return
	}
	response.Success(w, service.ToPublicMessage(message))
}

func (h *ChatHandler) MarkRead(w http.ResponseWriter, r *http.Request) {
	var req struct {
		MessageID int64 `json:"message_id" binding:"required"`
	}
	if err := bindJSON(r, &req); err != nil {
		response.BadRequest(w, "消息 ID 无效")
		return
	}
	if err := h.chatSvc.MarkRead(
		r.Context(), getInt64Param(r, "id"), middleware.UserID(r), req.MessageID,
	); err != nil {
		handleChatError(w, err)
		return
	}
	response.Success(w, nil)
}

func (h *ChatHandler) UnreadCount(w http.ResponseWriter, r *http.Request) {
	count, err := h.chatSvc.UnreadCount(r.Context(), middleware.UserID(r))
	if err != nil {
		handleChatError(w, err)
		return
	}
	response.Success(w, map[string]any{"total": count})
}

func (h *ChatHandler) SearchUsers(w http.ResponseWriter, r *http.Request) {
	limit := 0
	if raw := r.URL.Query().Get("limit"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed <= 0 {
			response.BadRequest(w, "limit 必须为正整数")
			return
		}
		limit = parsed
	}
	users, err := h.chatSvc.SearchUsers(
		r.Context(), r.URL.Query().Get("q"), middleware.UserID(r), limit,
	)
	if err != nil {
		handleChatError(w, err)
		return
	}
	response.Success(w, service.ToPublicUsers(users))
}

func parsePositiveQuery(r *http.Request, name string) (int64, bool) {
	raw := r.URL.Query().Get(name)
	if raw == "" {
		return 0, true
	}
	value, err := strconv.ParseInt(raw, 10, 64)
	return value, err == nil && value > 0
}

func (h *ChatHandler) ChatPage(w http.ResponseWriter, r *http.Request) {
	renderHTML(w, r, http.StatusOK, "chat.html", userData(r, map[string]any{"title": "消息 - ShareO"}))
}

func handleChatError(w http.ResponseWriter, err error) {
	message := "操作失败"
	if _, detail, ok := strings.Cut(err.Error(), ": "); ok {
		message = detail
	}
	switch {
	case errors.Is(err, service.ErrChatCapacity):
		response.Error(w, http.StatusTooManyRequests, response.ErrCodeRateLimit, message)
	case errors.Is(err, service.ErrChatInvalid):
		response.BadRequest(w, message)
	case errors.Is(err, service.ErrChatForbidden):
		response.Forbidden(w, message)
	case errors.Is(err, service.ErrChatNotFound):
		response.NotFound(w, message)
	case errors.Is(err, service.ErrChatConflict):
		response.Conflict(w, message)
	default:
		slog.Error("chat operation failed", "err", err)
		response.InternalError(w, "聊天服务暂时不可用")
	}
}
