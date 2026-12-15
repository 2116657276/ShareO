//go:build integration

package queue

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

func TestSafeTrimStreamRealRedis7Integration(t *testing.T) {
	redisURL := os.Getenv("SHAREO_TEST_REDIS_URL")
	if redisURL == "" {
		t.Skip("SHAREO_TEST_REDIS_URL is not set")
	}
	opts, err := redis.ParseURL(redisURL)
	if err != nil {
		t.Fatalf("parse redis url: %v", err)
	}
	rdb := redis.NewClient(opts)
	defer rdb.Close()

	ctx := context.Background()
	stream := fmt.Sprintf("shareo:test:trim:%d", time.Now().UnixNano())
	defer rdb.Del(ctx, stream)

	q := New(rdb)

	// Missing stream key should safely return 0, nil.
	trimmed, err := q.SafeTrimStream(ctx, stream)
	if err != nil || trimmed != 0 {
		t.Fatalf("missing stream trim = (%d, %v), want (0, nil)", trimmed, err)
	}

	// Add 3 entries and create consumer group starting at 0.
	id1, err := rdb.XAdd(ctx, &redis.XAddArgs{Stream: stream, Values: map[string]any{"n": "1"}}).Result()
	if err != nil {
		t.Fatalf("XAdd 1: %v", err)
	}
	id2, err := rdb.XAdd(ctx, &redis.XAddArgs{Stream: stream, Values: map[string]any{"n": "2"}}).Result()
	if err != nil {
		t.Fatalf("XAdd 2: %v", err)
	}
	id3, err := rdb.XAdd(ctx, &redis.XAddArgs{Stream: stream, Values: map[string]any{"n": "3"}}).Result()
	if err != nil {
		t.Fatalf("XAdd 3: %v", err)
	}

	if err := rdb.XGroupCreate(ctx, stream, ConsumerGroup, "0").Err(); err != nil {
		t.Fatalf("XGroupCreate: %v", err)
	}

	// Group has not delivered anything yet (last-delivered-id = 0-0): must NOT trim.
	trimmed, err = q.SafeTrimStream(ctx, stream)
	if err != nil || trimmed != 0 {
		t.Fatalf("undelivered group trim = (%d, %v), want (0, nil)", trimmed, err)
	}

	// Read id1 and id2; ACK id1, leave id2 pending, leave id3 undelivered.
	if _, err := rdb.XReadGroup(ctx, &redis.XReadGroupArgs{
		Group:    ConsumerGroup,
		Consumer: "c1",
		Streams:  []string{stream, ">"},
		Count:    2,
	}).Result(); err != nil {
		t.Fatalf("XReadGroup: %v", err)
	}
	if err := rdb.XAck(ctx, stream, ConsumerGroup, id1).Err(); err != nil {
		t.Fatalf("XAck id1: %v", err)
	}

	// SafeTrimStream must trim id1 (< id2) while preserving pending id2 and undelivered id3.
	trimmed, err = q.SafeTrimStream(ctx, stream)
	if err != nil {
		t.Fatalf("SafeTrimStream: %v", err)
	}
	if trimmed != 1 {
		t.Fatalf("trimmed = %d, want 1 (only %s)", trimmed, id1)
	}
	entries, err := rdb.XRange(ctx, stream, "-", "+").Result()
	if err != nil {
		t.Fatalf("XRange: %v", err)
	}
	if len(entries) != 2 || entries[0].ID != id2 || entries[1].ID != id3 {
		t.Fatalf("remaining entries = %v, want [%s %s]", entries, id2, id3)
	}
}

func TestBotReplayRepairsLostEntryWithoutDuplicatingLiveWork(t *testing.T) {
	url := os.Getenv("SHAREO_TEST_REDIS_URL")
	if url == "" {
		t.Skip("requires test Redis")
	}
	opts, err := redis.ParseURL(url)
	if err != nil {
		t.Fatal(err)
	}
	rdb := redis.NewClient(opts)
	defer rdb.Close()
	ctx := context.Background()
	stream := fmt.Sprintf("shareo:test:bot:%d", time.Now().UnixNano())
	defer rdb.Del(ctx, stream, stream+":delivery:42")
	q := New(rdb)
	publish := func() string {
		t.Helper()
		if err := q.publishBotTask(ctx, stream, 7, 42, true); err != nil {
			t.Fatal(err)
		}
		rows, err := rdb.XRange(ctx, stream, "-", "+").Result()
		if err != nil || len(rows) != 1 || rows[0].Values["message_id"] != "42" || rows[0].Values["conversation_id"] != "7" {
			t.Fatalf("rows=%v err=%v", rows, err)
		}
		return rows[0].ID
	}
	legacy, err := rdb.XAdd(ctx, &redis.XAddArgs{Stream: stream, Values: map[string]any{"message_id": "42", "conversation_id": "7"}}).Result()
	if err != nil {
		t.Fatal(err)
	}
	id := publish()
	if id != legacy {
		t.Fatal("legacy stream entry duplicated")
	}
	if err := rdb.XGroupCreate(ctx, stream, ConsumerGroup, "0").Err(); err != nil {
		t.Fatal(err)
	}
	if err := rdb.XReadGroup(ctx, &redis.XReadGroupArgs{Group: ConsumerGroup, Consumer: "slow", Streams: []string{stream, ">"}, Block: -1}).Err(); err != nil {
		t.Fatal(err)
	}
	if publish() != id {
		t.Fatal("duplicated in-flight job")
	}
	if err := rdb.XDel(ctx, stream, id).Err(); err != nil {
		t.Fatal(err)
	}
	if next := publish(); next == id || publish() != next {
		t.Fatal("lost job not repaired exactly once")
	}
}
