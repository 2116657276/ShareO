package model

import "time"

// UploadArtifact tracks generated MinIO objects until a post claims them.
// Bound objects remain associated with their post; unbound objects are
// eligible for expiry cleanup.
type UploadArtifact struct {
	ID        int64      `json:"-"`
	UserID    int64      `json:"-"`
	BatchID   string     `json:"-"`
	ObjectKey string     `json:"-"`
	PostID    *int64     `json:"-"`
	ExpiresAt time.Time  `json:"-"`
	BoundAt   *time.Time `json:"-"`
	CreatedAt time.Time  `json:"-"`
}
