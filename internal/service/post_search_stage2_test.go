package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zhoujianlin/ShareO/internal/model"
	"github.com/zhoujianlin/ShareO/internal/repository"
)

type twoStageFakePostRepo struct {
	keywordCandidates []repository.PostSearchCandidate
	keywordErr        error
	metaByID          map[int64]repository.PostSearchCandidate
	postsByID         map[int64]model.Post

	metaCalls     atomic.Int32
	hydrateCalls  atomic.Int32
	hydratedIDs   []int64
	mu            sync.Mutex
	keywordDelay  time.Duration
	onKeywordCall func()
}

func (f *twoStageFakePostRepo) SearchKeywordCandidates(query string, limit int) ([]repository.PostSearchCandidate, error) {
	return f.SearchKeywordCandidatesContext(context.Background(), query, limit)
}

func (f *twoStageFakePostRepo) SearchKeywordCandidatesContext(ctx context.Context, _ string, _ int) ([]repository.PostSearchCandidate, error) {
	if f.onKeywordCall != nil {
		f.onKeywordCall()
	}
	if f.keywordDelay > 0 {
		select {
		case <-time.After(f.keywordDelay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return f.keywordCandidates, f.keywordErr
}

func (f *twoStageFakePostRepo) FindSearchMetaByIDs(_ context.Context, ids []int64) ([]repository.PostSearchCandidate, error) {
	f.metaCalls.Add(1)
	out := make([]repository.PostSearchCandidate, 0, len(ids))
	for _, id := range ids {
		if m, ok := f.metaByID[id]; ok {
			out = append(out, m)
		}
	}
	return out, nil
}

func (f *twoStageFakePostRepo) FindByIDs(ids []int64) ([]model.Post, error) {
	f.hydrateCalls.Add(1)
	f.mu.Lock()
	f.hydratedIDs = append([]int64(nil), ids...)
	f.mu.Unlock()
	out := make([]model.Post, 0, len(ids))
	for _, id := range ids {
		if p, ok := f.postsByID[id]; ok {
			out = append(out, p)
		}
	}
	return out, nil
}

type funcSemanticSearcher func(context.Context, string, int) ([]semanticPostCandidate, error)

func (f funcSemanticSearcher) Search(ctx context.Context, q string, limit int) ([]semanticPostCandidate, error) {
	return f(ctx, q, limit)
}

func TestHybridPostSearchParallelAndTwoStageHydration(t *testing.T) {
	now := time.Now()
	repo := &twoStageFakePostRepo{
		keywordCandidates: []repository.PostSearchCandidate{
			{PostID: 1, Content: "海边日落摄影", CreatedAt: now},
		},
		metaByID: map[int64]repository.PostSearchCandidate{
			2: {PostID: 2, Content: "海边日落霞光", CreatedAt: now.Add(-time.Minute)},
			3: {PostID: 3, Content: "日落晚霞", CreatedAt: now.Add(-2 * time.Minute)},
			4: {PostID: 4, Content: "晚霞天空", CreatedAt: now.Add(-3 * time.Minute)},
			// Post 5 is not in metaByID (unapproved/deleted) -> must be filtered out!
		},
		postsByID: map[int64]model.Post{
			1: {ID: 1, Content: "海边日落摄影", CreatedAt: now},
			2: {ID: 2, Content: "海边日落霞光", CreatedAt: now.Add(-time.Minute)},
			3: {ID: 3, Content: "日落晚霞", CreatedAt: now.Add(-2 * time.Minute)},
			4: {ID: 4, Content: "晚霞天空", CreatedAt: now.Add(-3 * time.Minute)},
		},
	}
	searcher := &hybridPostSearch{
		repo: repo,
		semantic: funcSemanticSearcher(func(_ context.Context, _ string, _ int) ([]semanticPostCandidate, error) {
			return []semanticPostCandidate{
				{PostID: 2, Score: 0.90},
				{PostID: 3, Score: 0.85},
				{PostID: 4, Score: 0.80},
				{PostID: 5, Score: 0.99}, // unapproved post
			}, nil
		}),
		semanticThreshold: 0.54,
	}

	// Request pageSize=2 out of 4 visible candidates -> FindByIDs must hydrate ONLY 2 posts!
	posts, total, err := searcher.Search(context.Background(), "海边日落", 1, 2)
	if err != nil {
		t.Fatalf("Search error: %v", err)
	}
	if total != 4 {
		t.Fatalf("total = %d, want 4 (post 5 filtered out)", total)
	}
	if len(posts) != 2 {
		t.Fatalf("len(posts) = %d, want 2", len(posts))
	}
	if repo.metaCalls.Load() != 1 {
		t.Fatalf("FindSearchMetaByIDs calls = %d, want 1", repo.metaCalls.Load())
	}
	if len(repo.hydratedIDs) != 2 {
		t.Fatalf("hydratedIDs = %v, want only final page (2 IDs)", repo.hydratedIDs)
	}
}

func TestHybridPostSearchIndependentFailureDoesNotCancelOtherBranch(t *testing.T) {
	now := time.Now()
	repo := &twoStageFakePostRepo{
		keywordCandidates: []repository.PostSearchCandidate{
			{PostID: 10, Content: "雪山晨光", CreatedAt: now},
		},
		postsByID: map[int64]model.Post{
			10: {ID: 10, Content: "雪山晨光", CreatedAt: now},
		},
		keywordDelay: 20 * time.Millisecond,
	}
	searcher := &hybridPostSearch{
		repo: repo,
		semantic: funcSemanticSearcher(func(_ context.Context, _ string, _ int) ([]semanticPostCandidate, error) {
			return nil, errors.New("ai down")
		}),
		semanticThreshold: 0.54,
	}
	posts, total, err := searcher.Search(context.Background(), "雪山晨光", 1, 12)
	if err != nil {
		t.Fatalf("Search failed when only semantic failed: %v", err)
	}
	if total != 1 || len(posts) != 1 || posts[0].ID != 10 {
		t.Fatalf("got posts=%v total=%d, want post 10", posts, total)
	}
}

func TestHTTPSemanticPostSearcherCacheAndSingleflightBeforeGate(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		time.Sleep(30 * time.Millisecond)
		_ = json.NewEncoder(w).Encode(semanticPostResponse{
			Results: []semanticPostCandidate{{PostID: 42, Score: 0.91}},
		})
	}))
	defer srv.Close()

	s := &httpSemanticPostSearcher{
		client:    srv.Client(),
		aiBaseURL: srv.URL,
		cache:     make(map[string]semanticPostCacheEntry),
	}

	// 8 concurrent identical queries coalesce into 1 upstream call via singleflight before the 4-slot gate.
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := s.Search(context.Background(), "落日余晖", 20)
			if err != nil {
				errs <- err
				return
			}
			if len(res) != 1 || res[0].PostID != 42 {
				errs <- errors.New("unexpected search result")
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent search error: %v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("upstream AI hits = %d, want 1", hits.Load())
	}

	// Saturate all 4 AI slots; cached query must STILL succeed without touching the gate!
	var releases []func()
	for i := 0; i < MaxConcurrentAISearchRequests; i++ {
		rel, ok := TryAcquireAISearchSlot()
		if !ok {
			t.Fatalf("failed to acquire slot %d", i)
		}
		releases = append(releases, rel)
	}
	defer func() {
		for _, rel := range releases {
			rel()
		}
	}()

	res, err := s.Search(context.Background(), "落日余晖", 20)
	if err != nil || len(res) != 1 {
		t.Fatalf("cached search under saturated gate failed: res=%v err=%v", res, err)
	}
}

func TestHTTPSemanticPostSearcherInvalidationPreventsStaleInFlightWrite(t *testing.T) {
	var hits atomic.Int32
	inFlight := make(chan struct{})
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		if n == 1 {
			close(inFlight)
			<-release
		}
		_ = json.NewEncoder(w).Encode(semanticPostResponse{
			Results: []semanticPostCandidate{{PostID: int64(100 + n), Score: 0.91}},
		})
	}))
	defer srv.Close()

	s := &httpSemanticPostSearcher{
		client:    srv.Client(),
		aiBaseURL: srv.URL,
		cache:     make(map[string]semanticPostCacheEntry),
	}

	// Start request 1, invalidate while it is in flight, then let it finish.
	done := make(chan error, 1)
	go func() {
		_, err := s.Search(context.Background(), "夜景", 20)
		done <- err
	}()
	<-inFlight
	InvalidateSearchCaches()
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("1st search error: %v", err)
	}

	// Request 2 MUST NOT see the stale cached result from request 1.
	res, err := s.Search(context.Background(), "夜景", 20)
	if err != nil {
		t.Fatalf("2nd search error: %v", err)
	}
	if hits.Load() != 2 {
		t.Fatalf("hits = %d, want 2 (stale in-flight result must not be cached)", hits.Load())
	}
	if len(res) != 1 || res[0].PostID != 102 {
		t.Fatalf("got res=%+v, want PostID=102", res)
	}

	// Subsequent invalidation evicts cached result too.
	InvalidateSearchCaches()
	res3, err := s.Search(context.Background(), "夜景", 20)
	if err != nil || hits.Load() != 3 || len(res3) != 1 || res3[0].PostID != 103 {
		t.Fatalf("post-invalidation search got hits=%d res=%+v err=%v", hits.Load(), res3, err)
	}
}

func TestHybridPostSearchPreservesErrAISearchBusyWhenBothBranchesFail(t *testing.T) {
	repo := &twoStageFakePostRepo{
		keywordErr: errors.New("db error"),
	}
	searcher := &hybridPostSearch{
		repo: repo,
		semantic: funcSemanticSearcher(func(_ context.Context, _ string, _ int) ([]semanticPostCandidate, error) {
			return nil, ErrAISearchBusy
		}),
		semanticThreshold: 0.54,
	}
	_, _, err := searcher.Search(context.Background(), "雪山", 1, 12)
	if !errors.Is(err, ErrAISearchBusy) {
		t.Fatalf("err = %v, want errors.Is(err, ErrAISearchBusy)", err)
	}
	if !errors.Is(err, ErrPostSearchUnavailable) {
		t.Fatalf("err = %v, want errors.Is(err, ErrPostSearchUnavailable)", err)
	}
}
