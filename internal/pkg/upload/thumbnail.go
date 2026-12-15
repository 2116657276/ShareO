package upload

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"path/filepath"
	"strings"
	"time"

	"github.com/disintegration/imaging"
	"github.com/google/uuid"
	"github.com/minio/minio-go/v7"
	"golang.org/x/image/webp"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/semaphore"
)

const (
	ThumbSize         = 300
	MediumSize        = 1200
	MediumJPEGQuality = 80
	ThumbJPEGQuality  = 72
	MaxImagePixels    = 24_000_000
	MaxImageDimension = 12_000
)

// UploadResult holds URLs for all generated image sizes.
type UploadResult struct {
	UploadID string `json:"upload_id"`
	Original string `json:"original"`
	Medium   string `json:"medium"`
	Thumb    string `json:"thumb"`
}

// uploadSem limits concurrent image processing to prevent OOM.
var uploadSem = make(chan struct{}, 2)

// Bound the combined source pixels during decode and resize. Two smaller
// images can still run concurrently, and network uploads hold no pixel budget.
var decodePixels = semaphore.NewWeighted(MaxImagePixels)

var (
	ErrInvalidImage  = errors.New("invalid image")
	ErrImageTooLarge = errors.New("image too large")
)

// ProcessAndUpload reads an image, generates thumb+medium sizes,
// and uploads all three to MinIO. Returns URLs keyed by size.
func ProcessAndUpload(reader io.Reader, size int64, contentType, originalName string) (*UploadResult, error) {
	return ProcessAndUploadContext(context.Background(), reader, size, contentType, originalName)
}

// ProcessAndUploadContext reuses seekable upload files without buffering the
// entire payload via io.ReadAll, and respects ctx cancellation on decode admission.
func ProcessAndUploadContext(ctx context.Context, reader io.Reader, size int64, contentType, originalName string) (*UploadResult, error) {
	select {
	case uploadSem <- struct{}{}:
		defer func() { <-uploadSem }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}

	var (
		rs       io.ReadSeeker
		fileSize int64
	)
	if seekable, ok := reader.(io.ReadSeeker); ok && size > 0 {
		if size > maxSize {
			return nil, fmt.Errorf("%w: 文件过大，最大支持 %dMB", ErrImageTooLarge, maxSize/(1024*1024))
		}
		if _, err := seekable.Seek(0, io.SeekStart); err != nil {
			return nil, fmt.Errorf("定位文件失败: %w", err)
		}
		rs = seekable
		fileSize = size
	} else {
		limited := io.LimitReader(reader, maxSize+1)
		data, err := io.ReadAll(limited)
		if err != nil {
			return nil, fmt.Errorf("读取文件失败: %w", err)
		}
		if int64(len(data)) > maxSize {
			return nil, fmt.Errorf("%w: 文件过大，最大支持 %dMB", ErrImageTooLarge, maxSize/(1024*1024))
		}
		rs = bytes.NewReader(data)
		fileSize = int64(len(data))
	}

	config, err := decodeImageConfig(rs, contentType)
	if err != nil {
		return nil, fmt.Errorf("%w: 图片内容无法解析", ErrInvalidImage)
	}
	if err := validateImageConfig(config); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrImageTooLarge, err)
	}
	if _, err := rs.Seek(0, io.SeekStart); err != nil {
		return nil, fmt.Errorf("重置文件偏移失败: %w", err)
	}

	_ = originalName
	ext := extensionForContentType(contentType)
	datePrefix := time.Now().Format("2006/01/02")
	id := uuid.New().String()

	origName := fmt.Sprintf("posts/original/%s/%s%s", datePrefix, id, ext)
	mediumName := fmt.Sprintf("posts/medium/%s/%s.jpg", datePrefix, id)
	thumbName := fmt.Sprintf("posts/thumb/%s/%s.jpg", datePrefix, id)

	mediumBuf, thumbBuf, err := buildVariants(ctx, rs, contentType, int64(config.Width)*int64(config.Height))
	if err != nil {
		return nil, err
	}

	// Reset original reader to start for upload.
	if _, err := rs.Seek(0, io.SeekStart); err != nil {
		return nil, fmt.Errorf("重置文件偏移失败: %w", err)
	}

	// Capture small original bytes for hot-cache pre-warming when medium == original.
	var origHotBytes []byte
	if len(mediumBuf) == 0 && fileSize > 0 && fileSize <= maxSingleHotImageBytes {
		if data, readErr := io.ReadAll(rs); readErr == nil && int64(len(data)) == fileSize {
			origHotBytes = data
			rs = bytes.NewReader(data)
		} else if _, seekErr := rs.Seek(0, io.SeekStart); seekErr != nil {
			return nil, fmt.Errorf("重置文件偏移失败: %w", seekErr)
		}
	}

	// Upload original, medium, and thumb concurrently using errgroup.
	var (
		origInfo       minio.UploadInfo
		mediumUploaded bool
		mediumETag     string
		thumbUploaded  bool
	)
	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error {
		info, err := Client.PutObject(gctx, bucketName, origName, rs, fileSize, minioPutOpts(contentType))
		if err != nil {
			return fmt.Errorf("上传原图失败: %w", err)
		}
		if info.Size <= 0 {
			return fmt.Errorf("上传后文件为空，请重试")
		}
		origInfo = info
		return nil
	})
	if len(mediumBuf) > 0 {
		g.Go(func() error {
			info, err := Client.PutObject(gctx, bucketName, mediumName, bytes.NewReader(mediumBuf), int64(len(mediumBuf)), minioPutOpts("image/jpeg"))
			if err == nil {
				mediumUploaded = true
				mediumETag = info.ETag
			}
			// Non-fatal: fall back to original URL if medium upload fails.
			return nil
		})
	}
	if len(thumbBuf) > 0 {
		g.Go(func() error {
			_, err := Client.PutObject(gctx, bucketName, thumbName, bytes.NewReader(thumbBuf), int64(len(thumbBuf)), minioPutOpts("image/jpeg"))
			if err == nil {
				thumbUploaded = true
			}
			// Non-fatal: fall back to original URL if thumb upload fails.
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		// Original upload failed; unconditionally remove any variant whose upload
		// was attempted, because a concurrent PutObject may have committed on the
		// server right as gctx canceled locally.
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = Client.RemoveObject(cleanupCtx, bucketName, origName, minioRemoveOpts())
		if len(mediumBuf) > 0 {
			_ = Client.RemoveObject(cleanupCtx, bucketName, mediumName, minioRemoveOpts())
		}
		if len(thumbBuf) > 0 {
			_ = Client.RemoveObject(cleanupCtx, bucketName, thumbName, minioRemoveOpts())
		}
		cancel()
		return nil, err
	}

	result := &UploadResult{
		UploadID: id,
		Original: "/api/v1/images/" + origName,
		Medium:   "/api/v1/images/" + origName,
		Thumb:    "/api/v1/images/" + origName,
	}
	if mediumUploaded {
		result.Medium = "/api/v1/images/" + mediumName
		// Pre-warm immutable hot cache so post approval + AI indexing incurs 0 R2 reads.
		PutHotImage(mediumName, mediumBuf, "image/jpeg", mediumETag)
	} else if len(origHotBytes) > 0 {
		PutHotImage(origName, origHotBytes, contentType, origInfo.ETag)
	}
	if thumbUploaded {
		result.Thumb = "/api/v1/images/" + thumbName
	}
	return result, nil
}

// ObjectKeyFromImageURL converts an internal image URL into a validated
// storage key. URLs are client input and must never be treated as arbitrary
// object names.
func ObjectKeyFromImageURL(raw string) (string, error) {
	const prefix = "/api/v1/images/"
	if !strings.HasPrefix(raw, prefix) {
		return "", fmt.Errorf("invalid image URL")
	}
	key := strings.TrimPrefix(raw, prefix)
	if !strings.HasPrefix(key, "posts/") || key == "posts/" ||
		strings.ContainsAny(key, "\\\x00?#") || strings.Contains(key, "..") {
		return "", fmt.Errorf("invalid image object key")
	}
	return key, nil
}

func ObjectKeys(result *UploadResult) []string {
	if result == nil {
		return nil
	}
	keys := make([]string, 0, 3)
	seen := make(map[string]struct{}, 3)
	for _, raw := range []string{result.Original, result.Medium, result.Thumb} {
		key, err := ObjectKeyFromImageURL(raw)
		if err != nil {
			continue
		}
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		keys = append(keys, key)
	}
	return keys
}

// BatchIDFromObjectKey extracts the UUID shared by the original, medium and
// thumbnail objects generated by one upload.
func BatchIDFromObjectKey(objectKey string) string {
	name := filepath.Base(objectKey)
	if strings.HasSuffix(name, ".jpg") {
		name = strings.TrimSuffix(name, ".jpg")
	} else {
		name = strings.TrimSuffix(name, filepath.Ext(name))
	}
	return name
}

type subImager interface {
	SubImage(r image.Rectangle) image.Image
}

func squareCrop(img image.Image, w, h int) image.Image {
	if w == h {
		return img
	}
	b := img.Bounds()
	size := w
	offX := 0
	offY := 0
	if w > h {
		size = h
		offX = (w - h) / 2
	} else {
		size = w
		offY = (h - w) / 2
	}
	x0 := b.Min.X + offX
	y0 := b.Min.Y + offY
	// Zero-copy view re-originated to (0,0)-(size,size) for common RGBA/NRGBA buffers.
	switch src := img.(type) {
	case *image.NRGBA:
		return &image.NRGBA{
			Pix:    src.Pix[src.PixOffset(x0, y0):],
			Stride: src.Stride,
			Rect:   image.Rect(0, 0, size, size),
		}
	case *image.RGBA:
		return &image.RGBA{
			Pix:    src.Pix[src.PixOffset(x0, y0):],
			Stride: src.Stride,
			Rect:   image.Rect(0, 0, size, size),
		}
	}
	// Zero-copy SubImage view for other standard Go image types (e.g. *image.YCbCr).
	if si, ok := img.(subImager); ok {
		return si.SubImage(image.Rect(x0, y0, x0+size, y0+size))
	}
	return imaging.Crop(img, image.Rect(offX, offY, offX+size, offY+size))
}

func decodeImage(r io.Reader, contentType string) (image.Image, error) {
	switch contentType {
	case "image/jpeg":
		return jpeg.Decode(r)
	case "image/png":
		return png.Decode(r)
	case "image/webp":
		return webp.Decode(r)
	case "image/gif":
		return gif.Decode(r)
	default:
		return nil, nil
	}
}

func decodeImageConfig(r io.Reader, contentType string) (image.Config, error) {
	switch contentType {
	case "image/jpeg":
		return jpeg.DecodeConfig(r)
	case "image/png":
		return png.DecodeConfig(r)
	case "image/webp":
		return webp.DecodeConfig(r)
	case "image/gif":
		return gif.DecodeConfig(r)
	default:
		return image.Config{}, fmt.Errorf("unsupported image type")
	}
}

func extensionForContentType(contentType string) string {
	switch contentType {
	case "image/jpeg":
		return ".jpg"
	case "image/png":
		return ".png"
	case "image/webp":
		return ".webp"
	case "image/gif":
		return ".gif"
	default:
		return ".jpg"
	}
}

func validateImageConfig(config image.Config) error {
	if config.Width <= 0 || config.Height <= 0 {
		return fmt.Errorf("%w: 图片尺寸无效", ErrInvalidImage)
	}
	if config.Width > MaxImageDimension || config.Height > MaxImageDimension {
		return fmt.Errorf("%w: 图片尺寸过大，单边最大支持%d像素", ErrImageTooLarge, MaxImageDimension)
	}
	if int64(config.Width)*int64(config.Height) > MaxImagePixels {
		return fmt.Errorf("%w: 图片像素过多，最多支持%d百万像素", ErrImageTooLarge, MaxImagePixels/1_000_000)
	}
	return nil
}

func encodeJPEG(img image.Image, quality int) ([]byte, error) {
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: quality}); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func minioPutOpts(ct string) minio.PutObjectOptions {
	return minio.PutObjectOptions{ContentType: ct}
}

func minioRemoveOpts() minio.RemoveObjectOptions {
	return minio.RemoveObjectOptions{}
}

func buildVariants(ctx context.Context, rs io.Reader, contentType string, pixels int64) (mediumBuf, thumbBuf []byte, err error) {
	if err := decodePixels.Acquire(ctx, pixels); err != nil {
		return nil, nil, err
	}
	defer decodePixels.Release(pixels)
	srcImg, decErr := decodeImage(rs, contentType)
	if decErr != nil {
		return nil, nil, fmt.Errorf("%w: 图片内容损坏或无法解码", ErrInvalidImage)
	}
	if srcImg != nil {
		bounds := srcImg.Bounds()
		w, h := bounds.Dx(), bounds.Dy()

		var mediumImg image.Image
		if w <= MediumSize && h <= MediumSize {
			mediumImg = srcImg
		} else {
			mediumImg = imaging.Fit(srcImg, MediumSize, MediumSize, imaging.Lanczos)
			// Release large original decoded bitmap before encoding/thumb generation.
			srcImg = nil
			if encoded, encErr := encodeJPEG(mediumImg, MediumJPEGQuality); encErr == nil {
				mediumBuf = encoded
			}
		}

		mb := mediumImg.Bounds()
		cropped := squareCrop(mediumImg, mb.Dx(), mb.Dy())
		thumbImg := imaging.Fit(cropped, ThumbSize, ThumbSize, imaging.Lanczos)
		mediumImg = nil
		srcImg = nil
		if encoded, encErr := encodeJPEG(thumbImg, ThumbJPEGQuality); encErr == nil {
			thumbBuf = encoded
		}
	}

	return mediumBuf, thumbBuf, nil
}
