package queue

import (
	"context"
	"errors"
	"testing"

	"github.com/redis/go-redis/v9"
)

type fakeTrimBackend struct {
	groups       []redis.XInfoGroup
	groupsErr    error
	pending      map[string]*redis.XPending
	pendingErr   map[string]error
	trimmedMinID string
	trimCalls    int
}

func (f *fakeTrimBackend) XInfoGroups(context.Context, string) ([]redis.XInfoGroup, error) {
	return f.groups, f.groupsErr
}

func (f *fakeTrimBackend) XPending(_ context.Context, _ string, group string) (*redis.XPending, error) {
	if err := f.pendingErr[group]; err != nil {
		return nil, err
	}
	return f.pending[group], nil
}

func (f *fakeTrimBackend) XTrimMinID(_ context.Context, _ string, minID string) (int64, error) {
	f.trimCalls++
	f.trimmedMinID = minID
	return 5, nil
}

func TestSafeTrimStreamProtectsPendingAndUndeliveredMessages(t *testing.T) {
	backend := &fakeTrimBackend{
		groups: []redis.XInfoGroup{
			{Name: "ai-workers", Pending: 2, LastDeliveredID: "1700000000100-0"},
			{Name: "audit-workers", Pending: 0, LastDeliveredID: "1700000000080-5"},
		},
		pending: map[string]*redis.XPending{
			"ai-workers": {Count: 2, Lower: "1700000000050-0", Higher: "1700000000090-0"},
		},
	}

	trimmed, err := safeTrimStream(context.Background(), backend, StreamBotTasks)
	if err != nil {
		t.Fatalf("safeTrimStream error: %v", err)
	}
	if trimmed != 5 || backend.trimCalls != 1 {
		t.Fatalf("trimmed=%d calls=%d, want 5 and 1", trimmed, backend.trimCalls)
	}
	if backend.trimmedMinID != "1700000000050-0" {
		t.Fatalf("trimmedMinID = %q, want oldest pending 1700000000050-0", backend.trimmedMinID)
	}
}

func TestSafeTrimStreamRespectsSlowerGroupUndeliveredCursor(t *testing.T) {
	backend := &fakeTrimBackend{
		groups: []redis.XInfoGroup{
			{Name: "fast", Pending: 0, LastDeliveredID: "1700000000200-0"},
			{Name: "slow", Pending: 0, LastDeliveredID: "1700000000040-2"},
		},
	}

	_, err := safeTrimStream(context.Background(), backend, StreamIndexPost)
	if err != nil {
		t.Fatalf("safeTrimStream error: %v", err)
	}
	if backend.trimmedMinID != "1700000000040-2" {
		t.Fatalf("trimmedMinID = %q, want slower group cursor 1700000000040-2", backend.trimmedMinID)
	}
}

func TestSafeTrimStreamSkipsWhenGroupStateUnknownOrEmpty(t *testing.T) {
	cases := []struct {
		name    string
		backend *fakeTrimBackend
		wantErr bool
	}{
		{
			name:    "no groups",
			backend: &fakeTrimBackend{},
		},
		{
			name: "missing stream key",
			backend: &fakeTrimBackend{
				groupsErr: errors.New("ERR no such key"),
			},
		},
		{
			name: "undelivered 0-0 group",
			backend: &fakeTrimBackend{
				groups: []redis.XInfoGroup{{Name: "ai-workers", Pending: 0, LastDeliveredID: "0-0"}},
			},
		},
		{
			name: "pending lookup error",
			backend: &fakeTrimBackend{
				groups:     []redis.XInfoGroup{{Name: "ai-workers", Pending: 1, LastDeliveredID: "1700000000100-0"}},
				pendingErr: map[string]error{"ai-workers": errors.New("redis timeout")},
			},
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := safeTrimStream(context.Background(), tc.backend, StreamBotTasks)
			if tc.wantErr && err == nil {
				t.Fatal("expected error")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tc.backend.trimCalls != 0 {
				t.Fatalf("trimCalls = %d, want 0 (must skip trim when group state is unknown)", tc.backend.trimCalls)
			}
		})
	}
}
