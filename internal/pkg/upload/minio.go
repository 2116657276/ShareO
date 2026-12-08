package upload

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/zhoujianlin/ShareO/internal/config"
)

var Client *minio.Client
var bucketName string
var maxSize int64 = 50 * 1024 * 1024 // 50MB

func Init(cfg config.MinIOConfig, pool *pgxpool.Pool) error {
	options := &minio.Options{
		Creds:  credentials.NewStaticV4(cfg.AccessKey, cfg.SecretKey, ""),
		Secure: cfg.UseSSL,
	}
	if cfg.R2 {
		if pool == nil {
			return fmt.Errorf("R2 requires PostgreSQL quota storage")
		}
		transport, err := minio.DefaultTransport(true)
		if err != nil {
			return err
		}
		transport.MaxConnsPerHost = 4
		options.Transport = &r2QuotaTransport{
			next: transport, db: pool, endpoint: strings.ToLower(cfg.Endpoint), bucket: cfg.Bucket,
		}
		options.MaxRetries = 1
		options.Secure = true
		options.Region = "auto"
		options.BucketLookup = minio.BucketLookupPath
	}
	client, err := minio.New(cfg.Endpoint, options)
	if err != nil {
		return fmt.Errorf("failed to init S3 client: %w", err)
	}

	ctx := context.Background()
	exists, err := client.BucketExists(ctx, cfg.Bucket)
	if err != nil {
		return fmt.Errorf("failed to check bucket: %w", err)
	}
	if !exists {
		if cfg.R2 {
			return fmt.Errorf("R2 bucket %q must be created before startup", cfg.Bucket)
		}
		if err := client.MakeBucket(ctx, cfg.Bucket, minio.MakeBucketOptions{}); err != nil {
			return fmt.Errorf("failed to create bucket: %w", err)
		}
	}

	Client, bucketName = client, cfg.Bucket
	fmt.Println("Object storage connected, bucket ready:", bucketName)
	return nil
}

func MaxUploadSize() int64 { return maxSize }

func StatImage(ctx context.Context, objectName string) (*minio.ObjectInfo, error) {
	if Client == nil {
		return nil, fmt.Errorf("object storage client not initialized")
	}
	info, err := Client.StatObject(ctx, bucketName, objectName, minio.StatObjectOptions{})
	if err != nil {
		return nil, err
	}
	return &info, nil
}

// GetImage fetches an object in a single GET request via minio.Core so object
// storage and R2 quota transport only observe one read instead of HEAD + GET.
func GetImage(ctx context.Context, objectName string) (io.ReadCloser, minio.ObjectInfo, error) {
	if Client == nil {
		return nil, minio.ObjectInfo{}, fmt.Errorf("object storage client not initialized")
	}
	core := minio.Core{Client: Client}
	body, info, _, err := core.GetObject(ctx, bucketName, objectName, minio.GetObjectOptions{})
	if err != nil {
		return nil, minio.ObjectInfo{}, err
	}
	return body, info, nil
}

// IsObjectNotFound reports whether an S3/MinIO error indicates the object does not exist.
func IsObjectNotFound(err error) bool {
	if err == nil {
		return false
	}
	resp := minio.ToErrorResponse(err)
	return resp.StatusCode == 404 || resp.Code == "NoSuchKey" || resp.Code == "NoSuchObject"
}

// RemoveObject deletes a single object, treating already-absent objects as success.
func RemoveObject(ctx context.Context, objectName string) error {
	if objectName == "" {
		return nil
	}
	if Client == nil {
		return fmt.Errorf("object storage client not initialized")
	}
	err := Client.RemoveObject(ctx, bucketName, objectName, minio.RemoveObjectOptions{})
	if err != nil && IsObjectNotFound(err) {
		return nil
	}
	return err
}

// RemoveObjects deletes a bounded set of generated upload objects. It is used
// when metadata registration fails or an expired unbound upload is collected.
func RemoveObjects(ctx context.Context, objectNames []string) error {
	if Client == nil || len(objectNames) == 0 {
		return nil
	}
	var firstErr error
	seen := make(map[string]struct{}, len(objectNames))
	for _, objectName := range objectNames {
		if objectName == "" {
			continue
		}
		if _, ok := seen[objectName]; ok {
			continue
		}
		seen[objectName] = struct{}{}
		if err := RemoveObject(ctx, objectName); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}
