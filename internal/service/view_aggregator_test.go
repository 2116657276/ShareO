package service

import (
	"context"
	"errors"
	"testing"
)

type fakeViewFlusher struct {
	failNext bool
	batches  []map[int64]int32
}

func (f *fakeViewFlusher) BatchIncrementViews(_ context.Context, deltas map[int64]int32) error {
	if f.failNext {
		f.failNext = false
		return errors.New("db busy")
	}
	copied := make(map[int64]int32, len(deltas))
	for k, v := range deltas {
		copied[k] = v
	}
	f.batches = append(f.batches, copied)
	return nil
}

func TestViewAggregatorBatchesAndRetainsOnError(t *testing.T) {
	flusher := &fakeViewFlusher{failNext: true}
	agg := NewViewAggregator(flusher)

	agg.Add(10)
	agg.Add(10)
	agg.Add(20)

	// 1st flush fails -> deltas must be retained and re-merged.
	if err := agg.Flush(context.Background()); err == nil {
		t.Fatal("expected error on first flush")
	}
	agg.Add(10)

	// 2nd flush succeeds -> post 10 has 3 views, post 20 has 1 view.
	if err := agg.Flush(context.Background()); err != nil {
		t.Fatalf("second flush failed: %v", err)
	}
	if len(flusher.batches) != 1 {
		t.Fatalf("batches = %d, want 1", len(flusher.batches))
	}
	if flusher.batches[0][10] != 3 || flusher.batches[0][20] != 1 {
		t.Fatalf("flushed deltas = %v, want {10:3, 20:1}", flusher.batches[0])
	}
}
