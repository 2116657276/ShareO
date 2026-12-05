package handler

import (
	"errors"
	"github.com/zhoujianlin/ShareO/internal/middleware"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/zhoujianlin/ShareO/internal/pkg/response"
	"github.com/zhoujianlin/ShareO/internal/service"
)

type FeedHandler struct {
	svc *service.FeedService
}

func NewFeedHandler() *FeedHandler { return &FeedHandler{svc: service.NewFeedService()} }

func normalizeFeedSort(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "hot":
		return "hot"
	default:
		return "latest"
	}
}

func (h *FeedHandler) Search(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if q == "" || utf8.RuneCountInString(q) > 200 {
		response.BadRequest(w, "搜索内容长度必须为 1-200 个字符")
		return
	}
	page, pageSize := getPageSizePair(r, 12)
	currentUserID := middleware.UserID(r)

	posts, total, err := h.svc.Search(r.Context(), q, page, pageSize, currentUserID)
	if err != nil {
		if errors.Is(err, service.ErrAISearchBusy) {
			response.Error(w, http.StatusTooManyRequests, response.ErrCodeRateLimit, "搜索请求较多，请稍后再试")
			return
		}
		if errors.Is(err, service.ErrPostSearchUnavailable) {
			response.Error(w, http.StatusServiceUnavailable, response.ErrCodeInternal, "搜索暂不可用")
			return
		}
		response.InternalError(w, "搜索失败，请稍后重试")
		return
	}
	respondPage(w, page, pageSize, service.ToPublicPosts(posts), total)
}

func (h *FeedHandler) GetFeed(w http.ResponseWriter, r *http.Request) {
	var req service.FeedReq
	if err := bindFeedQuery(r, &req); err != nil {
		response.BadRequest(w, "分页参数格式错误")
		return
	}
	currentUserID := middleware.UserID(r)
	posts, total, err := h.svc.GetFeed(req, currentUserID)
	if err != nil {
		slog.Warn("feed lookup failed", "user_id", currentUserID, "err", err)
		response.InternalError(w, "动态暂时无法加载，请稍后重试")
		return
	}
	pageSize := req.PageSize
	if pageSize <= 0 {
		pageSize = 20
	}
	totalPages := (int(total) + pageSize - 1) / pageSize

	response.Success(w, response.PageResponse{
		List:       service.ToPublicPosts(posts),
		Total:      total,
		Page:       req.Page,
		PageSize:   pageSize,
		TotalPages: totalPages,
	})
}

func (h *FeedHandler) GetFollowingFeed(w http.ResponseWriter, r *http.Request) {
	var req service.FeedReq
	if err := bindFeedQuery(r, &req); err != nil {
		response.BadRequest(w, "分页参数格式错误")
		return
	}
	posts, total, err := h.svc.GetFollowingFeed(req, middleware.UserID(r))
	if err != nil {
		response.InternalError(w, "关注动态加载失败，请稍后重试")
		return
	}
	pageSize := req.PageSize
	if pageSize <= 0 || pageSize > 50 {
		pageSize = 20
	}
	page := req.Page
	if page <= 0 {
		page = 1
	}
	response.Success(w, response.PageResponse{
		List: service.ToPublicPosts(posts), Total: total, Page: page, PageSize: pageSize,
		TotalPages: (int(total) + pageSize - 1) / pageSize,
	})
}

func (h *FeedHandler) HomePage(w http.ResponseWriter, r *http.Request) {
	currentUserID := middleware.UserID(r)
	sortBy := normalizeFeedSort(queryDefault(r, "sort", "latest"))
	page, _ := strconv.Atoi(queryDefault(r, "page", "1"))
	if page <= 0 {
		page = 1
	}

	req := service.FeedReq{
		Sort:     sortBy,
		Page:     page,
		PageSize: 12,
	}

	posts, total, err := h.svc.GetFeed(req, currentUserID)
	if err != nil {
		slog.Warn("home feed lookup failed", "user_id", currentUserID, "err", err)
		renderHTML(w, r, http.StatusOK, "feed.html", userData(r, map[string]any{
			"title": "ShareO - 发现美好",
			"Error": "动态暂时无法加载，请稍后重试",
		}))
		return
	}

	totalPages := (int(total) + 11) / 12

	renderHTML(w, r, http.StatusOK, "feed.html", userData(r, map[string]any{
		"title":      "ShareO - 发现美好",
		"Posts":      service.ToPublicPosts(posts),
		"Total":      total,
		"Page":       page,
		"TotalPages": totalPages,
		"Sort":       sortBy,
	}))
}
