package handler

import (
	"errors"
	"github.com/zhoujianlin/ShareO/internal/middleware"
	"net/http"

	"github.com/zhoujianlin/ShareO/internal/pkg/response"
	"github.com/zhoujianlin/ShareO/internal/service"
)

type FavoriteHandler struct {
	svc *service.FavoriteService
}

func NewFavoriteHandler() *FavoriteHandler {
	return &FavoriteHandler{svc: service.NewFavoriteService()}
}

func (h *FavoriteHandler) Ensure(w http.ResponseWriter, r *http.Request) {
	if err := h.svc.Ensure(r.Context(), middleware.UserID(r), getInt64Param(r, "id")); err != nil {
		if errors.Is(err, service.ErrFavoritePostNotFound) {
			response.NotFound(w, err.Error())
		} else {
			response.InternalError(w, "收藏操作失败")
		}
		return
	}
	response.Success(w, map[string]any{"favorited": true})
}

func (h *FavoriteHandler) Remove(w http.ResponseWriter, r *http.Request) {
	if err := h.svc.Remove(r.Context(), middleware.UserID(r), getInt64Param(r, "id")); err != nil {
		if errors.Is(err, service.ErrFavoritePostNotFound) {
			response.NotFound(w, err.Error())
		} else {
			response.InternalError(w, "取消收藏失败")
		}
		return
	}
	response.Success(w, map[string]any{"favorited": false})
}

func (h *FavoriteHandler) List(w http.ResponseWriter, r *http.Request) {
	page, pageSize := getPageSizePair(r, 12)
	posts, total, page, pageSize, err := h.svc.List(r.Context(), middleware.UserID(r), page, pageSize)
	if err != nil {
		response.InternalError(w, "收藏列表加载失败")
		return
	}
	response.Success(w, response.PageResponse{List: service.ToPublicPosts(posts), Total: total, Page: page, PageSize: pageSize})
}
