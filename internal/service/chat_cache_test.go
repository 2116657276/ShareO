package service

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zhoujianlin/ShareO/internal/model"
	"github.com/zhoujianlin/ShareO/internal/repository"
)

type epochFakeHub struct {
	epoch  atomic.Uint64
	online map[int64]bool
}

func (h *epochFakeHub) SendToUsers([]int64, any) {}
func (h *epochFakeHub) IsOnline(uid int64) bool  { return h.online[uid] }
func (h *epochFakeHub) DisconnectUser(int64)     {}
func (h *epochFakeHub) OnlineEpoch() uint64      { return h.epoch.Load() }

func TestConversationListL1CacheHitEpochAndInvalidation(t *testing.T) {
	now := time.Now()
	var listCalls atomic.Int32
	repo := &countingChatRepo{
		onList: func() { listCalls.Add(1) },
		convs: []model.Conversation{
			{ID: 1, DmKey: "1:2", CreatedAt: now, UpdatedAt: now},
		},
		members: map[int64][]model.ConversationMember{
			1: {
				{ID: 1, ConversationID: 1, UserID: 1, User: &model.User{ID: 1, Username: "alice", Bio: strings.Repeat("a", 600)}},
				{ID: 2, ConversationID: 1, UserID: 2, User: &model.User{ID: 2, Username: "bob", Bio: strings.Repeat("b", 600)}},
			},
		},
	}
	hub := &epochFakeHub{online: map[int64]bool{2: false}}
	svc := NewChatService(repo, nil, hub)

	// 1st call: cold miss, populates L1 JSON + pre-compressed gzip (>=1KB).
	j1, gz1, err := svc.ListConversationsEncoded(context.Background(), 1)
	if err != nil {
		t.Fatalf("1st ListConversationsEncoded: %v", err)
	}
	if listCalls.Load() != 1 {
		t.Fatalf("listCalls = %d, want 1", listCalls.Load())
	}
	if len(gz1) == 0 {
		t.Fatalf("expected pre-compressed gzip bytes for payload len %d", len(j1))
	}
	gr, err := gzip.NewReader(bytes.NewReader(gz1))
	if err != nil {
		t.Fatalf("gzip reader: %v", err)
	}
	unpacked, err := io.ReadAll(gr)
	_ = gr.Close()
	if err != nil || !bytes.Equal(unpacked, j1) {
		t.Fatalf("gzip payload did not match json bytes (err=%v)", err)
	}

	// 2nd call with same epoch: L1 hit, 0 repo calls.
	if _, _, err := svc.ListConversationsEncoded(context.Background(), 1); err != nil {
		t.Fatalf("2nd ListConversationsEncoded: %v", err)
	}
	if listCalls.Load() != 1 {
		t.Fatalf("expected L1 cache hit, got listCalls = %d", listCalls.Load())
	}

	// Bump OnlineEpoch -> cache miss and recompute.
	hub.online[2] = true
	hub.epoch.Add(1)
	j3, _, err := svc.ListConversationsEncoded(context.Background(), 1)
	if err != nil {
		t.Fatalf("3rd ListConversationsEncoded: %v", err)
	}
	if listCalls.Load() != 2 {
		t.Fatalf("expected miss after epoch bump, got listCalls = %d", listCalls.Load())
	}
	if !strings.Contains(string(j3), `"online":true`) {
		t.Fatalf("expected online:true after epoch bump, got %s", string(j3))
	}

	// Global invalidation -> cache miss.
	InvalidateAllConversationCaches()
	if _, _, err := svc.ListConversationsEncoded(context.Background(), 1); err != nil {
		t.Fatalf("4th ListConversationsEncoded: %v", err)
	}
	if listCalls.Load() != 3 {
		t.Fatalf("expected miss after InvalidateAllConversationCaches, got listCalls = %d", listCalls.Load())
	}

	// Warm user 2's cache too, then MarkRead by user 1 -> MUST invalidate BOTH user 1 and peer user 2.
	if _, _, err := svc.ListConversationsEncoded(context.Background(), 2); err != nil {
		t.Fatalf("warm user 2: %v", err)
	}
	if listCalls.Load() != 4 {
		t.Fatalf("expected user 2 miss, got listCalls = %d", listCalls.Load())
	}
	if err := svc.MarkRead(context.Background(), 1, 1, 99); err != nil {
		t.Fatalf("MarkRead: %v", err)
	}
	if _, _, err := svc.ListConversationsEncoded(context.Background(), 2); err != nil {
		t.Fatalf("user 2 after peer MarkRead: %v", err)
	}
	if listCalls.Load() != 5 {
		t.Fatalf("expected peer cache invalidation after MarkRead, got listCalls = %d", listCalls.Load())
	}

	// In-flight invalidation during ListConversationsEncoded must NOT poison cache.
	InvalidateAllConversationCaches()
	invalidateOnce := true
	repo.onList = func() {
		listCalls.Add(1)
		if invalidateOnce {
			invalidateOnce = false
			InvalidateConversationCache(1)
		}
	}
	if _, _, err := svc.ListConversationsEncoded(context.Background(), 1); err != nil {
		t.Fatalf("racy list: %v", err)
	}
	if _, _, err := svc.ListConversationsEncoded(context.Background(), 1); err != nil {
		t.Fatalf("follow-up list: %v", err)
	}
	if listCalls.Load() != 7 {
		t.Fatalf("expected stale in-flight result not cached (2 calls), got listCalls = %d", listCalls.Load())
	}
	svc.Close()
}

func TestConversationCachePerUserGenCloseAndEmptyPreviews(t *testing.T) {
	baseCount := registeredConversationCacheCount()
	now := time.Now()
	var listCalls atomic.Int32
	var followedAtCalls atomic.Int32
	repo := &countingChatRepo{
		convs: []model.Conversation{
			{ID: 1, DmKey: "1:2", CreatedAt: now, UpdatedAt: now},
		},
		members: map[int64][]model.ConversationMember{
			1: {
				{ID: 1, ConversationID: 1, UserID: 1, User: &model.User{ID: 1, Username: "alice", Bio: strings.Repeat("a", 600)}},
				{ID: 2, ConversationID: 1, UserID: 2, User: &model.User{ID: 2, Username: "bob", Bio: strings.Repeat("b", 600)}},
			},
		},
		onFollowedAt: func() { followedAtCalls.Add(1) },
	}
	hub := &epochFakeHub{online: map[int64]bool{}}
	svc := NewChatService(repo, nil, hub)
	if registeredConversationCacheCount() != baseCount+1 {
		t.Fatalf("registry count = %d, want %d", registeredConversationCacheCount(), baseCount+1)
	}

	// Invalidate an UNRELATED user (user 99) while user 1's list is in flight -> user 1's fill MUST still succeed!
	invalidateOtherOnce := true
	repo.onList = func() {
		listCalls.Add(1)
		if invalidateOtherOnce {
			invalidateOtherOnce = false
			InvalidateConversationCache(99)
		}
	}
	if _, _, err := svc.ListConversationsEncoded(context.Background(), 1); err != nil {
		t.Fatalf("1st ListConversationsEncoded: %v", err)
	}
	if _, _, err := svc.ListConversationsEncoded(context.Background(), 1); err != nil {
		t.Fatalf("2nd ListConversationsEncoded: %v", err)
	}
	if listCalls.Load() != 1 {
		t.Fatalf("unrelated user invalidation aborted user 1 cache fill: listCalls = %d, want 1", listCalls.Load())
	}

	// Empty previews must NOT call GetFollowedAt.
	followedAtCalls.Store(0)
	empty, err := svc.buildConversationPreviews(context.Background(), 1, []repository.ConversationPreview{})
	if err != nil {
		t.Fatalf("buildConversationPreviews empty: %v", err)
	}
	if len(empty) != 0 {
		t.Fatalf("expected 0 conversations, got %d", len(empty))
	}
	if followedAtCalls.Load() != 0 {
		t.Fatalf("GetFollowedAt called %d times on empty previews, want 0", followedAtCalls.Load())
	}

	// Concurrent encodeConversationResponse with sync.Pool produces valid independent gzip buffers.
	sample := []ConversationWithMeta{{
		Conversation: model.Conversation{ID: 1, DmKey: "1:2", CreatedAt: now, UpdatedAt: now},
		Members:      repo.members[1],
	}}
	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			j, gz, encErr := encodeConversationResponse(sample)
			if encErr != nil || len(gz) == 0 {
				errs <- encErr
				return
			}
			gr, grErr := gzip.NewReader(bytes.NewReader(gz))
			if grErr != nil {
				errs <- grErr
				return
			}
			out, rdErr := io.ReadAll(gr)
			_ = gr.Close()
			if rdErr != nil || !bytes.Equal(out, j) {
				errs <- io.ErrUnexpectedEOF
			}
		}()
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		if e != nil {
			t.Fatalf("concurrent encodeConversationResponse error: %v", e)
		}
	}

	// Close unregisters cache from global registry.
	svc.Close()
	if registeredConversationCacheCount() != baseCount {
		t.Fatalf("registry count after Close = %d, want %d", registeredConversationCacheCount(), baseCount)
	}
}

type countingChatRepo struct {
	onList       func()
	onFollowedAt func()
	convs        []model.Conversation
	members      map[int64][]model.ConversationMember
}

func (r *countingChatRepo) ValidateActiveUsers(context.Context, []int64) error { return nil }
func (r *countingChatRepo) EnsureDM(context.Context, int64, int64) (*model.Conversation, error) {
	return &r.convs[0], nil
}
func (r *countingChatRepo) GetConversation(context.Context, int64) (*model.Conversation, error) {
	return &r.convs[0], nil
}
func (r *countingChatRepo) ListConversations(context.Context, int64) ([]model.Conversation, error) {
	if r.onList != nil {
		r.onList()
	}
	return r.convs, nil
}
func (r *countingChatRepo) GetFollowedAt(context.Context, int64, []int64) (map[int64]time.Time, error) {
	if r.onFollowedAt != nil {
		r.onFollowedAt()
	}
	return map[int64]time.Time{}, nil
}
func (r *countingChatRepo) IsMember(context.Context, int64, int64) (bool, error) { return true, nil }
func (r *countingChatRepo) GetMembers(_ context.Context, convID int64) ([]model.ConversationMember, error) {
	return r.members[convID], nil
}
func (r *countingChatRepo) CreateMessage(context.Context, *model.Message) error { return nil }
func (r *countingChatRepo) GetMessageByID(context.Context, int64) (*model.Message, error) {
	return nil, nil
}
func (r *countingChatRepo) CreateBotReply(context.Context, int64, int64, string, []model.BotCitation) (*model.Message, bool, error) {
	return nil, false, nil
}
func (r *countingChatRepo) VisiblePostIDs(context.Context, []int64) (map[int64]struct{}, error) {
	return map[int64]struct{}{}, nil
}
func (r *countingChatRepo) GetMessages(context.Context, int64, int64, int64, int) ([]model.Message, error) {
	return nil, nil
}
func (r *countingChatRepo) GetLastMessage(context.Context, int64) (*model.Message, error) {
	return nil, nil
}
func (r *countingChatRepo) GetRecentMessages(context.Context, int64, int) ([]model.Message, error) {
	return nil, nil
}
func (r *countingChatRepo) UpdateReadMarker(context.Context, int64, int64, int64) error { return nil }
func (r *countingChatRepo) GetUnreadCount(context.Context, int64) (int64, error)        { return 0, nil }
func (r *countingChatRepo) GetConversationUnreadCount(context.Context, int64, int64) (int64, error) {
	return 0, nil
}
func (r *countingChatRepo) SearchActiveUsers(context.Context, string, int64, int) ([]model.User, error) {
	return nil, nil
}
