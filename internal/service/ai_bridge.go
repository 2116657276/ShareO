package service

import (
	"context"
	"log/slog"
	"sync"
	"time"
)

type BotTaskPublisher interface {
	PublishBotTask(ctx context.Context, conversationID, messageID int64, replay bool) error
}

// AIBridge keeps Redis/AI latency and failure outside the chat write path. In
// production the outbox is supplied by ChatRepo; direct publication remains a
// compatibility fallback for lightweight repositories and tests.
type AIBridge struct {
	publisher BotTaskPublisher
	outbox    BotTaskOutboxRepository
	startOnce sync.Once
	notifyCh  chan struct{}
	stopped   chan struct{}
}

func NewAIBridge(publisher BotTaskPublisher, outboxes ...BotTaskOutboxRepository) *AIBridge {
	bridge := &AIBridge{publisher: publisher, notifyCh: make(chan struct{}, 1), stopped: make(chan struct{})}
	if len(outboxes) > 0 {
		bridge.outbox = outboxes[0]
	}
	return bridge
}

func (b *AIBridge) PublishBotTask(conversationID, messageID int64) {
	if b == nil || b.publisher == nil || b.outbox != nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := b.publisher.PublishBotTask(ctx, conversationID, messageID, false); err != nil {
			slog.Warn("bot task publish failed after message commit",
				"conversation_id", conversationID, "message_id", messageID, "err", err)
		}
	}()
}

// Notify wakes the outbox publisher without blocking the message writer.
func (b *AIBridge) Notify() {
	if b == nil || b.notifyCh == nil {
		return
	}
	select {
	case b.notifyCh <- struct{}{}:
	default:
	}
}

type botOutboxCleanupRepository interface {
	CleanupTerminalBotOutbox(ctx context.Context, olderThan time.Time, limit int) (int64, error)
}

const (
	botOutboxRetentionPeriod   = 7 * 24 * time.Hour
	botOutboxCleanupInterval   = 1 * time.Hour
	botOutboxCleanupBatchLimit = 200
)

// Start replays pending tasks immediately and then polls at a low frequency.
// The application intentionally runs one bridge per Go process, matching the
// single-worker runtime boundary documented for this project.
func (b *AIBridge) Start(ctx context.Context) <-chan struct{} {
	if b == nil || b.publisher == nil || b.outbox == nil {
		return nil
	}
	b.startOnce.Do(func() {
		go func() {
			defer close(b.stopped)
			b.publishPending(ctx)
			ticker := time.NewTicker(12 * time.Second)
			defer ticker.Stop()
			cleanupTicker := time.NewTicker(botOutboxCleanupInterval)
			defer cleanupTicker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-b.notifyCh:
					b.publishPending(ctx)
				case <-ticker.C:
					b.publishPending(ctx)
				case <-cleanupTicker.C:
					b.cleanupTerminalOutbox(ctx)
				}
			}
		}()
	})
	return b.stopped
}

func (b *AIBridge) cleanupTerminalOutbox(ctx context.Context) {
	cleaner, ok := b.outbox.(botOutboxCleanupRepository)
	if !ok {
		return
	}
	cleanCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	deleted, err := cleaner.CleanupTerminalBotOutbox(cleanCtx, time.Now().Add(-botOutboxRetentionPeriod), botOutboxCleanupBatchLimit)
	if err != nil {
		if ctx.Err() == nil {
			slog.Warn("bot outbox cleanup failed", "err", err)
		}
		return
	}
	if deleted > 0 {
		slog.Info("bot outbox terminal rows pruned", "deleted", deleted)
	}
}

func (b *AIBridge) publishPending(ctx context.Context) {
	tasks, err := b.outbox.ListPendingBotTasks(ctx, 20)
	if err != nil {
		if ctx.Err() == nil {
			slog.Warn("bot outbox scan failed", "err", err)
		}
		return
	}
	for _, task := range tasks {
		if ctx.Err() != nil {
			return
		}
		publishCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		err := b.publisher.PublishBotTask(publishCtx, task.ConversationID, task.MessageID, task.Status == "published")
		cancel()
		if err != nil {
			slog.Warn("bot outbox publish failed", "outbox_id", task.ID, "conversation_id", task.ConversationID, "message_id", task.MessageID, "err", err)
			if markErr := b.outbox.MarkBotTaskFailed(ctx, task.ID, err.Error()); markErr != nil {
				slog.Warn("bot outbox failure state update failed", "outbox_id", task.ID, "err", markErr)
			}
			continue
		}
		if err := b.outbox.MarkBotTaskPublished(ctx, task.ID); err != nil {
			slog.Warn("bot outbox publish state update failed", "outbox_id", task.ID, "err", err)
		}
	}
}
