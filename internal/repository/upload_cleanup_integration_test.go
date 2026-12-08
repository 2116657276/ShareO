//go:build integration

package repository

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/zhoujianlin/ShareO/internal/model"
)

func TestUploadArtifactDurableCleanupAndBatchMutexIntegration(t *testing.T) {
	db := openChatIntegrationDB(t)
	ctx := context.Background()
	repo := NewUploadArtifactRepo(db)
	user := insertIntegrationUser(t, ctx, db, model.User{
		Username:     fmt.Sprintf("cleanup_user_%d", time.Now().UnixNano()),
		PasswordHash: "hash",
		Status:       model.UserStatusActive,
	})
	t.Cleanup(func() {
		cleanupIntegrationRows(t, db, `DELETE FROM users WHERE id = $1`, user.ID)
	})

	expiredBatch := uuid.New().String()
	expiredKeys := []string{
		fmt.Sprintf("posts/original/test/%s.jpg", expiredBatch),
		fmt.Sprintf("posts/medium/test/%s.jpg", expiredBatch),
		fmt.Sprintf("posts/thumb/test/%s.jpg", expiredBatch),
	}
	past := time.Now().Add(-2 * time.Hour)
	if err := repo.Register(ctx, user.ID, expiredBatch, expiredKeys, past); err != nil {
		t.Fatalf("Register expired batch: %v", err)
	}
	t.Cleanup(func() {
		cleanupIntegrationRows(t, db, `DELETE FROM upload_cleanup_tasks WHERE object_key = ANY($1::text[])`, expiredKeys)
		cleanupIntegrationRows(t, db, `DELETE FROM upload_artifacts WHERE object_key = ANY($1::text[])`, expiredKeys)
	})

	// Enqueue expired unbound artifacts atomically into upload_cleanup_tasks.
	count, err := repo.EnqueueExpiredUnbound(ctx, time.Now(), 100)
	if err != nil {
		t.Fatalf("EnqueueExpiredUnbound: %v", err)
	}
	if count < 3 {
		t.Fatalf("enqueued count = %d, want >= 3", count)
	}

	tasks, err := repo.ClaimPendingCleanupTasks(ctx, time.Now(), 100)
	if err != nil {
		t.Fatalf("ClaimPendingCleanupTasks: %v", err)
	}
	found := make(map[string]UploadCleanupTask)
	for _, task := range tasks {
		for _, key := range expiredKeys {
			if task.ObjectKey == key {
				found[key] = task
			}
		}
	}
	if len(found) != 3 {
		t.Fatalf("claimed %d of 3 expired keys: %v", len(found), found)
	}

	// Simulate failure + backoff retry on one task, completion on the other two.
	failTask := found[expiredKeys[0]]
	retryAt := time.Now().Add(2 * time.Minute)
	if err := repo.FailCleanupTask(ctx, failTask.ID, retryAt, "temporary R2 error"); err != nil {
		t.Fatalf("FailCleanupTask: %v", err)
	}
	for _, key := range expiredKeys[1:] {
		if err := repo.CompleteCleanupTask(ctx, found[key].ID); err != nil {
			t.Fatalf("CompleteCleanupTask(%s): %v", key, err)
		}
	}

	// Task backed off to future should NOT be claimed immediately, but IS claimed after retryAt.
	tasksNow, err := repo.ClaimPendingCleanupTasks(ctx, time.Now(), 100)
	if err != nil {
		t.Fatalf("ClaimPendingCleanupTasks(now): %v", err)
	}
	for _, task := range tasksNow {
		if task.ID == failTask.ID {
			t.Fatalf("failed task %d claimed before next_retry_at", failTask.ID)
		}
	}
	tasksLater, err := repo.ClaimPendingCleanupTasks(ctx, retryAt.Add(time.Second), 100)
	if err != nil {
		t.Fatalf("ClaimPendingCleanupTasks(later): %v", err)
	}
	reclaimed := false
	for _, task := range tasksLater {
		if task.ID == failTask.ID && task.Attempts == 1 {
			reclaimed = true
		}
	}
	if !reclaimed {
		t.Fatalf("expected failed task %d with attempts=1 to be reclaimed after retryAt", failTask.ID)
	}
	if err := repo.CompleteCleanupTask(ctx, failTask.ID); err != nil {
		t.Fatalf("CompleteCleanupTask(reclaimed): %v", err)
	}
}

func TestIsApprovedImageCoversArtifactsAndPostImagesIntegration(t *testing.T) {
	db := openChatIntegrationDB(t)
	ctx := context.Background()
	prevDB := DB
	DB = db
	t.Cleanup(func() { DB = prevDB })

	user := insertIntegrationUser(t, ctx, db, model.User{
		Username:     fmt.Sprintf("img_vis_user_%d", time.Now().UnixNano()),
		PasswordHash: "hash",
		Status:       model.UserStatusActive,
	})
	t.Cleanup(func() {
		cleanupIntegrationRows(t, db, `DELETE FROM users WHERE id = $1`, user.ID)
	})
	batchID := uuid.New().String()
	origKey := fmt.Sprintf("posts/original/test/%s.jpg", batchID)
	medKey := fmt.Sprintf("posts/medium/test/%s.jpg", batchID)
	thumbKey := fmt.Sprintf("posts/thumb/test/%s.jpg", batchID)
	allKeys := []string{origKey, medKey, thumbKey}

	artifactRepo := NewUploadArtifactRepo(db)
	if err := artifactRepo.Register(ctx, user.ID, batchID, allKeys, time.Now().Add(time.Hour)); err != nil {
		t.Fatalf("Register: %v", err)
	}

	postRepo := NewPostRepo()
	post := &model.Post{
		UserID:     user.ID,
		Content:    "integration visibility test",
		CoverImage: "/api/v1/images/" + medKey,
		Status:     model.StatusPending,
		Images:     []model.PostImage{{ImageURL: "/api/v1/images/" + medKey, SortOrder: 0}},
	}
	if err := postRepo.CreateWithUploadedArtifacts(ctx, user.ID, post); err != nil {
		t.Fatalf("CreateWithUploadedArtifacts: %v", err)
	}
	t.Cleanup(func() {
		cleanupIntegrationRows(t, db, `DELETE FROM upload_artifacts WHERE object_key = ANY($1::text[])`, allKeys)
		cleanupIntegrationRows(t, db, `DELETE FROM post_images WHERE post_id = $1`, post.ID)
		cleanupIntegrationRows(t, db, `DELETE FROM posts WHERE id = $1`, post.ID)
	})

	// Pending post must not be visible.
	visible, err := postRepo.IsApprovedImage(ctx, thumbKey)
	if err != nil || visible {
		t.Fatalf("pending post visibility = %v, err = %v; want false, nil", visible, err)
	}

	// Approve post -> all batch variants (including thumb not in post_images) must be visible.
	if _, err := db.Exec(ctx, `UPDATE posts SET status = 'approved' WHERE id = $1`, post.ID); err != nil {
		t.Fatalf("approve post: %v", err)
	}
	for _, key := range allKeys {
		visible, err := postRepo.IsApprovedImage(ctx, key)
		if err != nil || !visible {
			t.Fatalf("approved post visibility(%s) = %v, err = %v; want true, nil", key, visible, err)
		}
	}

	// Remove upload_artifacts row to verify post_images fallback + idx_post_images_url.
	if _, err := db.Exec(ctx, `DELETE FROM upload_artifacts WHERE object_key = $1`, medKey); err != nil {
		t.Fatalf("delete artifact: %v", err)
	}
	visible, err = postRepo.IsApprovedImage(ctx, medKey)
	if err != nil || !visible {
		t.Fatalf("post_images fallback visibility = %v, err = %v; want true, nil", visible, err)
	}
}
