package handler

import (
	"github.com/zhoujianlin/ShareO/internal/middleware"
	"log/slog"
	"net/http"
	"strconv"

	"github.com/zhoujianlin/ShareO/internal/pkg/response"
	"github.com/zhoujianlin/ShareO/internal/service"
)

type NotificationHandler struct {
	svc *service.NotificationService
}

func NewNotificationHandler() *NotificationHandler {
	return &NotificationHandler{svc: service.NewNotificationService()}
}

func (h *NotificationHandler) List(w http.ResponseWriter, r *http.Request) {
	userID := middleware.UserID(r)
	page, _ := strconv.Atoi(queryDefault(r, "page", "1"))
	pageSize, _ := strconv.Atoi(queryDefault(r, "page_size", "20"))
	unreadOnly := r.URL.Query().Get("unread_only") == "true"

	list, total, err := h.svc.List(userID, unreadOnly, page, pageSize)
	if err != nil {
		slog.Warn("notification list failed", "user_id", userID, "err", err)
		response.InternalError(w, "通知暂时无法加载，请稍后重试")
		return
	}
	response.Success(w, response.PageResponse{
		List: service.ToPublicNotifications(list), Total: total, Page: page, PageSize: pageSize,
	})
}

func (h *NotificationHandler) MarkRead(w http.ResponseWriter, r *http.Request) {
	userID := middleware.UserID(r)
	notifID := getInt64Param(r, "id")
	if err := h.svc.MarkRead(notifID, userID); err != nil {
		slog.Warn("notification read failed", "user_id", userID, "notification_id", notifID, "err", err)
		response.InternalError(w, "通知暂时无法更新，请稍后重试")
		return
	}
	response.Success(w, nil)
}

func (h *NotificationHandler) MarkAllRead(w http.ResponseWriter, r *http.Request) {
	userID := middleware.UserID(r)
	if err := h.svc.MarkAllRead(userID); err != nil {
		slog.Warn("notifications read-all failed", "user_id", userID, "err", err)
		response.InternalError(w, "通知暂时无法更新，请稍后重试")
		return
	}
	response.Success(w, nil)
}

func (h *NotificationHandler) UnreadCount(w http.ResponseWriter, r *http.Request) {
	userID := middleware.UserID(r)
	count, commentCount := h.svc.UnreadCounts(userID)
	response.Success(w, map[string]any{"count": count, "comment_count": commentCount})
}

func (h *NotificationHandler) NotificationsPage(w http.ResponseWriter, r *http.Request) {
	renderHTML(w, r, http.StatusOK, "notifications.html", userData(r, map[string]any{
		"title": "通知 - ShareO",
	}))
}
