//go:build integration

package service

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"github.com/zhoujianlin/ShareO/internal/model"
	"github.com/zhoujianlin/ShareO/internal/repository"
)

func TestFeedServiceLowPostCountHitsRedisCacheAndInvalidationOrder(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("SHAREO_TEST_POSTGRES_DSN"))
	redisURL := strings.TrimSpace(os.Getenv("SHAREO_TEST_REDIS_URL"))
	if dsn == "" || redisURL == "" {
		t.Skip("SHAREO_TEST_POSTGRES_DSN or SHAREO_TEST_REDIS_URL not set")
	}

	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("pgxpool.New: %v", err)
	}
	t.Cleanup(pool.Close)

	opt, err := redis.ParseURL(redisURL)
	if err != nil {
		t.Fatalf("redis.ParseURL: %v", err)
	}
	rdb := redis.NewClient(opt)
	t.Cleanup(func() { _ = rdb.Close() })

	prevDB, prevRDB := repository.DB, repository.RDB
	repository.DB = pool
	repository.RDB = rdb
	t.Cleanup(func() {
		repository.DB = prevDB
		repository.RDB = prevRDB
		InvalidateFeedL1Cache()
	})
	InvalidateFeedL1Cache()

	// Seed a single approved post.
	var uid int64
	if err := pool.QueryRow(ctx, `
		INSERT INTO users (username, password_hash, email, role, status)
		VALUES ('feed_lowcount_user_' || extract(epoch from clock_timestamp())::bigint, 'hash', 'feed_low@test.local', 'user', 1)
		RETURNING id`).Scan(&uid); err != nil {
		t.Fatalf("insert user: %v", err)
	}
	var postID int64
	if err := pool.QueryRow(ctx, `
		INSERT INTO posts (user_id, content, cover_image, status, is_deleted)
		VALUES ($1, 'low count cached post', '/api/v1/images/posts/medium/a.jpg', 'approved', 0)
		RETURNING id`, uid).Scan(&postID); err != nil {
		t.Fatalf("insert post: %v", err)
	}

	// Put a 1-post Redis feed cache (len=1, total=1) while PageSize=20.
	payload, _ := json.Marshal(cachedFeedData{PostIDs: []int64{postID}, Total: 1})
	if err := rdb.Set(ctx, "feed:latest:page1", payload, time.Minute).Err(); err != nil {
		t.Fatalf("redis set: %v", err)
	}

	svc := NewFeedService()
	posts, total, err := svc.loadPublicFeedPage(FeedReq{Sort: model.SortLatest, Page: 1, PageSize: 20})
	if err != nil {
		t.Fatalf("loadPublicFeedPage: %v", err)
	}
	if total != 1 || len(posts) != 1 || posts[0].ID != postID {
		t.Fatalf("got len=%d total=%d, want 1 post (id=%d) from Redis cache", len(posts), total, postID)
	}

	// Verify InvalidateCache deletes Redis key and clears L1.
	genBefore := defaultFeedL1.generation()
	svc.InvalidateCache()
	if defaultFeedL1.generation() == genBefore {
		t.Fatal("expected L1 generation to advance after InvalidateCache")
	}
	if exists, err := rdb.Exists(ctx, "feed:latest:page1").Result(); err != nil || exists != 0 {
		t.Fatalf("expected feed:latest:page1 deleted from Redis, exists=%d err=%v", exists, err)
	}
}
