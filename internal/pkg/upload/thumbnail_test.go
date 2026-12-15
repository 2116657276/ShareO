package upload

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

func TestSquareCrop_Horizontal(t *testing.T) {
	// 200x100 image → square crop should be 100x100 (centered)
	img := image.NewRGBA(image.Rect(0, 0, 200, 100))
	// Fill left half red, right half blue
	for x := 0; x < 200; x++ {
		for y := 0; y < 100; y++ {
			if x < 100 {
				img.Set(x, y, color.RGBA{255, 0, 0, 255})
			} else {
				img.Set(x, y, color.RGBA{0, 0, 255, 255})
			}
		}
	}

	cropped := squareCrop(img, 200, 100)
	bounds := cropped.Bounds()
	if bounds.Dx() != 100 || bounds.Dy() != 100 {
		t.Errorf("expected 100x100, got %dx%d", bounds.Dx(), bounds.Dy())
	}

	// Center pixel should be from the center (x=100) of original (blue area)
	r, g, b, _ := cropped.At(50, 50).RGBA()
	if r>>8 != 0 || g>>8 != 0 || b>>8 != 255 {
		t.Errorf("center should be blue (from right half), got R=%d G=%d B=%d", r>>8, g>>8, b>>8)
	}
}

func TestSquareCrop_Vertical(t *testing.T) {
	// 100x200 image → square crop should be 100x100 (centered)
	img := image.NewRGBA(image.Rect(0, 0, 100, 200))
	cropped := squareCrop(img, 100, 200)
	bounds := cropped.Bounds()
	if bounds.Dx() != 100 || bounds.Dy() != 100 {
		t.Errorf("expected 100x100, got %dx%d", bounds.Dx(), bounds.Dy())
	}
}

func TestSquareCrop_Square(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 100, 100))
	cropped := squareCrop(img, 100, 100)
	bounds := cropped.Bounds()
	if bounds.Dx() != 100 || bounds.Dy() != 100 {
		t.Errorf("expected 100x100, got %dx%d", bounds.Dx(), bounds.Dy())
	}
	// Should return the same image pointer
	if cropped != img {
		t.Error("square image should return same instance")
	}
}

func TestDecodeImage_JPEG(t *testing.T) {
	buf := new(bytes.Buffer)
	img := image.NewRGBA(image.Rect(0, 0, 50, 50))
	jpeg.Encode(buf, img, &jpeg.Options{Quality: 90})

	decoded, err := decodeImage(bytes.NewReader(buf.Bytes()), "image/jpeg")
	if err != nil {
		t.Fatalf("decode err: %v", err)
	}
	if decoded == nil {
		t.Fatal("decoded is nil")
	}
	b := decoded.Bounds()
	if b.Dx() != 50 || b.Dy() != 50 {
		t.Errorf("expected 50x50, got %dx%d", b.Dx(), b.Dy())
	}
}

func TestDecodeImage_PNG(t *testing.T) {
	buf := new(bytes.Buffer)
	img := image.NewRGBA(image.Rect(0, 0, 30, 30))
	png.Encode(buf, img)

	decoded, err := decodeImage(bytes.NewReader(buf.Bytes()), "image/png")
	if err != nil {
		t.Fatalf("decode err: %v", err)
	}
	if decoded == nil {
		t.Fatal("decoded is nil")
	}
}

func TestDecodeImage_OpaqueExtendedWebP(t *testing.T) {
	data, err := os.ReadFile("testdata/opaque-profile.webp")
	if err != nil {
		t.Fatal(err)
	}

	// Canvas may attach an ICC profile even when an image has no alpha channel.
	config, err := decodeImageConfig(bytes.NewReader(data), "image/webp")
	if err != nil {
		t.Fatalf("decode WebP config: %v", err)
	}
	decoded, err := decodeImage(bytes.NewReader(data), "image/webp")
	if err != nil {
		t.Fatalf("decode WebP: %v", err)
	}
	if config.Width != 16 || config.Height != 12 || decoded.Bounds() != image.Rect(0, 0, 16, 12) {
		t.Fatalf("unexpected WebP dimensions: config=%dx%d, bounds=%v", config.Width, config.Height, decoded.Bounds())
	}
}

func TestDecodeImage_Unsupported(t *testing.T) {
	decoded, err := decodeImage(bytes.NewReader([]byte{}), "application/pdf")
	if err != nil {
		t.Errorf("unsupported should not error: %v", err)
	}
	if decoded != nil {
		t.Error("unsupported format should return nil")
	}
}

func TestEncodeJPEG(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 100, 100))
	b, err := encodeJPEG(img, 85)
	if err != nil {
		t.Fatalf("encodeJPEG returned error: %v", err)
	}
	if len(b) == 0 {
		t.Error("encodeJPEG returned empty bytes")
	}
	// Verify it's valid JPEG
	_, err = jpeg.Decode(bytes.NewReader(b))
	if err != nil {
		t.Errorf("encoded data is not valid JPEG: %v", err)
	}
}

func TestThumbSizeConstants(t *testing.T) {
	if ThumbSize != 300 {
		t.Errorf("ThumbSize = %d, want 300", ThumbSize)
	}
	if MediumSize != 1200 {
		t.Errorf("MediumSize = %d, want 1200", MediumSize)
	}
	if MediumJPEGQuality != 80 {
		t.Errorf("MediumJPEGQuality = %d, want 80", MediumJPEGQuality)
	}
	if ThumbJPEGQuality != 72 {
		t.Errorf("ThumbJPEGQuality = %d, want 72", ThumbJPEGQuality)
	}
}

func TestSquareCropZeroCopyNRGBA(t *testing.T) {
	img := image.NewNRGBA(image.Rect(0, 0, 200, 100))
	cropped := squareCrop(img, 200, 100)
	nrgba, ok := cropped.(*image.NRGBA)
	if !ok {
		t.Fatalf("expected zero-copy *image.NRGBA, got %T", cropped)
	}
	if nrgba.Bounds() != image.Rect(0, 0, 100, 100) {
		t.Fatalf("bounds = %v, want (0,0)-(100,100)", nrgba.Bounds())
	}
	// Mutating original center pixel must reflect in zero-copy cropped view.
	img.SetNRGBA(50, 0, color.NRGBA{R: 12, G: 34, B: 56, A: 255})
	if got := nrgba.NRGBAAt(0, 0); got != (color.NRGBA{R: 12, G: 34, B: 56, A: 255}) {
		t.Fatalf("cropped pixel = %v, expected zero-copy shared backing slice", got)
	}
}

func TestValidateImageConfigBoundsPixelBudget(t *testing.T) {
	if err := validateImageConfig(image.Config{Width: 6000, Height: 4000}); err != nil {
		t.Fatalf("expected a common 24MP image to pass: %v", err)
	}
	if err := validateImageConfig(image.Config{Width: 5000, Height: 5000}); err == nil {
		t.Fatal("expected images over the pixel budget to be rejected")
	}
	if err := validateImageConfig(image.Config{Width: MaxImageDimension + 1, Height: 1}); err == nil {
		t.Fatal("expected images over the dimension limit to be rejected")
	}
}

func TestObjectKeyFromImageURLAndBatchID(t *testing.T) {
	url := "/api/v1/images/posts/medium/2026/08/12/550e8400-e29b-41d4-a716-446655440000.jpg"
	key, err := ObjectKeyFromImageURL(url)
	if err != nil {
		t.Fatalf("ObjectKeyFromImageURL error: %v", err)
	}
	if key != "posts/medium/2026/08/12/550e8400-e29b-41d4-a716-446655440000.jpg" {
		t.Fatalf("object key = %q", key)
	}
	if got := BatchIDFromObjectKey(key); got != "550e8400-e29b-41d4-a716-446655440000" {
		t.Fatalf("batch ID = %q", got)
	}
}

func TestObjectKeyFromImageURLRejectsExternalOrInvalidPaths(t *testing.T) {
	for _, value := range []string{
		"https://example.com/api/v1/images/posts/medium/file.jpg",
		"/api/v1/images/avatars/file.jpg",
		"/api/v1/images/posts/../secret.jpg",
		"/api/v1/images/posts/medium/file.jpg?x=1",
	} {
		if _, err := ObjectKeyFromImageURL(value); err == nil {
			t.Fatalf("ObjectKeyFromImageURL(%q) unexpectedly succeeded", value)
		}
	}
}

func TestExtensionForContentType(t *testing.T) {
	cases := map[string]string{
		"image/jpeg": ".jpg",
		"image/png":  ".png",
		"image/webp": ".webp",
		"image/gif":  ".gif",
		"image/tiff": ".jpg",
		"":           ".jpg",
	}
	for contentType, want := range cases {
		if got := extensionForContentType(contentType); got != want {
			t.Fatalf("extensionForContentType(%q) = %q, want %q", contentType, got, want)
		}
	}
}

func TestProcessAndUploadRejectsTruncatedPNG(t *testing.T) {
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 10, 10))); err != nil {
		t.Fatalf("encode PNG: %v", err)
	}
	// A PNG's final IEND chunk is 12 bytes. Removing it keeps the header valid.
	truncated := buf.Bytes()[:buf.Len()-12]
	if _, err := decodeImageConfig(bytes.NewReader(truncated), "image/png"); err != nil {
		t.Fatalf("expected a valid PNG header: %v", err)
	}

	result, err := ProcessAndUploadContext(context.Background(), bytes.NewReader(truncated),
		int64(len(truncated)), "image/png", "truncated.png")
	if result != nil || !errors.Is(err, ErrInvalidImage) {
		t.Fatalf("ProcessAndUploadContext() = (%v, %v), want nil and ErrInvalidImage", result, err)
	}
}

func TestProcessAndUploadCleansUpAttemptedVariantsWhenOriginalFails(t *testing.T) {
	// Generate a >1200px JPEG so both mediumBuf and thumbBuf are produced.
	img := image.NewRGBA(image.Rect(0, 0, 1400, 1400))
	var jpegBuf bytes.Buffer
	if err := jpeg.Encode(&jpegBuf, img, &jpeg.Options{Quality: 70}); err != nil {
		t.Fatalf("encode jpeg: %v", err)
	}

	var mu sync.Mutex
	deleted := make([]string, 0, 3)

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPut:
			// Fail original immediately; also return 500 for medium/thumb so
			// mediumUploaded & thumbUploaded remain false — cleanup MUST STILL
			// issue DELETE for all attempted variants.
			w.WriteHeader(http.StatusInternalServerError)
		case http.MethodDelete:
			mu.Lock()
			deleted = append(deleted, r.URL.Path)
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer server.Close()

	endpoint := strings.TrimPrefix(server.URL, "https://")
	client, err := minio.New(endpoint, &minio.Options{
		Creds:        credentials.NewStaticV4("ak", "sk", ""),
		Secure:       true,
		Region:       "us-east-1",
		BucketLookup: minio.BucketLookupPath,
		Transport:    server.Client().Transport,
	})
	if err != nil {
		t.Fatalf("minio.New: %v", err)
	}

	prevClient, prevBucket, prevMax := Client, bucketName, maxSize
	Client = client
	bucketName = "shareo-test"
	maxSize = 10 * 1024 * 1024
	t.Cleanup(func() {
		Client = prevClient
		bucketName = prevBucket
		maxSize = prevMax
	})

	_, err = ProcessAndUploadContext(context.Background(), bytes.NewReader(jpegBuf.Bytes()), int64(jpegBuf.Len()), "image/jpeg", "big.jpg")
	if err == nil {
		t.Fatal("expected ProcessAndUploadContext to fail when original PUT fails")
	}

	mu.Lock()
	defer mu.Unlock()
	var sawOrig, sawMed, sawThumb bool
	for _, p := range deleted {
		if strings.Contains(p, "/posts/original/") {
			sawOrig = true
		}
		if strings.Contains(p, "/posts/medium/") {
			sawMed = true
		}
		if strings.Contains(p, "/posts/thumb/") {
			sawThumb = true
		}
	}
	if !sawOrig || !sawMed || !sawThumb {
		t.Fatalf("expected DELETE for original, medium, and thumb; got %v", deleted)
	}
}

func TestDecodeBudgetCancellationAndRelease(t *testing.T) {
	// A large image leaves room for a small one, but not another large one.
	const large = 16_000_000
	if !decodePixels.TryAcquire(large) {
		t.Fatal("cannot reserve pixels")
	}
	defer decodePixels.Release(large)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, _, err := buildVariants(ctx, bytes.NewReader(nil), "image/png", large); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("queued decode: %v", err)
	}
	for i := 0; i < 2; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		_, _, err := buildVariants(ctx, bytes.NewReader(nil), "image/png", MaxImagePixels-large)
		cancel()
		if !errors.Is(err, ErrInvalidImage) {
			t.Fatalf("failed decode leaked budget: %v", err)
		}
	}
}
