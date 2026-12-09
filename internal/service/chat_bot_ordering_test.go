package service

import (
	"context"
	"errors"
	"testing"

	"github.com/zhoujianlin/ShareO/internal/model"
	"github.com/zhoujianlin/ShareO/internal/repository"
)

type fakeBotOrderRepo struct {
	fakeChatRepo
	replyErr      error
	droppedIDs    []int64
	droppedReason []string
}

func (r *fakeBotOrderRepo) CreateBotReply(_ context.Context, _, _ int64, _ string, _ []model.BotCitation) (*model.Message, bool, error) {
	return nil, false, r.replyErr
}

func (r *fakeBotOrderRepo) HasPendingEarlierBotTask(_ context.Context, _, _ int64) (bool, error) {
	return false, nil
}

func (r *fakeBotOrderRepo) MarkBotTaskDropped(_ context.Context, messageID int64, reason string) error {
	r.droppedIDs = append(r.droppedIDs, messageID)
	r.droppedReason = append(r.droppedReason, reason)
	return nil
}

func TestReplyAsBotDropsOutboxOnPermanentInvalidAndMapsOrderPending(t *testing.T) {
	ctx := context.Background()

	t.Run("permanent invalid marks outbox dropped", func(t *testing.T) {
		repo := &fakeBotOrderRepo{replyErr: repository.ErrInvalidBotConversation}
		svc := NewChatService(repo, nil, nil)
		defer svc.Close()

		_, err := svc.ReplyAsBot(ctx, 42, 7, "hello", nil)
		if !errors.Is(err, ErrChatForbidden) {
			t.Fatalf("ReplyAsBot err = %v, want ErrChatForbidden", err)
		}
		if len(repo.droppedIDs) != 1 || repo.droppedIDs[0] != 42 {
			t.Fatalf("droppedIDs = %v, want [42]", repo.droppedIDs)
		}
		if len(repo.droppedReason) != 1 || repo.droppedReason[0] != "invalid_bot_reply" {
			t.Fatalf("droppedReason = %v, want [invalid_bot_reply]", repo.droppedReason)
		}
	})

	t.Run("order pending propagates without dropping outbox", func(t *testing.T) {
		repo := &fakeBotOrderRepo{replyErr: repository.ErrBotTaskOrderPending}
		svc := NewChatService(repo, nil, nil)
		defer svc.Close()

		_, err := svc.ReplyAsBot(ctx, 43, 7, "hello", nil)
		if !errors.Is(err, ErrBotTaskOrderPending) {
			t.Fatalf("ReplyAsBot err = %v, want ErrBotTaskOrderPending", err)
		}
		if len(repo.droppedIDs) != 0 {
			t.Fatalf("expected no drop on transient ErrBotTaskOrderPending, got %v", repo.droppedIDs)
		}
	})
}
