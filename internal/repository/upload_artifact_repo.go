package repository

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

var ErrUploadArtifactInvalid = errors.New("upload artifact invalid")

type UploadArtifactRepo struct {
	db *pgxpool.Pool
}

func NewUploadArtifactRepo(db ...*pgxpool.Pool) *UploadArtifactRepo {
	if len(db) > 0 {
		return &UploadArtifactRepo{db: db[0]}
	}
	return &UploadArtifactRepo{}
}

func (r *UploadArtifactRepo) database() *pgxpool.Pool {
	if r.db != nil {
		return r.db
	}
	return DB
}

func (r *UploadArtifactRepo) Register(ctx context.Context, userID int64, batchID string, objectKeys []string, expiresAt time.Time) error {
	if userID <= 0 || batchID == "" || len(objectKeys) == 0 || expiresAt.IsZero() {
		return ErrUploadArtifactInvalid
	}
	keys := make([]string, 0, len(objectKeys))
	for _, key := range uniqueStrings(objectKeys) {
		if key != "" {
			keys = append(keys, key)
		}
	}
	if len(keys) == 0 || r.database() == nil {
		return ErrUploadArtifactInvalid
	}
	_, err := r.database().Exec(ctx, `
        INSERT INTO upload_artifacts (user_id, batch_id, object_key, expires_at)
        SELECT $1, $2::text::uuid, key, $4 FROM unnest($3::text[]) AS key`, userID, batchID, keys, expiresAt)
	return err
}

// Bind submitted and generated objects in the same transaction as the post.
func bindArtifactsForPost(ctx context.Context, tx pgx.Tx, userID, postID int64, objectKeys []string) error {
	if userID <= 0 || postID <= 0 || len(objectKeys) == 0 {
		return ErrUploadArtifactInvalid
	}
	keys := uniqueStrings(objectKeys)
	now := time.Now()
	rows, err := tx.Query(ctx, `
        SELECT batch_id::text FROM upload_artifacts
        WHERE user_id = $1 AND object_key = ANY($2::text[]) AND post_id IS NULL AND expires_at > $3
        ORDER BY id FOR UPDATE`, userID, keys, now)
	if err != nil {
		return err
	}
	batches, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	if len(batches) != len(keys) {
		return ErrUploadArtifactInvalid
	}
	_, err = tx.Exec(ctx, `
        UPDATE upload_artifacts SET post_id = $1, bound_at = $4
        WHERE user_id = $2 AND batch_id = ANY(($3::text[])::uuid[]) AND post_id IS NULL AND expires_at > $4`,
		postID, userID, uniqueStrings(batches), now)
	return err
}

func releaseArtifactsForPost(ctx context.Context, tx pgx.Tx, postID int64) error {
	_, err := tx.Exec(ctx, `
        UPDATE upload_artifacts SET post_id = NULL, bound_at = NULL, expires_at = $2 WHERE post_id = $1`,
		postID, time.Now())
	return err
}

// DeleteExpiredUnbound commits metadata removal before returning keys for MinIO cleanup.
func (r *UploadArtifactRepo) DeleteExpiredUnbound(ctx context.Context, now time.Time, limit int) ([]string, error) {
	db := r.database()
	if db == nil {
		return nil, ErrUploadArtifactInvalid
	}
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	rows, err := db.Query(ctx, `
        WITH expired AS (
            SELECT id FROM upload_artifacts WHERE post_id IS NULL AND expires_at <= $1
            ORDER BY id LIMIT $2 FOR UPDATE SKIP LOCKED
        ), deleted AS (
            DELETE FROM upload_artifacts AS artifact USING expired WHERE artifact.id = expired.id
            RETURNING artifact.id, artifact.object_key
        )
        SELECT object_key FROM deleted ORDER BY id`, now, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

func uniqueStrings(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	result := make([]string, 0, len(values))
	for _, value := range values {
		if _, ok := seen[value]; !ok {
			seen[value] = struct{}{}
			result = append(result, value)
		}
	}
	return result
}
