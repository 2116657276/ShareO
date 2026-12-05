package handler

import (
	"strconv"

	"github.com/go-chi/chi/v5"
	"github.com/zhoujianlin/ShareO/internal/middleware"
	"github.com/zhoujianlin/ShareO/internal/pkg/response"
	"github.com/zhoujianlin/ShareO/internal/repository"
	"net/http"
)

// userData adds the authenticated viewer to the page data.
func userData(r *http.Request, data map[string]any) map[string]any {
	if data == nil {
		data = make(map[string]any)
	}
	if userID := middleware.UserID(r); userID > 0 {
		data["user_id"] = userID
		data["username"] = middleware.Username(r)
		data["role"] = middleware.Role(r)
		data["user_avatar"] = ""
		if user, err := repository.NewUserRepo().FindByID(userID); err == nil && user != nil {
			data["user_avatar"] = user.AvatarURL
		}
	}
	return data
}

// --- Shared pagination helpers ---

// getPage reads the "page" query param, defaults to 1.
func getPage(r *http.Request) int {
	page, _ := strconv.Atoi(queryDefault(r, "page", "1"))
	if page <= 0 {
		page = 1
	}
	return page
}

// getPageSizePair reads "page" and "page_size" query params.
func getPageSizePair(r *http.Request, defaultSize int) (page, pageSize int) {
	page = getPage(r)
	pageSize, _ = strconv.Atoi(queryDefault(r, "page_size", strconv.Itoa(defaultSize)))
	if pageSize <= 0 || pageSize > 200 {
		pageSize = defaultSize
	}
	return
}

// calcPages returns the total number of pages given total items and page size.
func calcPages(total int64, pageSize int) int {
	if total <= 0 {
		return 0
	}
	return (int(total) + pageSize - 1) / pageSize
}

// respondPage writes a paginated success response.
func respondPage(w http.ResponseWriter, page, pageSize int, list interface{}, total int64) {
	response.Success(w, response.PageResponse{
		List:       list,
		Total:      total,
		Page:       page,
		PageSize:   pageSize,
		TotalPages: calcPages(total, pageSize),
	})
}

func getInt64Param(r *http.Request, key string) int64 {
	v, _ := strconv.ParseInt(chi.URLParam(r, key), 10, 64)
	return v
}
