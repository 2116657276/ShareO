package service

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/zhoujianlin/ShareO/internal/repository"
)

const defaultViewFlushInterval = 5 * time.Second

type viewBatchFlusher interface {
	BatchIncrementViews(context.Context, map[int64]int32) error
}

// ViewAggregator batches post view_count increments in memory and flushes them
// periodically via a single set-based UPDATE so hot posts do not suffer row-lock
// contention or unnecessary updated_at writes.
type ViewAggregator struct {
	mu      sync.Mutex
	pending map[int64]int32
	flusher viewBatchFlusher
}

func NewViewAggregator(flusher viewBatchFlusher) *ViewAggregator {
	return &ViewAggregator{
		pending: make(map[int64]int32, 64),
		flusher: flusher,
	}
}

func (a *ViewAggregator) Add(postID int64) {
	if postID <= 0 {
		return
	}
	a.mu.Lock()
	a.pending[postID]++
	a.mu.Unlock()
}

func (a *ViewAggregator) Flush(ctx context.Context) error {
	a.mu.Lock()
	if len(a.pending) == 0 {
		a.mu.Unlock()
		return nil
	}
	batch := a.pending
	a.pending = make(map[int64]int32, 64)
	a.mu.Unlock()

	if a.flusher == nil {
		return nil
	}
	if err := a.flusher.BatchIncrementViews(ctx, batch); err != nil {
		// Re-merge failed deltas so no views are lost on transient DB errors.
		a.mu.Lock()
		for id, delta := range batch {
			a.pending[id] += delta
		}
		a.mu.Unlock()
		return err
	}
	return nil
}

// Start runs a periodic flush loop until ctx is canceled, performing one final
// flush before returning.
func (a *ViewAggregator) Start(ctx context.Context, interval time.Duration) <-chan struct{} {
	if interval <= 0 {
		interval = defaultViewFlushInterval
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				flushCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				if err := a.Flush(flushCtx); err != nil {
					slog.Warn("final post view flush failed", "err", err)
				}
				cancel()
				return
			case <-ticker.C:
				flushCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
				if err := a.Flush(flushCtx); err != nil && ctx.Err() == nil {
					slog.Warn("periodic post view flush failed", "err", err)
				}
				cancel()
			}
		}
	}()
	return done
}

var defaultViewAggregator = NewViewAggregator(repository.NewPostRepo())

// RecordBufferedPostView records a post view in the process-wide view aggregator.
func RecordBufferedPostView(postID int64) {
	defaultViewAggregator.Add(postID)
}

// StartViewAggregatorLoop starts periodic flushing of the process-wide view aggregator.
func StartViewAggregatorLoop(ctx context.Context) <-chan struct{} {
	return defaultViewAggregator.Start(ctx, defaultViewFlushInterval)
}
