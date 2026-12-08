package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/zhoujianlin/ShareO/internal/repository"
)

type fakeUploadArtifactCleaner struct {
	tasks     []repository.UploadCleanupTask
	enqueued  bool
	completed []int64
	failed    map[int64]time.Time
}

func (f *fakeUploadArtifactCleaner) EnqueueExpiredUnbound(context.Context, time.Time, int) (int, error) {
	f.enqueued = true
	return len(f.tasks), nil
}

func (f *fakeUploadArtifactCleaner) ClaimPendingCleanupTasks(context.Context, time.Time, int) ([]repository.UploadCleanupTask, error) {
	return f.tasks, nil
}

func (f *fakeUploadArtifactCleaner) CompleteCleanupTask(_ context.Context, id int64) error {
	f.completed = append(f.completed, id)
	return nil
}

func (f *fakeUploadArtifactCleaner) FailCleanupTask(_ context.Context, id int64, nextRetryAt time.Time, _ string) error {
	if f.failed == nil {
		f.failed = make(map[int64]time.Time)
	}
	f.failed[id] = nextRetryAt
	return nil
}

func TestCleanupExpiredUploadArtifactsRemovesCollectedObjects(t *testing.T) {
	cleaner := &fakeUploadArtifactCleaner{
		tasks: []repository.UploadCleanupTask{
			{ID: 1, ObjectKey: "posts/original/old.jpg", Attempts: 0},
			{ID: 2, ObjectKey: "posts/thumb/old.jpg", Attempts: 0},
		},
	}
	var removed []string
	err := cleanupExpiredUploadArtifacts(
		context.Background(),
		cleaner,
		func(_ context.Context, key string) error {
			removed = append(removed, key)
			return nil
		},
	)
	if err != nil {
		t.Fatalf("cleanupExpiredUploadArtifacts error: %v", err)
	}
	if !cleaner.enqueued {
		t.Fatal("expected EnqueueExpiredUnbound to be called")
	}
	if len(removed) != 2 || removed[0] != "posts/original/old.jpg" || removed[1] != "posts/thumb/old.jpg" {
		t.Fatalf("removed keys = %v", removed)
	}
	if len(cleaner.completed) != 2 || cleaner.completed[0] != 1 || cleaner.completed[1] != 2 {
		t.Fatalf("completed task IDs = %v, want [1 2]", cleaner.completed)
	}
}

func TestCleanupExpiredUploadArtifactsBacksOffOnDeleteFailure(t *testing.T) {
	cleaner := &fakeUploadArtifactCleaner{
		tasks: []repository.UploadCleanupTask{
			{ID: 10, ObjectKey: "posts/original/fail.jpg", Attempts: 2},
			{ID: 11, ObjectKey: "posts/thumb/ok.jpg", Attempts: 0},
		},
	}
	before := time.Now()
	err := cleanupExpiredUploadArtifacts(
		context.Background(),
		cleaner,
		func(_ context.Context, key string) error {
			if key == "posts/original/fail.jpg" {
				return errors.New("temporary storage error")
			}
			return nil
		},
	)
	if err == nil {
		t.Fatal("expected error when one deletion fails")
	}
	if len(cleaner.completed) != 1 || cleaner.completed[0] != 11 {
		t.Fatalf("completed = %v, want [11]", cleaner.completed)
	}
	retryAt, ok := cleaner.failed[10]
	if !ok {
		t.Fatal("expected failed task 10 to be scheduled for retry")
	}
	if retryAt.Before(before.Add(3 * time.Minute)) {
		t.Fatalf("retryAt = %v, expected backoff >= 4m for attempts=2", retryAt.Sub(before))
	}
}
