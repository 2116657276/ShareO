package handler

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/zhoujianlin/ShareO/internal/middleware"
	"github.com/zhoujianlin/ShareO/internal/pkg/response"
	"github.com/zhoujianlin/ShareO/internal/pkg/upload"
	"github.com/zhoujianlin/ShareO/internal/repository"
)

type UploadHandler struct {
	postRepo     *repository.PostRepo
	artifactRepo uploadArtifactStore
}

type uploadArtifactStore interface {
	Register(context.Context, int64, string, []string, time.Time) error
}

func NewUploadHandler(postRepo *repository.PostRepo, artifactRepos ...uploadArtifactStore) *UploadHandler {
	repo := repository.NewPostRepo()
	if postRepo != nil {
		repo = postRepo
	}
	var artifactRepo uploadArtifactStore = repository.NewUploadArtifactRepo()
	if len(artifactRepos) > 0 && artifactRepos[0] != nil {
		artifactRepo = artifactRepos[0]
	}
	return &UploadHandler{postRepo: repo, artifactRepo: artifactRepo}
}

func (h *UploadHandler) UploadImage(w http.ResponseWriter, r *http.Request) {
	// Enforce max body size (50MB + overhead)
	r.Body = http.MaxBytesReader(w, r.Body, upload.MaxUploadSize()+10<<20)

	file, header, err := r.FormFile("file")
	if err != nil {
		if strings.Contains(err.Error(), "request body too large") {
			response.BadRequest(w, "文件过大，最大支持50MB")
			return
		}
		response.BadRequest(w, "请选择文件")
		return
	}
	defer file.Close()

	// Check file size from header
	if header.Size <= 0 {
		response.BadRequest(w, "文件为空")
		return
	}
	if header.Size > upload.MaxUploadSize() {
		response.BadRequest(w, "文件过大，最大支持50MB")
		return
	}

	// Magic number detection: read first 512 bytes to detect real content type
	buf := make([]byte, 512)
	n, err := file.Read(buf)
	if err != nil && err != io.EOF {
		response.BadRequest(w, "无法读取文件")
		return
	}
	detectedType := http.DetectContentType(buf[:n])

	// http.DetectContentType does not support WebP—detect manually
	if detectedType == "application/octet-stream" && n >= 12 &&
		string(buf[0:4]) == "RIFF" && string(buf[8:12]) == "WEBP" {
		detectedType = "image/webp"
	}

	allowed := map[string]bool{
		"image/jpeg": true, "image/png": true,
		"image/webp": true, "image/gif": true,
	}
	if !allowed[detectedType] {
		response.BadRequest(w, "不支持的图片格式，仅支持 JPG/PNG/WebP/GIF")
		return
	}

	// Prepend already-read bytes back — safe regardless of Seek support
	reader := io.MultiReader(bytes.NewReader(buf[:n]), file)

	result, err := upload.ProcessAndUpload(reader, header.Size, detectedType, header.Filename)
	if err != nil {
		if errors.Is(err, upload.ErrInvalidImage) || errors.Is(err, upload.ErrImageTooLarge) {
			response.BadRequest(w, "图片内容无效或尺寸过大")
			return
		}
		if errors.Is(err, upload.ErrR2Unavailable) {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		response.InternalError(w, "图片上传失败，请稍后重试")
		return
	}
	objectKeys := upload.ObjectKeys(result)
	userID := middleware.UserID(r)
	if err := h.artifactRepo.Register(r.Context(), userID, result.UploadID, objectKeys, time.Now().Add(24*time.Hour)); err != nil {
		if removeErr := upload.RemoveObjects(r.Context(), objectKeys); removeErr != nil {
			slog.Warn("failed to remove unregistered upload objects", "user_id", userID, "err", removeErr)
		}
		slog.Warn("failed to register upload artifacts", "user_id", userID, "err", err)
		response.InternalError(w, "图片上传暂时无法完成，请稍后重试")
		return
	}

	response.Success(w, map[string]any{
		"url":  result.Medium, // default: medium for backward compatibility
		"urls": result,
	})
}

func (h *UploadHandler) ServeImage(w http.ResponseWriter, r *http.Request) {
	objectName := strings.TrimPrefix(chi.URLParam(r, "*"), "/")
	if !validImageObjectName(objectName) {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	visible, err := h.postRepo.IsApprovedImage(r.Context(), objectName)
	if err != nil {
		slog.Warn("image visibility lookup failed", "object_name", objectName, "err", err)
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	if !visible {
		w.WriteHeader(http.StatusNotFound)
		return
	}

	// HEAD request: just return headers
	if r.Method == http.MethodHead {
		info, err := upload.StatImage(objectName)
		if errors.Is(err, upload.ErrR2Unavailable) {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if err != nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", info.ContentType)
		w.Header().Set("Content-Length", fmt.Sprintf("%d", info.Size))
		w.Header().Set("Cache-Control", "public, max-age=86400, immutable")
		w.WriteHeader(http.StatusOK)
		return
	}

	obj, contentType, err := upload.GetImage(objectName)
	if errors.Is(err, upload.ErrR2Unavailable) {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	if err != nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	defer obj.Close()

	w.Header().Set("Content-Type", contentType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "public, max-age=86400, immutable")
	w.WriteHeader(http.StatusOK)
	buf := make([]byte, 32*1024)
	for {
		n, readErr := obj.Read(buf)
		if n > 0 {
			_, _ = w.Write(buf[:n])
		}
		if readErr != nil {
			return
		}
	}
}

func validImageObjectName(objectName string) bool {
	return strings.HasPrefix(objectName, "posts/") &&
		!strings.ContainsAny(objectName, "\\\x00?#") &&
		!strings.Contains(objectName, "..")
}
