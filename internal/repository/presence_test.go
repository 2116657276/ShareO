package repository

import (
	"context"
	"testing"
)

func TestRedisPresenceManyEmptyInputDoesNotTouchRedis(t *testing.T) {
	previous := RDB
	RDB = nil
	t.Cleanup(func() { RDB = previous })

	result, err := new(RedisPresenceStore).IsOnlineMany(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(result) != 0 {
		t.Fatalf("result=%v, want empty", result)
	}
}

func TestUniquePresenceUsersKeepsFirstOccurrence(t *testing.T) {
	got := uniquePresenceUsers([]int64{3, 1, 3, 2, 1})
	want := []int64{3, 1, 2}
	if len(got) != len(want) {
		t.Fatalf("got=%v, want %v", got, want)
	}
	for index := range want {
		if got[index] != want[index] {
			t.Fatalf("got=%v, want %v", got, want)
		}
	}
}
