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
	"github.com/minio/minio-go/v7"
	"github.com/zhoujianlin/ShareO/internal/middleware"
	"github.com/zhoujianlin/ShareO/internal/pkg/response"
	"github.com/zhoujianlin/ShareO/internal/pkg/upload"
	"github.com/zhoujianlin/ShareO/internal/repository"
)

const defaultUploadReceiveConcurrency = 4

type UploadHandler struct {
	postRepo     *repository.PostRepo
	artifactRepo uploadArtifactStore
	receiveSem   chan struct{}

	isApprovedImage func(context.Context, string) (bool, error)
	statImage       func(context.Context, string) (*minio.ObjectInfo, error)
	getImage        func(context.Context, string) (io.ReadCloser, minio.ObjectInfo, error)
	processUpload   func(context.Context, io.Reader, int64, string, string) (*upload.UploadResult, error)
	removeObjects   func(context.Context, []string) error
}

type uploadArtifactStore interface {
	Register(context.Context, int64, string, []string, time.Time) error
}

type uploadCleanupEnqueuer interface {
	EnqueueCleanupKeys(context.Context, []string) error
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
	return &UploadHandler{
		postRepo:        repo,
		artifactRepo:    artifactRepo,
		receiveSem:      make(chan struct{}, defaultUploadReceiveConcurrency),
		isApprovedImage: repo.IsApprovedImage,
		statImage:       upload.StatImage,
		getImage:        upload.GetImage,
		processUpload:   upload.ProcessAndUploadContext,
		removeObjects:   upload.RemoveObjects,
	}
}

func (h *UploadHandler) UploadImage(w http.ResponseWriter, r *http.Request) {
	// Cancellable bounded receive admission before buffering/parsing multipart form.
	if h.receiveSem != nil {
		select {
		case h.receiveSem <- struct{}{}:
			defer func() { <-h.receiveSem }()
		case <-r.Context().Done():
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
	}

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

	// Reuse seekable multipart.File directly to avoid full io.ReadAll copies.
	var reader io.Reader
	if _, seekErr := file.Seek(0, io.SeekStart); seekErr == nil {
		reader = file
	} else {
		reader = io.MultiReader(bytes.NewReader(buf[:n]), file)
	}

	processFn := h.processUpload
	if processFn == nil {
		processFn = upload.ProcessAndUploadContext
	}
	result, err := processFn(r.Context(), reader, header.Size, detectedType, header.Filename)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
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
		// Use an independent short-timeout context so client cancellation does not leak uploaded objects.
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		removeFn := h.removeObjects
		if removeFn == nil {
			removeFn = upload.RemoveObjects
		}
		if removeErr := removeFn(cleanupCtx, objectKeys); removeErr != nil {
			slog.Warn("failed to remove unregistered upload objects", "user_id", userID, "err", removeErr)
			if enqueuer, ok := h.artifactRepo.(uploadCleanupEnqueuer); ok {
				if enqueueErr := enqueuer.EnqueueCleanupKeys(cleanupCtx, objectKeys); enqueueErr != nil {
					slog.Warn("failed to enqueue orphan upload cleanup", "user_id", userID, "err", enqueueErr)
				}
			}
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

func writeImageStorageError(w http.ResponseWriter, method, objectName string, err error) {
	if upload.IsObjectNotFound(err) {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	slog.Warn("image storage lookup failed", "method", method, "object_name", objectName, "err", err)
	w.WriteHeader(http.StatusServiceUnavailable)
}

func (h *UploadHandler) ServeImage(w http.ResponseWriter, r *http.Request) {
	objectName := strings.TrimPrefix(chi.URLParam(r, "*"), "/")
	if !validImageObjectName(objectName) {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	visibilityFn := h.isApprovedImage
	if visibilityFn == nil {
		visibilityFn = h.postRepo.IsApprovedImage
	}
	visible, cachedVis := upload.LookupImageVisibility(objectName)
	if !cachedVis {
		visGen := upload.ImageVisibilityGeneration()
		var err error
		visible, err = visibilityFn(r.Context(), objectName)
		if err != nil {
			slog.Warn("image visibility lookup failed", "object_name", objectName, "err", err)
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		upload.SetImageVisibilityIfUnchanged(visGen, objectName, visible)
	}
	if !visible {
		w.WriteHeader(http.StatusNotFound)
		return
	}

	// Serve from immutable hot-image cache (after visibility verification) with 0 R2 reads.
	if cachedImg, hit := upload.LookupHotImage(objectName); hit {
		etag := formatETag(cachedImg.ETag)
		if etag != "" {
			w.Header().Set("ETag", etag)
		}
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Cache-Control", "public, max-age=86400, immutable")
		if etag != "" && etagMatches(r.Header.Get("If-None-Match"), etag) {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		if cachedImg.ContentType != "" {
			w.Header().Set("Content-Type", cachedImg.ContentType)
		}
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(cachedImg.Data)))
		w.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			_, _ = w.Write(cachedImg.Data)
		}
		return
	}

	// HEAD request: just return headers
	if r.Method == http.MethodHead {
		statFn := h.statImage
		if statFn == nil {
			statFn = upload.StatImage
		}
		info, err := statFn(r.Context(), objectName)
		if err != nil {
			writeImageStorageError(w, r.Method, objectName, err)
			return
		}
		etag := formatETag(info.ETag)
		if etag != "" {
			w.Header().Set("ETag", etag)
		}
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Cache-Control", "public, max-age=86400, immutable")
		if etag != "" && etagMatches(r.Header.Get("If-None-Match"), etag) {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		if info.ContentType != "" {
			w.Header().Set("Content-Type", info.ContentType)
		}
		if info.Size >= 0 {
			w.Header().Set("Content-Length", fmt.Sprintf("%d", info.Size))
		}
		w.WriteHeader(http.StatusOK)
		return
	}

	getFn := h.getImage
	if getFn == nil {
		getFn = upload.GetImage
	}
	obj, info, err := getFn(r.Context(), objectName)
	if err != nil {
		writeImageStorageError(w, r.Method, objectName, err)
		return
	}
	defer obj.Close()

	etag := formatETag(info.ETag)
	if etag != "" {
		w.Header().Set("ETag", etag)
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "public, max-age=86400, immutable")
	if etag != "" && etagMatches(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	if info.ContentType != "" {
		w.Header().Set("Content-Type", info.ContentType)
	}
	if info.Size >= 0 {
		w.Header().Set("Content-Length", fmt.Sprintf("%d", info.Size))
	}
	w.WriteHeader(http.StatusOK)
	var capture *bytes.Buffer
	if info.Size > 0 && info.Size <= upload.MaxSingleHotImageBytes() {
		capture = bytes.NewBuffer(make([]byte, 0, int(info.Size)))
	}
	buf := make([]byte, 32*1024)
	for {
		n, readErr := obj.Read(buf)
		if n > 0 {
			if _, writeErr := w.Write(buf[:n]); writeErr != nil {
				return
			}
			if capture != nil {
				capture.Write(buf[:n])
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) && capture != nil && int64(capture.Len()) == info.Size {
				upload.PutHotImage(objectName, capture.Bytes(), info.ContentType, info.ETag)
			}
			return
		}
	}
}

func formatETag(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if strings.HasPrefix(raw, "W/") {
		return raw
	}
	if strings.HasPrefix(raw, "\"") && strings.HasSuffix(raw, "\"") {
		return raw
	}
	return `"` + strings.Trim(raw, `"`) + `"`
}

func etagMatches(headerValue, etag string) bool {
	headerValue = strings.TrimSpace(headerValue)
	if headerValue == "" || etag == "" {
		return false
	}
	if headerValue == "*" {
		return true
	}
	target := strings.TrimPrefix(etag, "W/")
	for _, part := range strings.Split(headerValue, ",") {
		candidate := strings.TrimSpace(part)
		candidate = strings.TrimPrefix(candidate, "W/")
		if candidate == target {
			return true
		}
	}
	return false
}

func validImageObjectName(objectName string) bool {
	return strings.HasPrefix(objectName, "posts/") &&
		!strings.ContainsAny(objectName, "\\\x00?#") &&
		!strings.Contains(objectName, "..")
}
