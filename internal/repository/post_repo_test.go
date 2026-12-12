package repository

import (
	"context"
	"testing"
)

func TestPostRepoIsApprovedImageNilDBReturnsError(t *testing.T) {
	previous := DB
	DB = nil
	t.Cleanup(func() { DB = previous })

	allowed, err := NewPostRepo().IsApprovedImage(context.Background(), "posts/medium/2026/08/12/test.jpg")
	if err == nil || allowed {
		t.Fatalf("IsApprovedImage() = (%v, %v), want (false, error)", allowed, err)
	}
}

func TestUserRepoGetSessionVersionNilDBReturnsError(t *testing.T) {
	previous := DB
	DB = nil
	t.Cleanup(func() { DB = previous })

	version, err := NewUserRepo().GetSessionVersion(context.Background(), 1)
	if err == nil || version != 0 {
		t.Fatalf("GetSessionVersion() = (%d, %v), want (0, error)", version, err)
	}
}

func TestSortedViewDeltasSortsAscendingAndFiltersNonPositive(t *testing.T) {
	deltas := map[int64]int32{
		30: 3,
		10: 1,
		20: 2,
		0:  5,
		-1: 4,
		40: 0,
		50: -2,
	}
	ids, counts := sortedViewDeltas(deltas)
	if len(ids) != 3 || len(counts) != 3 {
		t.Fatalf("got ids=%v counts=%v, want 3 valid entries", ids, counts)
	}
	wantIDs := []int64{10, 20, 30}
	wantCounts := []int32{1, 2, 3}
	for i := range wantIDs {
		if ids[i] != wantIDs[i] || counts[i] != wantCounts[i] {
			t.Fatalf("idx %d: got (%d, %d), want (%d, %d)", i, ids[i], counts[i], wantIDs[i], wantCounts[i])
		}
	}
}
