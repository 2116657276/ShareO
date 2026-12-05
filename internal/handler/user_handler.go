package handler

import (
	"github.com/go-chi/chi/v5"
	"github.com/zhoujianlin/ShareO/internal/middleware"
	"net/http"
	"strconv"

	"github.com/zhoujianlin/ShareO/internal/service"
)

type UserHandler struct {
	svc *service.UserService
}

func NewUserHandler() *UserHandler {
	return &UserHandler{svc: service.NewUserService()}
}

func (h *UserHandler) ProfilePage(w http.ResponseWriter, r *http.Request) {
	profileUserID, _ := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	currentUserID := middleware.UserID(r)

	data, err := h.svc.GetProfile(profileUserID, currentUserID)
	if err != nil || data == nil || data.User == nil {
		renderHTML(w, r, http.StatusNotFound, "404.html", map[string]any{"title": "用户不存在"})
		return
	}

	isOwnProfile := currentUserID == profileUserID

	renderHTML(w, r, http.StatusOK, "user_profile.html", userData(r, map[string]any{
		"title":        data.User.Username + " - ShareO",
		"ProfileUser":  data.User,
		"Posts":        data.Posts,
		"TotalPosts":   data.TotalPosts,
		"PostCount":    data.PostCount,
		"Following":    data.Following,
		"Followers":    data.Followers,
		"IsOwnProfile": isOwnProfile,
		"IsFollowing":  data.IsFollowing,
	}))
}

// FollowingPage renders the authenticated following directory. It combines the
// existing following list with the authenticated following-feed endpoint.
func (h *UserHandler) FollowingPage(w http.ResponseWriter, r *http.Request) {
	renderHTML(w, r, http.StatusOK, "following.html", userData(r, map[string]any{
		"title": "关注 - ShareO",
	}))
}
