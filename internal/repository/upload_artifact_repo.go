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
        SELECT object_key, batch_id::text FROM upload_artifacts
        WHERE user_id = $1
          AND batch_id IN (
              SELECT DISTINCT batch_id FROM upload_artifacts
              WHERE user_id = $1 AND object_key = ANY($2::text[]) AND post_id IS NULL AND expires_at > $3
          )
          AND post_id IS NULL AND expires_at > $3
        ORDER BY id FOR UPDATE`, userID, keys, now)
	if err != nil {
		return err
	}
	defer rows.Close()
	requested := make(map[string]struct{}, len(keys))
	for _, key := range keys {
		requested[key] = struct{}{}
	}
	matchedKeys := 0
	batchSet := make(map[string]struct{}, len(keys))
	for rows.Next() {
		var objectKey, batchID string
		if err := rows.Scan(&objectKey, &batchID); err != nil {
			return err
		}
		if _, ok := requested[objectKey]; ok {
			matchedKeys++
		}
		batchSet[batchID] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if matchedKeys != len(keys) || len(batchSet) == 0 {
		return ErrUploadArtifactInvalid
	}
	batches := make([]string, 0, len(batchSet))
	for batchID := range batchSet {
		batches = append(batches, batchID)
	}
	_, err = tx.Exec(ctx, `
        UPDATE upload_artifacts SET post_id = $1, bound_at = $4
        WHERE user_id = $2 AND batch_id = ANY(($3::text[])::uuid[]) AND post_id IS NULL AND expires_at > $4`,
		postID, userID, batches, now)
	return err
}

func releaseArtifactsForPost(ctx context.Context, tx pgx.Tx, postID int64) error {
	_, err := tx.Exec(ctx, `
        UPDATE upload_artifacts SET post_id = NULL, bound_at = NULL, expires_at = $2 WHERE post_id = $1`,
		postID, time.Now())
	return err
}

// UploadCleanupTask represents a durable object deletion job.
type UploadCleanupTask struct {
	ID        int64
	ObjectKey string
	Attempts  int
}

// CleanupRetryDelay computes bounded exponential backoff for failed object deletions.
func CleanupRetryDelay(attempts int) time.Duration {
	if attempts < 0 {
		attempts = 0
	}
	if attempts > 9 {
		attempts = 9
	}
	delay := time.Minute << attempts
	if delay > 6*time.Hour {
		return 6 * time.Hour
	}
	return delay
}

// EnqueueExpiredUnbound atomically removes expired unbound upload artifacts and
// writes durable cleanup tasks in the same transaction. It is mutually exclusive
// with bindArtifactsForPost via row-level FOR UPDATE locking on upload_artifacts.
func (r *UploadArtifactRepo) EnqueueExpiredUnbound(ctx context.Context, now time.Time, limit int) (int, error) {
	db := r.database()
	if db == nil {
		return 0, ErrUploadArtifactInvalid
	}
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	var count int
	err := db.QueryRow(ctx, `
        WITH expired AS (
            SELECT id FROM upload_artifacts AS ua
            WHERE ua.post_id IS NULL AND ua.expires_at <= $1
              AND NOT EXISTS (
                  SELECT 1 FROM upload_artifacts AS peer
                  WHERE peer.batch_id = ua.batch_id
                    AND (peer.post_id IS NOT NULL OR peer.expires_at > $1)
              )
            ORDER BY ua.id LIMIT $2 FOR UPDATE SKIP LOCKED
        ), deleted AS (
            DELETE FROM upload_artifacts AS artifact USING expired
            WHERE artifact.id = expired.id
            RETURNING artifact.object_key
        ), enqueued AS (
            INSERT INTO upload_cleanup_tasks (object_key, status, attempts, next_retry_at, updated_at)
            SELECT object_key, 'pending', 0, $1, $1 FROM deleted
            ON CONFLICT (object_key) DO UPDATE SET
                status = 'pending',
                next_retry_at = LEAST(upload_cleanup_tasks.next_retry_at, EXCLUDED.next_retry_at),
                updated_at = $1
            RETURNING id
        )
        SELECT count(*)::int FROM enqueued`, now, limit).Scan(&count)
	return count, err
}

// EnqueueCleanupKeys records orphan object keys (e.g., after Register failure
// or maintenance reconciliation) for durable asynchronous deletion.
func (r *UploadArtifactRepo) EnqueueCleanupKeys(ctx context.Context, objectKeys []string) error {
	db := r.database()
	if db == nil {
		return ErrUploadArtifactInvalid
	}
	keys := make([]string, 0, len(objectKeys))
	for _, key := range uniqueStrings(objectKeys) {
		if key != "" {
			keys = append(keys, key)
		}
	}
	if len(keys) == 0 {
		return nil
	}
	now := time.Now()
	_, err := db.Exec(ctx, `
        INSERT INTO upload_cleanup_tasks (object_key, status, attempts, next_retry_at, updated_at)
        SELECT key, 'pending', 0, $2, $2 FROM unnest($1::text[]) AS key
        ON CONFLICT (object_key) DO UPDATE SET
            status = 'pending',
            next_retry_at = LEAST(upload_cleanup_tasks.next_retry_at, EXCLUDED.next_retry_at),
            updated_at = $2`, keys, now)
	return err
}

// ClaimPendingCleanupTasks leases a batch of due cleanup tasks so concurrent
// workers do not duplicate deletions.
func (r *UploadArtifactRepo) ClaimPendingCleanupTasks(ctx context.Context, now time.Time, limit int) ([]UploadCleanupTask, error) {
	db := r.database()
	if db == nil {
		return nil, ErrUploadArtifactInvalid
	}
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	leaseUntil := now.Add(5 * time.Minute)
	rows, err := db.Query(ctx, `
        WITH due AS (
            SELECT id FROM upload_cleanup_tasks
            WHERE status = 'pending' AND next_retry_at <= $1
            ORDER BY next_retry_at, id
            LIMIT $2
            FOR UPDATE SKIP LOCKED
        ), claimed AS (
            UPDATE upload_cleanup_tasks AS task
            SET next_retry_at = $3, updated_at = $1
            FROM due
            WHERE task.id = due.id
            RETURNING task.id, task.object_key, task.attempts
        )
        SELECT id, object_key, attempts FROM claimed ORDER BY id`, now, limit, leaseUntil)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	tasks := make([]UploadCleanupTask, 0)
	for rows.Next() {
		var task UploadCleanupTask
		if err := rows.Scan(&task.ID, &task.ObjectKey, &task.Attempts); err != nil {
			return nil, err
		}
		tasks = append(tasks, task)
	}
	return tasks, rows.Err()
}

// CompleteCleanupTask removes a finished cleanup task after object deletion succeeds.
func (r *UploadArtifactRepo) CompleteCleanupTask(ctx context.Context, id int64) error {
	db := r.database()
	if db == nil {
		return ErrUploadArtifactInvalid
	}
	_, err := db.Exec(ctx, `DELETE FROM upload_cleanup_tasks WHERE id = $1`, id)
	return err
}

// FailCleanupTask records a failed deletion attempt with a backoff retry timestamp.
func (r *UploadArtifactRepo) FailCleanupTask(ctx context.Context, id int64, nextRetryAt time.Time, lastErr string) error {
	db := r.database()
	if db == nil {
		return ErrUploadArtifactInvalid
	}
	if len(lastErr) > 500 {
		lastErr = lastErr[:500]
	}
	_, err := db.Exec(ctx, `
        UPDATE upload_cleanup_tasks
        SET status = 'pending',
            attempts = attempts + 1,
            next_retry_at = $2,
            last_error = $3,
            updated_at = CURRENT_TIMESTAMP
        WHERE id = $1`, id, nextRetryAt, lastErr)
	return err
}

// DeleteExpiredUnbound enqueues expired unbound artifacts into the durable cleanup
// queue and returns their keys for compatibility with older callers.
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
            SELECT id FROM upload_artifacts AS ua
            WHERE ua.post_id IS NULL AND ua.expires_at <= $1
              AND NOT EXISTS (
                  SELECT 1 FROM upload_artifacts AS peer
                  WHERE peer.batch_id = ua.batch_id
                    AND (peer.post_id IS NOT NULL OR peer.expires_at > $1)
              )
            ORDER BY ua.id LIMIT $2 FOR UPDATE SKIP LOCKED
        ), deleted AS (
            DELETE FROM upload_artifacts AS artifact USING expired WHERE artifact.id = expired.id
            RETURNING artifact.id, artifact.object_key
        ), enqueued AS (
            INSERT INTO upload_cleanup_tasks (object_key, status, attempts, next_retry_at, updated_at)
            SELECT object_key, 'pending', 0, $1, $1 FROM deleted
            ON CONFLICT (object_key) DO UPDATE SET
                status = 'pending',
                next_retry_at = LEAST(upload_cleanup_tasks.next_retry_at, EXCLUDED.next_retry_at),
                updated_at = $1
            RETURNING object_key
        )
        SELECT object_key FROM enqueued ORDER BY object_key`, now, limit)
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
