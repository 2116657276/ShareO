package handler

import (
	"context"
	"encoding/json"
	"html/template"
	"net/http"
	"strconv"

	"github.com/go-playground/validator/v10"
	"github.com/zhoujianlin/ShareO/internal/service"
)

type templatesKey struct{}

func WithTemplates(templates *template.Template) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), templatesKey{}, templates)))
		})
	}
}

func renderHTML(w http.ResponseWriter, r *http.Request, status int, name string, data any) {
	templates, _ := r.Context().Value(templatesKey{}).(*template.Template)
	if templates == nil {
		panic("HTML templates not configured")
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	if err := templates.ExecuteTemplate(w, name, data); err != nil {
		panic(err)
	}
}

func redirect(w http.ResponseWriter, r *http.Request, status int, location string) {
	http.Redirect(w, r, location, status)
}

var requestValidator = func() *validator.Validate {
	validate := validator.New()
	validate.SetTagName("binding")
	return validate
}()

func bindJSON(r *http.Request, dst any) error {
	if err := json.NewDecoder(r.Body).Decode(dst); err != nil {
		return err
	}
	return requestValidator.Struct(dst)
}

func postForm(r *http.Request, key string) string {
	// ParseMultipartForm also parses URL-encoded bodies. Only read body values.
	_ = r.ParseMultipartForm(32 << 20)
	return r.PostForm.Get(key)
}

func queryDefault(r *http.Request, key, fallback string) string {
	if values := r.URL.Query()[key]; len(values) > 0 {
		return values[0]
	}
	return fallback
}

func bindFeedQuery(r *http.Request, req *service.FeedReq) error {
	query := r.URL.Query()
	req.Sort = query.Get("sort")
	for _, field := range []struct {
		key string
		dst *int
	}{{"page", &req.Page}, {"page_size", &req.PageSize}} {
		value := query.Get(field.key)
		if value == "" {
			continue
		}
		number, err := strconv.Atoi(value)
		if err != nil {
			return err
		}
		*field.dst = number
	}
	if query.Has("user_id") {
		value := queryDefault(r, "user_id", "0")
		if value == "" {
			value = "0"
		}
		userID, err := strconv.ParseInt(value, 10, 64)
		if err != nil {
			return err
		}
		req.UserID = &userID
	}
	return nil
}
