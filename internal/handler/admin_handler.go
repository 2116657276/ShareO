package handler

import (
	"errors"
	"github.com/zhoujianlin/ShareO/internal/middleware"
	"log/slog"
	"net/http"

	"github.com/zhoujianlin/ShareO/internal/model"
	"github.com/zhoujianlin/ShareO/internal/pkg/response"
	"github.com/zhoujianlin/ShareO/internal/repository"
	"github.com/zhoujianlin/ShareO/internal/service"
)

type AdminHandler struct {
	svc          *service.AdminService
	disconnector interface{ DisconnectUser(int64) }
}

func respondAdminMutationError(w http.ResponseWriter, r *http.Request, operation string, err error) {
	if service.IsAdminClientError(err) {
		if errors.Is(err, service.ErrPostNotFound) || errors.Is(err, service.ErrAdminUserNotFound) {
			response.NotFound(w, err.Error())
			return
		}
		response.BadRequest(w, err.Error())
		return
	}
	slog.Warn("admin mutation failed", "operation", operation, "err", err)
	response.InternalError(w, "管理操作暂时无法完成，请稍后重试")
}

func NewAdminHandler(disconnector ...interface{ DisconnectUser(int64) }) *AdminHandler {
	h := &AdminHandler{svc: service.NewAdminService()}
	if len(disconnector) > 0 {
		h.disconnector = disconnector[0]
	}
	return h
}

// --- Dashboard ---

func (h *AdminHandler) Dashboard(w http.ResponseWriter, r *http.Request) {
	stats, err := h.svc.GetDashboardStats()
	if err != nil {
		slog.Warn("admin dashboard lookup failed", "err", err)
		renderHTML(w, r, http.StatusOK, "admin_dashboard.html", userData(r, map[string]any{"Error": "后台数据暂时无法加载，请稍后重试"}))
		return
	}
	renderHTML(w, r, http.StatusOK, "admin_dashboard.html", userData(r, map[string]any{
		"title": "管理后台 - ShareO",
		"Stats": stats,
	}))
}

func (h *AdminHandler) GetStats(w http.ResponseWriter, r *http.Request) {
	stats, err := h.svc.GetDashboardStats()
	if err != nil {
		slog.Warn("admin stats lookup failed", "err", err)
		response.InternalError(w, "后台数据暂时无法加载，请稍后重试")
		return
	}
	response.Success(w, stats)
}

// --- Post Review ---

func (h *AdminHandler) Review(w http.ResponseWriter, r *http.Request) {
	page := getPage(r)
	posts, total, err := h.svc.GetPendingPosts(page, 20)
	if err != nil {
		slog.Warn("admin review lookup failed", "err", err)
		renderHTML(w, r, http.StatusOK, "admin_review.html", userData(r, map[string]any{"Error": "审核列表暂时无法加载，请稍后重试"}))
		return
	}
	renderHTML(w, r, http.StatusOK, "admin_review.html", userData(r, map[string]any{
		"title":      "审核管理 - ShareO",
		"Posts":      posts,
		"Total":      total,
		"Page":       page,
		"TotalPages": calcPages(total, 20),
	}))
}

func (h *AdminHandler) DeletePost(w http.ResponseWriter, r *http.Request) {
	postID := getInt64Param(r, "id")
	adminID := middleware.UserID(r)
	if err := h.svc.DeletePost(postID, adminID); err != nil {
		respondAdminMutationError(w, r, "delete_post", err)
		return
	}
	response.Success(w, nil)
}

func (h *AdminHandler) GetPendingPosts(w http.ResponseWriter, r *http.Request) {
	page, pageSize := getPageSizePair(r, 50)
	posts, total, err := h.svc.GetPendingPosts(page, pageSize)
	if err != nil {
		slog.Warn("admin pending posts lookup failed", "err", err)
		response.InternalError(w, "审核列表暂时无法加载，请稍后重试")
		return
	}
	respondPage(w, page, pageSize, posts, total)
}

func (h *AdminHandler) GetUsers(w http.ResponseWriter, r *http.Request) {
	page, pageSize := getPageSizePair(r, 50)
	role := queryDefault(r, "role", "")
	users, total, err := h.svc.ListUsers(page, pageSize, role, nil)
	if err != nil {
		slog.Warn("admin users lookup failed", "err", err)
		response.InternalError(w, "用户列表暂时无法加载，请稍后重试")
		return
	}
	respondPage(w, page, pageSize, users, total)
}

func (h *AdminHandler) GetLogs(w http.ResponseWriter, r *http.Request) {
	page, pageSize := getPageSizePair(r, 50)
	action := queryDefault(r, "action", "")
	logs, total, err := h.svc.GetLogs(page, pageSize, nil, action)
	if err != nil {
		slog.Warn("admin logs lookup failed", "err", err)
		response.InternalError(w, "系统日志暂时无法加载，请稍后重试")
		return
	}
	respondPage(w, page, pageSize, logs, total)
}

func (h *AdminHandler) ApprovePost(w http.ResponseWriter, r *http.Request) {
	reviewerID := middleware.UserID(r)
	postID := getInt64Param(r, "id")
	// Approve without overwriting review_comment (preserve any previous rejection reason)
	if err := h.svc.ReviewPost(postID, model.StatusApproved, "", reviewerID); err != nil {
		respondAdminMutationError(w, r, "approve_post", err)
		return
	}
	response.Success(w, nil)
}

func (h *AdminHandler) RejectPost(w http.ResponseWriter, r *http.Request) {
	reviewerID := middleware.UserID(r)
	postID := getInt64Param(r, "id")
	var req struct {
		Comment string `json:"comment"`
	}
	if err := bindJSON(r, &req); err != nil {
		response.BadRequest(w, "请求参数格式错误")
		return
	}
	if err := h.svc.ReviewPost(postID, model.StatusRejected, req.Comment, reviewerID); err != nil {
		respondAdminMutationError(w, r, "reject_post", err)
		return
	}
	response.Success(w, nil)
}

// --- User Management ---

func (h *AdminHandler) UsersPage(w http.ResponseWriter, r *http.Request) {
	page := getPage(r)
	role := queryDefault(r, "role", "")
	users, total, err := h.svc.ListUsers(page, 20, role, nil)
	if err != nil {
		slog.Warn("admin users page lookup failed", "err", err)
		renderHTML(w, r, http.StatusOK, "admin_users.html", userData(r, map[string]any{"Error": "用户列表暂时无法加载，请稍后重试"}))
		return
	}
	renderHTML(w, r, http.StatusOK, "admin_users.html", userData(r, map[string]any{
		"title":      "用户管理 - ShareO",
		"Users":      users,
		"Total":      total,
		"Page":       page,
		"TotalPages": calcPages(total, 20),
	}))
}

func (h *AdminHandler) UpdateUserStatus(w http.ResponseWriter, r *http.Request) {
	adminID := middleware.UserID(r)
	userID := getInt64Param(r, "id")
	var req struct {
		Status int8 `json:"status"`
	}
	if err := bindJSON(r, &req); err != nil {
		response.BadRequest(w, "请求参数格式错误")
		return
	}
	if err := h.svc.UpdateUserStatus(adminID, userID, req.Status); err != nil {
		respondAdminMutationError(w, r, "update_user_status", err)
		return
	}
	if err := repository.DeleteLoginToken(r.Context(), userID); err != nil {
		slog.Warn("failed to clear user login cache on status change", "user_id", userID, "status", req.Status, "err", err)
	}
	if req.Status == model.UserStatusBanned && h.disconnector != nil {
		h.disconnector.DisconnectUser(userID)
	}
	response.Success(w, nil)
}

// --- Logs ---

func (h *AdminHandler) LogsPage(w http.ResponseWriter, r *http.Request) {
	page := getPage(r)
	action := queryDefault(r, "action", "")
	logs, total, err := h.svc.GetLogs(page, 20, nil, action)
	if err != nil {
		slog.Warn("admin logs page lookup failed", "err", err)
		renderHTML(w, r, http.StatusOK, "admin_logs.html", userData(r, map[string]any{"Error": "系统日志暂时无法加载，请稍后重试"}))
		return
	}
	renderHTML(w, r, http.StatusOK, "admin_logs.html", userData(r, map[string]any{
		"title":      "系统日志 - ShareO",
		"Logs":       logs,
		"Total":      total,
		"Page":       page,
		"TotalPages": calcPages(total, 20),
	}))
}
