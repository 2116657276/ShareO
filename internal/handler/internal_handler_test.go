package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/zhoujianlin/ShareO/internal/model"
	"github.com/zhoujianlin/ShareO/internal/pkg/response"
	"github.com/zhoujianlin/ShareO/internal/repository"
	"github.com/zhoujianlin/ShareO/internal/service"
)

type stubOrderPendingChatRepo struct {
	service.ChatRepository
	msg             *model.Message
	conv            *model.Conversation
	members         []model.ConversationMember
	hasEarlier      bool
	createReplyErr  error
	droppedMessages []int64
}

func (s *stubOrderPendingChatRepo) GetMessageByID(_ context.Context, id int64) (*model.Message, error) {
	if s.msg != nil && s.msg.ID == id {
		return s.msg, nil
	}
	return nil, nil
}

func (s *stubOrderPendingChatRepo) GetConversation(_ context.Context, id int64) (*model.Conversation, error) {
	if s.conv != nil && s.conv.ID == id {
		return s.conv, nil
	}
	return nil, nil
}

func (s *stubOrderPendingChatRepo) GetMembers(_ context.Context, _ int64) ([]model.ConversationMember, error) {
	return s.members, nil
}

func (s *stubOrderPendingChatRepo) HasPendingEarlierBotTask(_ context.Context, _, _ int64) (bool, error) {
	return s.hasEarlier, nil
}

func (s *stubOrderPendingChatRepo) MarkBotTaskDropped(_ context.Context, messageID int64, _ string) error {
	s.droppedMessages = append(s.droppedMessages, messageID)
	return nil
}

func (s *stubOrderPendingChatRepo) CreateBotReply(_ context.Context, _, _ int64, _ string, _ []model.BotCitation) (*model.Message, bool, error) {
	return nil, false, s.createReplyErr
}

func (s *stubOrderPendingChatRepo) GetRecentMessages(_ context.Context, _ int64, _ int) ([]model.Message, error) {
	return nil, nil
}

func (s *stubOrderPendingChatRepo) ValidateActiveUsers(_ context.Context, _ []int64) error {
	return nil
}

func (s *stubOrderPendingChatRepo) EnsureDM(_ context.Context, _, _ int64) (*model.Conversation, error) {
	return nil, nil
}

func (s *stubOrderPendingChatRepo) ListConversations(_ context.Context, _ int64) ([]model.Conversation, error) {
	return nil, nil
}

func (s *stubOrderPendingChatRepo) GetFollowedAt(_ context.Context, _ int64, _ []int64) (map[int64]time.Time, error) {
	return nil, nil
}

func (s *stubOrderPendingChatRepo) IsMember(_ context.Context, _, _ int64) (bool, error) {
	return true, nil
}

func (s *stubOrderPendingChatRepo) CreateMessage(_ context.Context, _ *model.Message) error {
	return nil
}

func (s *stubOrderPendingChatRepo) VisiblePostIDs(_ context.Context, _ []int64) (map[int64]struct{}, error) {
	return map[int64]struct{}{}, nil
}

func (s *stubOrderPendingChatRepo) GetMessages(_ context.Context, _, _, _ int64, _ int) ([]model.Message, error) {
	return nil, nil
}

func (s *stubOrderPendingChatRepo) GetLastMessage(_ context.Context, _ int64) (*model.Message, error) {
	return nil, nil
}

func (s *stubOrderPendingChatRepo) UpdateReadMarker(_ context.Context, _, _, _ int64) error {
	return nil
}

func (s *stubOrderPendingChatRepo) GetUnreadCount(_ context.Context, _ int64) (int64, error) {
	return 0, nil
}

func (s *stubOrderPendingChatRepo) GetConversationUnreadCount(_ context.Context, _, _ int64) (int64, error) {
	return 0, nil
}

func (s *stubOrderPendingChatRepo) SearchActiveUsers(_ context.Context, _ string, _ int64, _ int) ([]model.User, error) {
	return nil, nil
}

func TestInternalHandlerOrderPendingReturns409WithRetryReasonHeader(t *testing.T) {
	repo := &stubOrderPendingChatRepo{
		msg: &model.Message{
			ID:             202,
			ConversationID: 11,
			SenderID:       100,
			Content:        "second question",
		},
		conv: &model.Conversation{
			ID:    11,
			DmKey: "100:999",
		},
		members: []model.ConversationMember{
			{ConversationID: 11, UserID: 100, User: &model.User{ID: 100, IsBot: 0, Status: model.UserStatusActive}},
			{ConversationID: 11, UserID: 999, User: &model.User{ID: 999, Username: model.ShareOBotUsername, IsBot: 1, Status: model.UserStatusActive}},
		},
		hasEarlier:     true,
		createReplyErr: repository.ErrBotTaskOrderPending,
	}
	chatSvc := service.NewChatService(repo, nil, nil)
	defer chatSvc.Close()

	h := NewInternalHandler(nil, chatSvc)
	r := chi.NewRouter()
	r.Get("/internal/bot/tasks/{message_id}", h.BotTask)
	r.Post("/internal/bot/reply", h.BotReply)

	t.Run("GET /internal/bot/tasks/{message_id}", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/internal/bot/tasks/202", nil)
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)

		if rec.Code != http.StatusConflict {
			t.Fatalf("status = %d, want %d (body=%s)", rec.Code, http.StatusConflict, rec.Body.String())
		}
		if got := rec.Header().Get("X-ShareO-Retry-Reason"); got != "order_pending" {
			t.Fatalf("X-ShareO-Retry-Reason = %q, want %q", got, "order_pending")
		}
		var body struct {
			Code int `json:"code"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("unmarshal response: %v", err)
		}
		if body.Code != response.ErrCodeConflict {
			t.Fatalf("code = %d, want %d", body.Code, response.ErrCodeConflict)
		}
	})

	t.Run("POST /internal/bot/reply", func(t *testing.T) {
		payload := []byte(`{"source_message_id":202,"conversation_id":11,"content":"reply"}`)
		req := httptest.NewRequest(http.MethodPost, "/internal/bot/reply", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)

		if rec.Code != http.StatusConflict {
			t.Fatalf("status = %d, want %d (body=%s)", rec.Code, http.StatusConflict, rec.Body.String())
		}
		if got := rec.Header().Get("X-ShareO-Retry-Reason"); got != "order_pending" {
			t.Fatalf("X-ShareO-Retry-Reason = %q, want %q", got, "order_pending")
		}
		var body struct {
			Code int `json:"code"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("unmarshal response: %v", err)
		}
		if body.Code != response.ErrCodeConflict {
			t.Fatalf("code = %d, want %d", body.Code, response.ErrCodeConflict)
		}
		if len(repo.droppedMessages) != 0 {
			t.Fatalf("expected no outbox drop on order_pending, got %v", repo.droppedMessages)
		}
	})
}
