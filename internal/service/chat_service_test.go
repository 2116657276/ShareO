package service

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/zhoujianlin/ShareO/internal/model"
	"github.com/zhoujianlin/ShareO/internal/repository"
	"gorm.io/gorm"
)

type fakeChatRepo struct {
	conversation    *model.Conversation
	isMember        bool
	unread          int64
	validatedIDs    []int64
	createdMsg      *model.Message
	markReadErr     error
	requestedPage   [3]int64
	members         []model.ConversationMember
	recent          []model.Message
	visible         map[int64]struct{}
	visibilityCalls int
	messages        []model.Message
	messageByID     *model.Message
	botReply        *model.Message
	botCreated      bool
	followedAt      map[int64]time.Time
}

type fakeBudgetChatRepo struct {
	*fakeChatRepo
	pending int64
	err     error
}

type capacityOutboxChatRepo struct {
	*fakeChatRepo
	fakeBotOutbox
}

type fakePreviewChatRepo struct {
	*fakeChatRepo
	previews []repository.ConversationPreview
}

func (f *fakePreviewChatRepo) ListConversationPreviews(context.Context, int64) ([]repository.ConversationPreview, error) {
	return f.previews, nil
}

func (f *capacityOutboxChatRepo) CreateMessageWithBotTask(context.Context, *model.Message, bool) error {
	return repository.ErrBotTaskCapacity
}

func (f *fakeBudgetChatRepo) CountPendingBotTasks(context.Context, int64) (int64, error) {
	return f.pending, f.err
}

func (f *fakeChatRepo) ValidateActiveUsers(_ context.Context, ids []int64) error {
	f.validatedIDs = append([]int64(nil), ids...)
	return nil
}
func (f *fakeChatRepo) EnsureDM(_ context.Context, a, _ int64) (*model.Conversation, error) {
	return &model.Conversation{ID: a}, nil
}
func (f *fakeChatRepo) GetConversation(context.Context, int64) (*model.Conversation, error) {
	if f.conversation == nil {
		return nil, gorm.ErrRecordNotFound
	}
	return f.conversation, nil
}
func (f *fakeChatRepo) ListConversations(context.Context, int64) ([]model.Conversation, error) {
	return nil, nil
}
func (f *fakeChatRepo) GetFollowedAt(context.Context, int64, []int64) (map[int64]time.Time, error) {
	return f.followedAt, nil
}
func (f *fakeChatRepo) IsMember(context.Context, int64, int64) (bool, error) { return f.isMember, nil }
func (f *fakeChatRepo) GetMembers(context.Context, int64) ([]model.ConversationMember, error) {
	if f.members != nil {
		return f.members, nil
	}
	return []model.ConversationMember{{UserID: 1}, {UserID: 2}}, nil
}
func (f *fakeChatRepo) CreateMessage(_ context.Context, msg *model.Message) error {
	msg.ID = 99
	f.createdMsg = msg
	return nil
}
func (f *fakeChatRepo) GetMessageByID(context.Context, int64) (*model.Message, error) {
	return f.messageByID, nil
}
func (f *fakeChatRepo) CreateBotReply(_ context.Context, _, _ int64, content string, _ []model.BotCitation) (*model.Message, bool, error) {
	if f.botReply != nil {
		return f.botReply, f.botCreated, nil
	}
	return &model.Message{ID: 100, Content: content}, true, nil
}
func (f *fakeChatRepo) VisiblePostIDs(context.Context, []int64) (map[int64]struct{}, error) {
	f.visibilityCalls++
	return f.visible, nil
}
func (f *fakeChatRepo) GetMessages(_ context.Context, _ int64, before, after int64, limit int) ([]model.Message, error) {
	f.requestedPage = [3]int64{before, after, int64(limit)}
	if f.messages != nil {
		return f.messages, nil
	}
	return []model.Message{{ID: 3}}, nil
}
func (f *fakeChatRepo) GetLastMessage(context.Context, int64) (*model.Message, error) {
	return nil, nil
}
func (f *fakeChatRepo) GetRecentMessages(context.Context, int64, int) ([]model.Message, error) {
	return f.recent, nil
}
func (f *fakeChatRepo) UpdateReadMarker(context.Context, int64, int64, int64) error {
	return f.markReadErr
}
func (f *fakeChatRepo) GetUnreadCount(context.Context, int64) (int64, error) { return f.unread, nil }
func (f *fakeChatRepo) GetConversationUnreadCount(context.Context, int64, int64) (int64, error) {
	return f.unread, nil
}
func (f *fakeChatRepo) SearchActiveUsers(context.Context, string, int64, int) ([]model.User, error) {
	return nil, nil
}

type fakePresence struct {
	online map[int64]bool
	err    error
	calls  [][]int64
}

func (*fakePresence) SetOnline(context.Context, int64, time.Duration) error { return nil }
func (*fakePresence) SetOffline(context.Context, int64) error               { return nil }
func (p *fakePresence) IsOnline(context.Context, int64) (bool, error) {
	return false, p.err
}
func (p *fakePresence) IsOnlineMany(_ context.Context, userIDs []int64) (map[int64]bool, error) {
	p.calls = append(p.calls, append([]int64(nil), userIDs...))
	if p.err != nil {
		return nil, p.err
	}
	result := make(map[int64]bool, len(userIDs))
	for _, userID := range userIDs {
		result[userID] = p.online[userID]
	}
	return result, nil
}

type fakeHub struct{ sent int }

func (h *fakeHub) SendToUsers(_ []int64, _ any) { h.sent++ }
func (*fakeHub) IsOnline(int64) bool            { return false }
func (*fakeHub) DisconnectUser(int64)           {}

type fakeHubOnline struct {
	fakeHub
	online map[int64]bool
}

func (h *fakeHubOnline) IsOnline(userID int64) bool { return h.online[userID] }

func newChatServiceForTest(repo *fakeChatRepo) (*ChatService, *fakeHub) {
	hub := &fakeHub{}
	return NewChatService(repo, &fakePresence{}, hub), hub
}

func TestMessageLimitsAndBroadcast(t *testing.T) {
	repo := &fakeChatRepo{conversation: &model.Conversation{ID: 5}, isMember: true}
	svc, hub := newChatServiceForTest(repo)
	if _, err := svc.SendMessage(context.Background(), 2, 5, strings.Repeat("界", MaxMessageLength+1)); !errors.Is(err, ErrChatInvalid) {
		t.Fatalf("oversized message error = %v", err)
	}
	msg, err := svc.SendMessage(context.Background(), 2, 5, "  hello  ")
	if err != nil {
		t.Fatal(err)
	}
	if msg.Content != "hello" || msg.ID != 99 || hub.sent != 1 {
		t.Fatalf("message=%#v broadcasts=%d", msg, hub.sent)
	}
}

func TestBotMessageRejectsWhenUserPendingBudgetIsFull(t *testing.T) {
	user := &model.User{ID: 1, Status: model.UserStatusActive}
	bot := &model.User{ID: 2, Username: model.ShareOBotUsername, IsBot: 1, Status: model.UserStatusActive}
	repo := &fakeBudgetChatRepo{fakeChatRepo: &fakeChatRepo{
		conversation: &model.Conversation{ID: 5}, isMember: true,
		members: []model.ConversationMember{{UserID: user.ID, User: user}, {UserID: bot.ID, User: bot}},
	}, pending: MaxPendingBotTasksPerUser}
	svc := NewChatService(repo, &fakePresence{}, &fakeHub{}, NewAIBridge(nil))
	if _, err := svc.SendMessage(context.Background(), user.ID, 5, "问题"); !errors.Is(err, ErrChatCapacity) {
		t.Fatalf("capacity error = %v, want ErrChatCapacity", err)
	}
	if repo.createdMsg != nil {
		t.Fatal("message should not be persisted when the Bot budget is full")
	}
}

func TestBotMessageMapsAtomicRepositoryCapacityToChatCapacity(t *testing.T) {
	user := &model.User{ID: 1, Status: model.UserStatusActive}
	bot := &model.User{ID: 2, Username: model.ShareOBotUsername, IsBot: 1, Status: model.UserStatusActive}
	repo := &capacityOutboxChatRepo{fakeChatRepo: &fakeChatRepo{
		conversation: &model.Conversation{ID: 5}, isMember: true,
		members: []model.ConversationMember{{UserID: user.ID, User: user}, {UserID: bot.ID, User: bot}},
	}}
	svc := NewChatService(repo, &fakePresence{}, &fakeHub{}, NewAIBridge(nil))
	if _, err := svc.SendMessage(context.Background(), user.ID, 5, "问题"); !errors.Is(err, ErrChatCapacity) {
		t.Fatalf("capacity error = %v, want ErrChatCapacity", err)
	}
}

func TestPaginationConflictAndUnreadDelegation(t *testing.T) {
	repo := &fakeChatRepo{conversation: &model.Conversation{ID: 5}, isMember: true, unread: 7}
	svc, _ := newChatServiceForTest(repo)
	if _, err := svc.GetMessages(context.Background(), 5, 2, 3, 4, 30); !errors.Is(err, ErrChatInvalid) {
		t.Fatalf("pagination error = %v", err)
	}
	msgs, err := svc.GetMessages(context.Background(), 5, 2, 0, 4, 20)
	if err != nil || len(msgs) != 1 || repo.requestedPage != [3]int64{0, 4, 20} {
		t.Fatalf("messages=%v request=%v err=%v", msgs, repo.requestedPage, err)
	}
	unread, err := svc.UnreadCount(context.Background(), 2)
	if err != nil || unread != 7 {
		t.Fatalf("unread=%d err=%v", unread, err)
	}
}

func TestConversationSortUsesLastMessageThenFollowedAt(t *testing.T) {
	now := time.Now()
	followedEarlier := now.Add(-2 * time.Hour)
	followedLater := now.Add(-30 * time.Minute)
	conversations := []ConversationWithMeta{
		{Conversation: model.Conversation{ID: 1, CreatedAt: now}, FollowedAt: &followedEarlier},
		{Conversation: model.Conversation{ID: 2, CreatedAt: now.Add(-3 * time.Hour)}, FollowedAt: &followedLater},
		{Conversation: model.Conversation{ID: 3, CreatedAt: now.Add(-4 * time.Hour)}, LastMessage: &model.Message{CreatedAt: now.Add(-10 * time.Minute)}, FollowedAt: &followedEarlier},
	}

	sortConversationPreviews(conversations)
	got := []int64{conversations[0].ID, conversations[1].ID, conversations[2].ID}
	want := []int64{3, 2, 1}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("sorted IDs=%v, want %v", got, want)
		}
	}
}

func previewFor(id, peerID int64, createdAt time.Time) repository.ConversationPreview {
	return repository.ConversationPreview{
		Conversation: model.Conversation{ID: id, CreatedAt: createdAt},
		Members: []model.ConversationMember{
			{UserID: 2},
			{UserID: peerID, User: &model.User{ID: peerID, Username: "peer"}},
		},
	}
}

func TestConversationPresenceUsesOneBatchAndKeepsOrder(t *testing.T) {
	now := time.Now()
	repo := &fakePreviewChatRepo{
		fakeChatRepo: &fakeChatRepo{},
		previews: []repository.ConversationPreview{
			previewFor(1, 11, now.Add(-2*time.Minute)),
			previewFor(2, 12, now.Add(-time.Minute)),
			previewFor(3, 13, now),
		},
	}
	presence := &fakePresence{online: map[int64]bool{11: true, 13: true}}
	svc := NewChatService(repo, presence, &fakeHub{})

	items, err := svc.ListConversations(context.Background(), 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(presence.calls) != 1 || len(presence.calls[0]) != 3 {
		t.Fatalf("presence calls=%v, want one batch of three", presence.calls)
	}
	gotOrder := []int64{items[0].ID, items[1].ID, items[2].ID}
	gotOnline := []bool{items[0].Online, items[1].Online, items[2].Online}
	wantOnline := []bool{true, false, true}
	for index := range wantOnline {
		if gotOrder[index] != int64(3-index) || gotOnline[index] != wantOnline[index] {
			t.Fatalf("order=%v online=%v, want [3 2 1] %v", gotOrder, gotOnline, wantOnline)
		}
	}
}

func TestConversationPresenceSkipsRedisForHubHits(t *testing.T) {
	repo := &fakePreviewChatRepo{
		fakeChatRepo: &fakeChatRepo{},
		previews: []repository.ConversationPreview{
			previewFor(1, 11, time.Now()),
			previewFor(2, 12, time.Now().Add(-time.Minute)),
			previewFor(3, 12, time.Now().Add(-2*time.Minute)),
		},
	}
	presence := &fakePresence{online: map[int64]bool{12: true}}
	svc := NewChatService(repo, presence, &fakeHubOnline{online: map[int64]bool{11: true}})

	items, err := svc.ListConversations(context.Background(), 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(presence.calls) != 1 || len(presence.calls[0]) != 1 || presence.calls[0][0] != 12 {
		t.Fatalf("presence calls=%v, want one deduplicated miss", presence.calls)
	}
	for _, item := range items {
		if !item.Online {
			t.Fatalf("conversation %d should be online: %+v", item.ID, item)
		}
	}
}

func TestConversationPresenceFailureStaysOfflineAndKeepsOrder(t *testing.T) {
	now := time.Now()
	repo := &fakePreviewChatRepo{
		fakeChatRepo: &fakeChatRepo{},
		previews: []repository.ConversationPreview{
			previewFor(1, 11, now.Add(-2*time.Minute)),
			previewFor(2, 12, now.Add(-time.Minute)),
		},
	}
	presence := &fakePresence{online: map[int64]bool{11: true, 12: true}, err: errors.New("redis down")}
	svc := NewChatService(repo, presence, &fakeHub{})

	items, err := svc.ListConversations(context.Background(), 2)
	if err != nil {
		t.Fatalf("list must remain available: %v", err)
	}
	if items[0].ID != 2 || items[1].ID != 1 {
		t.Fatalf("order changed: %d %d", items[0].ID, items[1].ID)
	}
	if items[0].Online || items[1].Online {
		t.Fatal("Redis failure must report peers offline")
	}
}

func TestListConversationsUsesBatchPreviewsWhenRepositorySupportsIt(t *testing.T) {
	peer := &model.User{ID: 8, Username: "friend", Status: model.UserStatusActive}
	repo := &fakePreviewChatRepo{
		fakeChatRepo: &fakeChatRepo{},
		previews: []repository.ConversationPreview{{
			Conversation: model.Conversation{ID: 4, CreatedAt: time.Now()},
			Members:      []model.ConversationMember{{UserID: 2}, {UserID: peer.ID, User: peer}},
			LastMessage:  &model.Message{ID: 11, Content: "hello", CreatedAt: time.Now()},
			UnreadCount:  3,
		}},
	}
	svc := NewChatService(repo, &fakePresence{}, &fakeHub{})
	items, err := svc.ListConversations(context.Background(), 2)
	if err != nil || len(items) != 1 {
		t.Fatalf("items=%v err=%v", items, err)
	}
	if items[0].Title != "friend" || items[0].UnreadCount != 3 || items[0].LastMessage == nil {
		t.Fatalf("unexpected preview=%+v", items[0])
	}
}

func TestMarkReadMapsForeignMessageToNotFound(t *testing.T) {
	repo := &fakeChatRepo{conversation: &model.Conversation{ID: 5}, isMember: true, markReadErr: gorm.ErrRecordNotFound}
	svc, _ := newChatServiceForTest(repo)
	if err := svc.MarkRead(context.Background(), 5, 2, 100); !errors.Is(err, ErrChatNotFound) {
		t.Fatalf("mark read error = %v", err)
	}
}

func TestBotTaskRequiresBotDMAndReturnsChronologicalHistory(t *testing.T) {
	user := &model.User{ID: 1, Status: model.UserStatusActive}
	bot := &model.User{ID: 2, Username: model.ShareOBotUsername, Status: model.UserStatusActive, IsBot: 1}
	repo := &fakeChatRepo{
		conversation: &model.Conversation{ID: 5},
		messageByID:  &model.Message{ID: 9, ConversationID: 5, SenderID: user.ID},
		members: []model.ConversationMember{
			{UserID: user.ID, User: user}, {UserID: bot.ID, User: bot},
		},
		recent: []model.Message{{ID: 9}, {ID: 8}},
	}
	svc, _ := newChatServiceForTest(repo)
	task, err := svc.GetBotTask(context.Background(), 9)
	if err != nil || task.Bot.ID != bot.ID || task.History[0].ID != 8 || task.History[1].ID != 9 {
		t.Fatalf("task=%+v err=%v", task, err)
	}

	ordinary := &model.User{ID: 3, Status: model.UserStatusActive}
	repo.members[1] = model.ConversationMember{UserID: ordinary.ID, User: ordinary}
	if _, err := svc.GetBotTask(context.Background(), 9); !errors.Is(err, ErrChatForbidden) {
		t.Fatalf("ordinary DM bot task error=%v", err)
	}
}

func TestBotTaskWithoutHistoryDoesNotReadConversationHistory(t *testing.T) {
	user := &model.User{ID: 1, Status: model.UserStatusActive}
	bot := &model.User{ID: 2, Username: model.ShareOBotUsername, Status: model.UserStatusActive, IsBot: 1}
	repo := &fakeChatRepo{
		conversation: &model.Conversation{ID: 5},
		messageByID:  &model.Message{ID: 9, ConversationID: 5, SenderID: user.ID},
		members: []model.ConversationMember{
			{UserID: user.ID, User: user}, {UserID: bot.ID, User: bot},
		},
		recent: []model.Message{{ID: 8}},
	}
	svc, _ := newChatServiceForTest(repo)
	task, err := svc.GetBotTaskWithoutHistory(context.Background(), 9)
	if err != nil {
		t.Fatal(err)
	}
	if len(task.History) != 0 {
		t.Fatalf("history=%v, want empty history", task.History)
	}
}

func TestMessageHistoryDropsCitationsForInvisiblePosts(t *testing.T) {
	metaBytes, _ := json.Marshal(model.MessageMeta{Citations: []model.BotCitation{
		{PostID: 10, ChunkID: "10:0"}, {PostID: 11, ChunkID: "11:0"},
	}})
	meta := string(metaBytes)
	repo := &fakeChatRepo{
		conversation: &model.Conversation{ID: 5},
		isMember:     true,
		visible:      map[int64]struct{}{10: {}},
		messages:     []model.Message{{ID: 9, Meta: &meta}},
	}
	svc, _ := newChatServiceForTest(repo)
	messages, err := svc.GetMessages(context.Background(), 5, 1, 0, 0, 30)
	if err != nil {
		t.Fatal(err)
	}
	var filtered model.MessageMeta
	if err := json.Unmarshal([]byte(*messages[0].Meta), &filtered); err != nil {
		t.Fatal(err)
	}
	if len(filtered.Citations) != 1 || filtered.Citations[0].PostID != 10 {
		t.Fatalf("citations=%v", filtered.Citations)
	}
}

func TestAgentMessagePersistsModeOnlyForBotConversation(t *testing.T) {
	user := &model.User{ID: 1, Status: model.UserStatusActive}
	bot := &model.User{ID: 2, Username: model.ShareOBotUsername, Status: model.UserStatusActive, IsBot: 1}
	repo := &fakeChatRepo{
		conversation: &model.Conversation{ID: 5},
		isMember:     true,
		members: []model.ConversationMember{
			{UserID: user.ID, User: user}, {UserID: bot.ID, User: bot},
		},
	}
	svc, _ := newChatServiceForTest(repo)
	message, err := svc.SendMessage(context.Background(), user.ID, 5, "比较夜景拍摄方法", model.AIModeAgent)
	if err != nil {
		t.Fatal(err)
	}
	var meta model.MessageMeta
	if message.Meta == nil || json.Unmarshal([]byte(*message.Meta), &meta) != nil || meta.Mode != model.AIModeAgent {
		t.Fatalf("message meta=%v", message.Meta)
	}
}

func TestAgentTraceValidationRejectsUnknownToolAndAcceptsBoundedStep(t *testing.T) {
	valid := model.BotReplyMeta{
		Mode: model.AIModeAgent,
		Trace: &model.AgentTrace{
			Version:           "agent-trace-v1",
			Status:            "completed",
			StopReason:        "model_answer",
			ProviderAttempts:  2,
			ProviderRetries:   1,
			RejectedToolCalls: 2,
			Steps: []model.AgentTraceStep{{
				Index: 0, Tool: "read_posts", Status: "success", ResultCount: 1,
			}},
		},
	}
	if err := validateBotReplyMeta(valid); err != nil {
		t.Fatalf("valid trace rejected: %v", err)
	}
	invalidRejected := valid
	invalidRejected.Trace = &model.AgentTrace{
		Version:           "agent-trace-v1",
		Status:            "completed",
		StopReason:        "model_answer",
		RejectedToolCalls: 129,
	}
	if err := validateBotReplyMeta(invalidRejected); !errors.Is(err, ErrChatInvalid) {
		t.Fatalf("invalid rejected tool count error=%v", err)
	}
	requestFailure := valid
	requestFailure.Trace = &model.AgentTrace{
		Version:          "agent-trace-v1",
		Status:           "failed",
		StopReason:       "provider_error",
		FailureCategory:  "request",
		ProviderAttempts: 1,
	}
	if err := validateBotReplyMeta(requestFailure); err != nil {
		t.Fatalf("request failure trace rejected: %v", err)
	}
	invalid := valid
	invalid.Trace = &model.AgentTrace{Steps: []model.AgentTraceStep{{Index: 0, Tool: "delete_posts", Status: "success"}}}
	if err := validateBotReplyMeta(invalid); !errors.Is(err, ErrChatInvalid) {
		t.Fatalf("unknown tool error=%v", err)
	}
	invalid = valid
	invalid.Trace = &model.AgentTrace{
		Version:         "agent-trace-v1",
		Status:          "failed",
		StopReason:      "provider_error",
		FailureCategory: "unknown",
	}
	if err := validateBotReplyMeta(invalid); !errors.Is(err, ErrChatInvalid) {
		t.Fatalf("invalid failure category error=%v", err)
	}
	invalid = valid
	invalid.Trace = &model.AgentTrace{
		Version:          "agent-trace-v1",
		Status:           "failed",
		StopReason:       "provider_error",
		ProviderAttempts: 1,
		ProviderRetries:  2,
	}
	if err := validateBotReplyMeta(invalid); !errors.Is(err, ErrChatInvalid) {
		t.Fatalf("invalid provider count error=%v", err)
	}
}

func TestConversationPreviewCitationsAreSanitizedInOneBatch(t *testing.T) {
	meta := `{"citations":[{"post_id":1},{"post_id":2}]}`
	repo := &fakePreviewChatRepo{
		fakeChatRepo: &fakeChatRepo{visible: map[int64]struct{}{1: {}}},
		previews: []repository.ConversationPreview{
			{Conversation: model.Conversation{ID: 1}, LastMessage: &model.Message{ID: 11, Meta: &meta}},
			{Conversation: model.Conversation{ID: 2}},
			{Conversation: model.Conversation{ID: 3}, LastMessage: &model.Message{ID: 13, Meta: &meta}},
		},
	}
	svc := NewChatService(repo, &fakePresence{}, &fakeHub{})
	items, err := svc.ListConversations(context.Background(), 8)
	if err != nil || len(items) != 3 || repo.visibilityCalls != 1 {
		t.Fatalf("items=%v, visible calls=%d, err=%v", items, repo.visibilityCalls, err)
	}
	for _, item := range items {
		if item.ID == 2 {
			if item.LastMessage != nil {
				t.Fatal("empty conversation gained a message")
			}
			continue
		}
		if item.LastMessage == nil || item.LastMessage.ID != 10+item.ID {
			t.Fatalf("wrong message for conversation %d: %v", item.ID, item.LastMessage)
		}
		var filtered model.MessageMeta
		if err := json.Unmarshal([]byte(*item.LastMessage.Meta), &filtered); err != nil {
			t.Fatal(err)
		}
		if len(filtered.Citations) != 1 || filtered.Citations[0].PostID != 1 {
			t.Fatalf("unexpected citations: %v", filtered.Citations)
		}
	}
}
