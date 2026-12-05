package handler

import (
	"errors"
	"github.com/go-chi/chi/v5"
	"github.com/zhoujianlin/ShareO/internal/middleware"
	"log/slog"
	"net/http"
	"strings"

	"github.com/zhoujianlin/ShareO/internal/pkg/response"
	"github.com/zhoujianlin/ShareO/internal/service"
)

type PostHandler struct {
	svc *service.PostService
}

func NewPostHandler() *PostHandler { return &PostHandler{svc: service.NewPostService()} }

func (h *PostHandler) Create(w http.ResponseWriter, r *http.Request) {
	userID := middleware.UserID(r)
	var req service.CreatePostReq
	if err := bindJSON(r, &req); err != nil {
		response.BadRequest(w, "请求参数格式错误")
		return
	}
	post, err := h.svc.Create(r.Context(), userID, req)
	if err != nil {
		if errors.Is(err, service.ErrPostInvalid) {
			response.BadRequest(w, "帖子内容或图片参数无效")
		} else {
			slog.Warn("post creation failed", "user_id", userID, "err", err)
			response.InternalError(w, "帖子暂时无法发布，请稍后重试")
		}
		return
	}
	response.Success(w, service.ToPublicPost(post))
}

func (h *PostHandler) Update(w http.ResponseWriter, r *http.Request) {
	userID := middleware.UserID(r)
	postID := getInt64Param(r, "id")
	var req struct {
		Content string `json:"content"`
	}
	if err := bindJSON(r, &req); err != nil {
		response.BadRequest(w, "请求参数格式错误")
		return
	}
	post, err := h.svc.Update(userID, postID, req.Content)
	if err != nil {
		switch {
		case errors.Is(err, service.ErrPostInvalid):
			response.BadRequest(w, "帖子内容或图片参数无效")
		case errors.Is(err, service.ErrPostNotFound):
			response.NotFound(w, "帖子不存在")
		case errors.Is(err, service.ErrPermissionDenied):
			response.Forbidden(w, "无权编辑此帖子")
		default:
			slog.Warn("post update failed", "user_id", userID, "post_id", postID, "err", err)
			response.InternalError(w, "帖子暂时无法更新，请稍后重试")
		}
		return
	}
	response.Success(w, service.ToPublicPost(post))
}

func (h *PostHandler) Delete(w http.ResponseWriter, r *http.Request) {
	userID := middleware.UserID(r)
	postID := getInt64Param(r, "id")
	if err := h.svc.Delete(userID, postID); err != nil {
		switch {
		case errors.Is(err, service.ErrPostNotFound):
			response.NotFound(w, "帖子不存在")
		case errors.Is(err, service.ErrPermissionDenied):
			response.Forbidden(w, "无权删除此帖子")
		default:
			slog.Warn("post deletion failed", "user_id", userID, "post_id", postID, "err", err)
			response.InternalError(w, "帖子暂时无法删除，请稍后重试")
		}
		return
	}
	response.Success(w, nil)
}

func (h *PostHandler) GetByID(w http.ResponseWriter, r *http.Request) {
	postID := getInt64Param(r, "id")
	currentUserID := middleware.UserID(r)
	post, err := h.svc.GetByID(postID, currentUserID)
	if err != nil {
		if errors.Is(err, service.ErrPostNotFound) {
			response.NotFound(w, "帖子不存在")
		} else {
			slog.Warn("post lookup failed", "post_id", postID, "err", err)
			response.InternalError(w, "帖子暂时无法加载，请稍后重试")
		}
		return
	}
	response.Success(w, service.ToPublicPost(post))
}

func (h *PostHandler) RecordView(w http.ResponseWriter, r *http.Request) {
	postID := getInt64Param(r, "id")
	if postID <= 0 {
		response.BadRequest(w, "无效的帖子 ID")
		return
	}
	if err := h.svc.RecordView(postID, middleware.UserID(r)); err != nil {
		response.NotFound(w, "帖子不存在")
		return
	}
	response.Success(w, nil)
}

// --- Web page handlers ---

func (h *PostHandler) CreatePage(w http.ResponseWriter, r *http.Request) {
	renderHTML(w, r, http.StatusOK, "create_post.html", userData(r, map[string]any{"title": "发布作品 - ShareO"}))
}

func (h *PostHandler) DetailPage(w http.ResponseWriter, r *http.Request) {
	postID := getInt64Param(r, "id")
	currentUserID := middleware.UserID(r)
	post, err := h.svc.GetByID(postID, currentUserID)
	if err != nil {
		renderHTML(w, r, http.StatusNotFound, "404.html", userData(r, map[string]any{"title": "404"}))
		return
	}
	commentError := ""
	switch r.URL.Query().Get("error") {
	case "comment_invalid":
		commentError = "评论内容不能为空且不能超过 500 个字符。"
	case "post_not_found":
		commentError = "帖子不存在或已不可见。"
	case "comment_failed":
		commentError = "评论暂时无法提交，请稍后重试。"
	}
	renderHTML(w, r, http.StatusOK, "post_detail.html", userData(r, map[string]any{
		"title":        post.Content,
		"Post":         post,
		"CommentError": commentError,
	}))
}

func (h *PostHandler) EditPage(w http.ResponseWriter, r *http.Request) {
	postID := getInt64Param(r, "id")
	currentUserID := middleware.UserID(r)
	post, err := h.svc.GetByID(postID, currentUserID)
	if err != nil || post.UserID != currentUserID {
		redirect(w, r, http.StatusFound, "/")
		return
	}
	renderHTML(w, r, http.StatusOK, "edit_post.html", userData(r, map[string]any{
		"title": "编辑帖子 - ShareO",
		"Post":  post,
	}))
}

// WebCreate handles form-based post creation
func (h *PostHandler) WebCreate(w http.ResponseWriter, r *http.Request) {
	userID := middleware.UserID(r)
	content := postForm(r, "content")
	// Accept comma-separated string (from JS join) or multiple form fields
	imageURLs := strings.Split(postForm(r, "images"), ",")
	if len(imageURLs) == 1 && imageURLs[0] == "" {
		imageURLs = nil
	}
	if len(imageURLs) == 0 {
		// Try single file upload
		file, _, err := r.FormFile("image")
		if err == nil {
			_ = file.Close()
			// Upload handled separately via /api/v1/upload
			renderHTML(w, r, http.StatusOK, "create_post.html", userData(r, map[string]any{"title": "发布作品", "Error": "请先上传图片"}))
			return
		}
		renderHTML(w, r, http.StatusOK, "create_post.html", userData(r, map[string]any{"title": "发布作品", "Error": "至少需要一张图片"}))
		return
	}

	req := service.CreatePostReq{
		Content: content,
		Images:  imageURLs,
	}
	_, err := h.svc.Create(r.Context(), userID, req)
	if err != nil {
		if !errors.Is(err, service.ErrPostInvalid) {
			slog.Warn("web post creation failed", "user_id", userID, "err", err)
		}
		message := "帖子暂时无法发布，请稍后重试"
		if errors.Is(err, service.ErrPostInvalid) {
			message = "帖子内容或图片参数无效"
		}
		renderHTML(w, r, http.StatusOK, "create_post.html", userData(r, map[string]any{"title": "发布作品", "Error": message}))
		return
	}
	redirect(w, r, http.StatusFound, "/")
}

func (h *PostHandler) WebUpdate(w http.ResponseWriter, r *http.Request) {
	userID := middleware.UserID(r)
	postID := getInt64Param(r, "id")
	content := postForm(r, "content")
	_, err := h.svc.Update(userID, postID, content)
	if err != nil {
		if !errors.Is(err, service.ErrPostInvalid) && !errors.Is(err, service.ErrPostNotFound) && !errors.Is(err, service.ErrPermissionDenied) {
			slog.Warn("web post update failed", "user_id", userID, "post_id", postID, "err", err)
		}
		message := "帖子暂时无法更新，请稍后重试"
		switch {
		case errors.Is(err, service.ErrPostInvalid):
			message = "帖子内容无效"
		case errors.Is(err, service.ErrPostNotFound):
			message = "帖子不存在"
		case errors.Is(err, service.ErrPermissionDenied):
			message = "无权编辑此帖子"
		}
		renderHTML(w, r, http.StatusOK, "edit_post.html", userData(r, map[string]any{"Error": message}))
		return
	}
	redirect(w, r, http.StatusFound, "/post/"+chi.URLParam(r, "id"))
}
