//go:build integration

package repository

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/zhoujianlin/ShareO/internal/model"
)

func TestStage33BotHistoryBeforeLimitAndOutboxOrderingCleanup(t *testing.T) {
	pool := openChatIntegrationDB(t)
	ctx := context.Background()
	repo := NewChatRepo(pool)

	user := insertIntegrationUser(t, ctx, pool, model.User{
		Username:     fmt.Sprintf("st33_%d", time.Now().UnixNano()),
		PasswordHash: "hash",
		Status:       model.UserStatusActive,
	})
	userID := user.ID
	var botID int64
	if err := pool.QueryRow(ctx, `SELECT id FROM users WHERE username = $1`, model.ShareOBotUsername).Scan(&botID); err != nil {
		t.Fatalf("find shareo_bot: %v", err)
	}
	conv, err := repo.EnsureDM(ctx, userID, botID)
	if err != nil {
		t.Fatalf("EnsureDM: %v", err)
	}

	// 1. Seed 25 messages before target, then target, then 5 messages AFTER target.
	var beforeIDs []int64
	for i := 0; i < 25; i++ {
		msg := &model.Message{ConversationID: conv.ID, SenderID: userID, Content: "before"}
		if err := repo.CreateMessage(ctx, msg); err != nil {
			t.Fatalf("CreateMessage before %d: %v", i, err)
		}
		beforeIDs = append(beforeIDs, msg.ID)
	}
	target := &model.Message{ConversationID: conv.ID, SenderID: userID, Content: "target"}
	if err := repo.CreateMessageWithBotTask(ctx, target, true); err != nil {
		t.Fatalf("CreateMessageWithBotTask target: %v", err)
	}
	var afterMsgs []*model.Message
	for i := 0; i < 5; i++ {
		m := &model.Message{ConversationID: conv.ID, SenderID: userID, Content: "after"}
		if err := repo.CreateMessageWithBotTask(ctx, m, true); err != nil {
			t.Fatalf("CreateMessageWithBotTask after %d: %v", i, err)
		}
		afterMsgs = append(afterMsgs, m)
	}

	// GetRecentMessagesBefore must filter id < target.ID BEFORE LIMIT 20.
	history, err := repo.GetRecentMessagesBefore(ctx, conv.ID, target.ID, 20)
	if err != nil {
		t.Fatalf("GetRecentMessagesBefore: %v", err)
	}
	if len(history) != 20 {
		t.Fatalf("len(history) = %d, want 20", len(history))
	}
	if history[0].ID != beforeIDs[24] || history[19].ID != beforeIDs[5] {
		t.Fatalf("history boundaries = (%d..%d), want (%d..%d)",
			history[0].ID, history[19].ID, beforeIDs[24], beforeIDs[5])
	}

	// 2. Predecessor ordering: afterMsgs[0] is blocked while target is still pending/published.
	blocked, err := repo.HasPendingEarlierBotTask(ctx, conv.ID, afterMsgs[0].ID)
	if err != nil {
		t.Fatalf("HasPendingEarlierBotTask: %v", err)
	}
	if !blocked {
		t.Fatal("expected afterMsgs[0] to be blocked by pending predecessor target")
	}
	// Attempting to commit a reply for afterMsgs[0] out of order must fail with ErrBotTaskOrderPending.
	if _, _, err := repo.CreateBotReply(ctx, afterMsgs[0].ID, conv.ID, "premature reply", nil); !errors.Is(err, ErrBotTaskOrderPending) {
		t.Fatalf("CreateBotReply(afterMsgs[0]) before target = %v, want ErrBotTaskOrderPending", err)
	}

	// Replying to target marks its outbox row 'replied' and unblocks afterMsgs[0].
	replyMsg, created, err := repo.CreateBotReply(ctx, target.ID, conv.ID, "answer to target", nil)
	if err != nil || !created || replyMsg == nil {
		t.Fatalf("CreateBotReply(target): msg=%v created=%v err=%v", replyMsg, created, err)
	}
	again, duplicate, err := repo.CreateBotReply(ctx, target.ID, conv.ID, "replayed", nil)
	if err != nil || duplicate || again == nil || again.ID != replyMsg.ID {
		t.Fatalf("repeat callback created=%v msg=%v err=%v", duplicate, again, err)
	}
	var status string
	if err := pool.QueryRow(ctx, `SELECT status FROM bot_task_outbox WHERE message_id = $1`, target.ID).Scan(&status); err != nil {
		t.Fatalf("query outbox status: %v", err)
	}
	if status != "replied" {
		t.Fatalf("outbox status = %q, want 'replied'", status)
	}
	blocked, err = repo.HasPendingEarlierBotTask(ctx, conv.ID, afterMsgs[0].ID)
	if err != nil || blocked {
		t.Fatalf("expected afterMsgs[0] unblocked after target replied; blocked=%v err=%v", blocked, err)
	}

	// 3. Permanent drop of afterMsgs[0] unblocks afterMsgs[1].
	if err := repo.MarkBotTaskDropped(ctx, afterMsgs[0].ID, "invalid_member"); err != nil {
		t.Fatalf("MarkBotTaskDropped: %v", err)
	}
	blocked, err = repo.HasPendingEarlierBotTask(ctx, conv.ID, afterMsgs[1].ID)
	if err != nil || blocked {
		t.Fatalf("expected afterMsgs[1] unblocked after afterMsgs[0] dropped; blocked=%v err=%v", blocked, err)
	}

	// 4. Safe cleanup prunes ONLY aged terminal outbox rows, NEVER touching bot_replies.
	if _, err := pool.Exec(ctx, `
		UPDATE bot_task_outbox SET completed_at = NOW() - INTERVAL '10 days'
		WHERE message_id IN ($1, $2)`, target.ID, afterMsgs[0].ID); err != nil {
		t.Fatalf("age completed_at: %v", err)
	}
	deleted, err := repo.CleanupTerminalBotOutbox(ctx, time.Now().Add(-7*24*time.Hour), 100)
	if err != nil {
		t.Fatalf("CleanupTerminalBotOutbox: %v", err)
	}
	if deleted < 2 {
		t.Fatalf("deleted = %d, want >= 2", deleted)
	}
	// bot_replies idempotency row for target MUST still exist!
	var replyID int64
	if err := pool.QueryRow(ctx, `SELECT reply_message_id FROM bot_replies WHERE source_message_id = $1`, target.ID).Scan(&replyID); err != nil || replyID != replyMsg.ID {
		t.Fatalf("bot_replies idempotency record missing after cleanup: id=%d err=%v", replyID, err)
	}
	// Active outbox row afterMsgs[1] MUST still exist!
	var activeCount int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM bot_task_outbox WHERE message_id = $1`, afterMsgs[1].ID).Scan(&activeCount); err != nil || activeCount != 1 {
		t.Fatalf("active outbox row was wrongly deleted: count=%d err=%v", activeCount, err)
	}
}
