package queue

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/redis/go-redis/v9"
)

const (
	StreamIndexPost = "shareo:stream:index_post"
	StreamBotTasks  = "shareo:stream:bot_tasks"
	ConsumerGroup   = "ai-workers"
)

type Queue struct {
	rdb *redis.Client
}

func New(rdb *redis.Client) *Queue {
	return &Queue{rdb: rdb}
}

// PublishIndexPost publishes an index action to the post indexing stream.
// Intentionally does NOT pass MAXLEN so unconsumed messages are never evicted.
func (q *Queue) PublishIndexPost(ctx context.Context, action string, postID int64) error {
	return q.rdb.XAdd(ctx, &redis.XAddArgs{
		Stream: StreamIndexPost,
		Values: map[string]interface{}{"action": action, "post_id": fmt.Sprintf("%d", postID)},
	}).Err()
}

// PublishBotTask publishes a bot task to the bot tasks stream.
// Intentionally does NOT pass MAXLEN so unconsumed messages are never evicted.
func (q *Queue) PublishBotTask(ctx context.Context, convID, msgID int64) error {
	return q.rdb.XAdd(ctx, &redis.XAddArgs{
		Stream: StreamBotTasks,
		Values: map[string]interface{}{
			"conversation_id": fmt.Sprintf("%d", convID),
			"message_id":      fmt.Sprintf("%d", msgID),
		},
	}).Err()
}

// streamTrimBackend abstracts the Redis 7 stream inspection and XTRIM MINID commands.
type streamTrimBackend interface {
	XInfoGroups(ctx context.Context, stream string) ([]redis.XInfoGroup, error)
	XPending(ctx context.Context, stream, group string) (*redis.XPending, error)
	XTrimMinID(ctx context.Context, stream, minID string) (int64, error)
}

type redisTrimAdapter struct {
	rdb *redis.Client
}

func (a redisTrimAdapter) XInfoGroups(ctx context.Context, stream string) ([]redis.XInfoGroup, error) {
	return a.rdb.XInfoGroups(ctx, stream).Result()
}

func (a redisTrimAdapter) XPending(ctx context.Context, stream, group string) (*redis.XPending, error) {
	return a.rdb.XPending(ctx, stream, group).Result()
}

func (a redisTrimAdapter) XTrimMinID(ctx context.Context, stream, minID string) (int64, error) {
	return a.rdb.XTrimMinID(ctx, stream, minID).Result()
}

// SafeTrimStream trims only entries strictly older than every consumer group's
// smallest pending ID and last-delivered ID (Redis 7 compatible XTRIM MINID).
// If group state is absent or cannot be verified, trimming is skipped rather
// than risking silent loss of pending or undelivered messages.
func (q *Queue) SafeTrimStream(ctx context.Context, stream string) (int64, error) {
	if q == nil || q.rdb == nil {
		return 0, nil
	}
	return safeTrimStream(ctx, redisTrimAdapter{rdb: q.rdb}, stream)
}

// TrimManagedStreams runs consumer-group-safe XTRIM MINID on all ShareO streams.
func (q *Queue) TrimManagedStreams(ctx context.Context) error {
	var firstErr error
	for _, stream := range []string{StreamIndexPost, StreamBotTasks} {
		if _, err := q.SafeTrimStream(ctx, stream); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func safeTrimStream(ctx context.Context, backend streamTrimBackend, stream string) (int64, error) {
	groups, err := backend.XInfoGroups(ctx, stream)
	if err != nil {
		// Stream may not exist yet or Redis is temporarily unavailable: never trim blindly.
		if strings.Contains(err.Error(), "no such key") {
			return 0, nil
		}
		return 0, err
	}
	if len(groups) == 0 {
		return 0, nil
	}

	var safeMinID string
	for _, group := range groups {
		lastDelivered := strings.TrimSpace(group.LastDeliveredID)
		if lastDelivered == "" || lastDelivered == "0-0" {
			return 0, nil
		}
		if _, _, ok := parseStreamID(lastDelivered); !ok {
			return 0, nil
		}
		groupBound := lastDelivered
		if group.Pending > 0 {
			pending, err := backend.XPending(ctx, stream, group.Name)
			if err != nil {
				return 0, err
			}
			if pending == nil || strings.TrimSpace(pending.Lower) == "" {
				return 0, nil
			}
			if _, _, ok := parseStreamID(pending.Lower); !ok {
				return 0, nil
			}
			if compareStreamID(pending.Lower, groupBound) < 0 {
				groupBound = pending.Lower
			}
		}
		if safeMinID == "" || compareStreamID(groupBound, safeMinID) < 0 {
			safeMinID = groupBound
		}
	}
	if safeMinID == "" || safeMinID == "0-0" {
		return 0, nil
	}
	return backend.XTrimMinID(ctx, stream, safeMinID)
}

func parseStreamID(id string) (uint64, uint64, bool) {
	parts := strings.Split(strings.TrimSpace(id), "-")
	if len(parts) != 2 {
		return 0, 0, false
	}
	ms, err1 := strconv.ParseUint(parts[0], 10, 64)
	seq, err2 := strconv.ParseUint(parts[1], 10, 64)
	if err1 != nil || err2 != nil {
		return 0, 0, false
	}
	return ms, seq, true
}

func compareStreamID(a, b string) int {
	aMS, aSeq, aOK := parseStreamID(a)
	bMS, bSeq, bOK := parseStreamID(b)
	if !aOK || !bOK {
		return strings.Compare(a, b)
	}
	if aMS != bMS {
		if aMS < bMS {
			return -1
		}
		return 1
	}
	if aSeq != bSeq {
		if aSeq < bSeq {
			return -1
		}
		return 1
	}
	return 0
}
