package repository

import (
	"context"
	"fmt"
	"time"
)

type RedisPresenceStore struct{}

func NewRedisPresenceStore() *RedisPresenceStore { return &RedisPresenceStore{} }

func (s *RedisPresenceStore) SetOnline(ctx context.Context, userID int64, ttl time.Duration) error {
	return RDB.Set(ctx, presenceKey(userID), time.Now().Unix(), ttl).Err()
}

func (s *RedisPresenceStore) SetOffline(ctx context.Context, userID int64) error {
	return RDB.Del(ctx, presenceKey(userID)).Err()
}

func (s *RedisPresenceStore) IsOnline(ctx context.Context, userID int64) (bool, error) {
	count, err := RDB.Exists(ctx, presenceKey(userID)).Result()
	return count > 0, err
}

// IsOnlineMany uses one MGET for the whole conversation page. Missing keys are
// offline; any Redis error keeps the caller's existing fail-soft behavior.
func (s *RedisPresenceStore) IsOnlineMany(ctx context.Context, userIDs []int64) (map[int64]bool, error) {
	result := make(map[int64]bool, len(userIDs))
	unique := uniquePresenceUsers(userIDs)
	if len(unique) == 0 {
		return result, nil
	}
	keys := make([]string, 0, len(unique))
	for _, userID := range unique {
		keys = append(keys, presenceKey(userID))
	}
	values, err := RDB.MGet(ctx, keys...).Result()
	if err != nil {
		return nil, err
	}
	for index, value := range values {
		if value == nil {
			result[unique[index]] = false
			continue
		}
		result[unique[index]] = true
	}
	return result, nil
}

func uniquePresenceUsers(userIDs []int64) []int64 {
	unique := make([]int64, 0, len(userIDs))
	seen := make(map[int64]struct{}, len(userIDs))
	for _, userID := range userIDs {
		if _, ok := seen[userID]; ok {
			continue
		}
		seen[userID] = struct{}{}
		unique = append(unique, userID)
	}
	return unique
}

func presenceKey(userID int64) string { return fmt.Sprintf("ws:online:%d", userID) }
