package handler

import (
	"errors"
	"github.com/go-chi/chi/v5"
	"github.com/zhoujianlin/ShareO/internal/middleware"
	"log/slog"
	"net/http"
	"net/url"

	"github.com/zhoujianlin/ShareO/internal/pkg/response"
	"github.com/zhoujianlin/ShareO/internal/service"
)

type SocialHandler struct {
	svc *service.SocialService
}

func NewSocialHandler() *SocialHandler { return &SocialHandler{svc: service.NewSocialService()} }

// --- Like ---

func (h *SocialHandler) ToggleLike(w http.ResponseWriter, r *http.Request) {
	userID := middleware.UserID(r)
	postID := getInt64Param(r, "id")
	liked, err := h.svc.ToggleLike(userID, postID)
	if err != nil {
		if errors.Is(err, service.ErrPostNotFound) {
			response.NotFound(w, "帖子不存在或已不可见")
		} else {
			slog.Warn("post like toggle failed", "user_id", userID, "post_id", postID, "err", err)
			response.InternalError(w, "点赞操作暂时失败，请稍后重试")
		}
		return
	}
	response.Success(w, map[string]any{"liked": liked})
}

func (h *SocialHandler) GetLikes(w http.ResponseWriter, r *http.Request) {
	userID := middleware.UserID(r)
	h.getLikesByUser(w, r, userID)
}

func (h *SocialHandler) GetUserLikes(w http.ResponseWriter, r *http.Request) {
	h.getLikesByUser(w, r, getInt64Param(r, "id"))
}

func (h *SocialHandler) getLikesByUser(w http.ResponseWriter, r *http.Request, userID int64) {
	page, pageSize := getPageSizePair(r, 12)
	posts, total, err := h.svc.GetLikedPosts(userID, page, pageSize)
	if err != nil {
		slog.Warn("liked posts lookup failed", "user_id", userID, "err", err)
		response.InternalError(w, "点赞列表暂时无法加载，请稍后重试")
		return
	}
	response.Success(w, response.PageResponse{
		List: service.ToPublicPosts(posts), Total: total, Page: page, PageSize: pageSize,
	})
}

// --- Follow ---

func (h *SocialHandler) ToggleFollow(w http.ResponseWriter, r *http.Request) {
	followerID := middleware.UserID(r)
	followeeID := getInt64Param(r, "id")
	following, err := h.svc.ToggleFollow(followerID, followeeID)
	if err != nil {
		if errors.Is(err, service.ErrFollowSelf) {
			response.BadRequest(w, "cannot follow yourself")
			return
		}
		slog.Warn("follow toggle failed", "follower_id", followerID, "followee_id", followeeID, "err", err)
		response.InternalError(w, "关注操作暂时失败，请稍后重试")
		return
	}
	response.Success(w, map[string]any{"following": following})
}

func (h *SocialHandler) GetFollowing(w http.ResponseWriter, r *http.Request) {
	userID := getInt64Param(r, "id")
	page, pageSize := getPageSizePair(r, 20)
	users, total, err := h.svc.GetFollowing(userID, page, pageSize)
	if err != nil {
		slog.Warn("following list failed", "user_id", userID, "err", err)
		response.InternalError(w, "关注列表暂时无法加载，请稍后重试")
		return
	}
	response.Success(w, map[string]any{"list": service.ToPublicUsers(users), "total": total})
}

func (h *SocialHandler) GetFollowers(w http.ResponseWriter, r *http.Request) {
	userID := getInt64Param(r, "id")
	page, pageSize := getPageSizePair(r, 20)
	users, total, err := h.svc.GetFollowers(userID, page, pageSize)
	if err != nil {
		slog.Warn("followers list failed", "user_id", userID, "err", err)
		response.InternalError(w, "粉丝列表暂时无法加载，请稍后重试")
		return
	}
	response.Success(w, map[string]any{"list": service.ToPublicUsers(users), "total": total})
}

// --- Comment ---

func (h *SocialHandler) CreateComment(w http.ResponseWriter, r *http.Request) {
	userID := middleware.UserID(r)
	postID := getInt64Param(r, "id")
	var req service.CreateCommentReq
	if err := bindJSON(r, &req); err != nil {
		response.BadRequest(w, "评论请求格式无效")
		return
	}
	// Always use URL post_id (prevents cross-post comment injection)
	req.PostID = postID
	comment, err := h.svc.CreateComment(r.Context(), userID, req)
	if err != nil {
		if errors.Is(err, service.ErrPostNotFound) {
			response.NotFound(w, err.Error())
		} else if errors.Is(err, service.ErrCommentInvalid) {
			response.BadRequest(w, "评论内容不能为空且不能超过 500 个字符")
		} else if errors.Is(err, service.ErrCommentParentInvalid) || errors.Is(err, service.ErrCommentReplyInvalid) {
			response.BadRequest(w, "评论回复关系无效")
		} else {
			slog.Warn("comment creation failed", "user_id", userID, "post_id", postID, "err", err)
			response.InternalError(w, "评论暂时无法提交，请稍后重试")
		}
		return
	}
	response.Success(w, service.ToPublicComment(comment))
}
func (h *SocialHandler) GetComments(w http.ResponseWriter, r *http.Request) {
	postID := getInt64Param(r, "id")
	page, pageSize := getPageSizePair(r, 20)
	comments, total, err := h.svc.GetCommentsForUser(postID, page, pageSize, middleware.UserID(r))
	if err != nil {
		slog.Warn("comment list failed", "post_id", postID, "err", err)
		response.InternalError(w, "评论暂时无法加载，请稍后重试")
		return
	}
	response.Success(w, map[string]any{"list": service.ToPublicComments(comments), "total": total})
}

func (h *SocialHandler) ToggleCommentLike(w http.ResponseWriter, r *http.Request) {
	liked, likeCount, err := h.svc.ToggleCommentLike(middleware.UserID(r), getInt64Param(r, "cid"))
	if err != nil {
		if errors.Is(err, service.ErrPostNotFound) {
			response.NotFound(w, "评论不存在")
		} else {
			response.BadRequest(w, "评论点赞操作失败")
		}
		return
	}
	response.Success(w, map[string]any{"liked": liked, "like_count": likeCount})
}

func (h *SocialHandler) DeleteComment(w http.ResponseWriter, r *http.Request) {
	userID := middleware.UserID(r)
	commentID := getInt64Param(r, "cid")
	if err := h.svc.DeleteComment(userID, commentID); err != nil {
		response.BadRequest(w, "评论不存在或无权删除")
		return
	}
	response.Success(w, nil)
}

// --- Web Comment (form-based) ---

func (h *SocialHandler) WebCreateComment(w http.ResponseWriter, r *http.Request) {
	userID := middleware.UserID(r)
	postID := getInt64Param(r, "id")
	content := postForm(r, "content")
	_, err := h.svc.CreateComment(r.Context(), userID, service.CreateCommentReq{PostID: postID, Content: content})
	if err != nil {
		code := "comment_failed"
		switch {
		case errors.Is(err, service.ErrPostNotFound):
			code = "post_not_found"
		case errors.Is(err, service.ErrCommentInvalid):
			code = "comment_invalid"
		case errors.Is(err, service.ErrCommentParentInvalid), errors.Is(err, service.ErrCommentReplyInvalid):
			code = "comment_invalid"
		default:
			slog.Warn("web comment creation failed", "user_id", userID, "post_id", postID, "err", err)
		}
		redirect(w, r, http.StatusFound, "/post/"+chi.URLParam(r, "id")+"?error="+url.QueryEscape(code))
		return
	}
	redirect(w, r, http.StatusFound, "/post/"+chi.URLParam(r, "id"))
}
