package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/zhoujianlin/ShareO/internal/model"
	"github.com/zhoujianlin/ShareO/internal/repository"
	"golang.org/x/sync/singleflight"
)

const (
	postSearchCandidateLimit   = 200
	semanticSearchCacheMaxSize = 256
	semanticSearchCacheTTL     = 30 * time.Second
)

var ErrPostSearchUnavailable = errors.New("post search unavailable")
var ErrAISearchBusy = errors.New("ai search capacity exceeded")

const (
	defaultPostSemanticThreshold = 0.54
	minKeywordLexicalOverlap     = 0.20
)

type semanticPostCandidate struct {
	PostID int64   `json:"post_id"`
	Score  float64 `json:"score"`
}

type semanticPostResponse struct {
	Results []semanticPostCandidate `json:"results"`
}

type postSearchRepository interface {
	SearchKeywordCandidates(string, int) ([]repository.PostSearchCandidate, error)
	FindByIDs([]int64) ([]model.Post, error)
}

// postSearchMetaRepository is implemented by the production PostRepo so candidate
// ranking/visibility filtering loads only (id, content, created_at) and defers
// full author + image hydration to the final paginated slice.
type postSearchMetaRepository interface {
	SearchKeywordCandidatesContext(context.Context, string, int) ([]repository.PostSearchCandidate, error)
	FindSearchMetaByIDs(context.Context, []int64) ([]repository.PostSearchCandidate, error)
}

type semanticPostSearcher interface {
	Search(context.Context, string, int) ([]semanticPostCandidate, error)
}

var searchCacheGen atomic.Uint64

// SearchCacheGeneration returns the current monotonic invalidation generation
// shared by semantic post search and semantic image search AI result caches.
func SearchCacheGeneration() uint64 {
	return searchCacheGen.Load()
}

// InvalidateSearchCaches invalidates all in-process AI search result caches
// (both semantic post search and semantic image search) and prevents any
// concurrent in-flight AI search from writing stale results.
func InvalidateSearchCaches() {
	searchCacheGen.Add(1)
}

type semanticPostCacheEntry struct {
	results   []semanticPostCandidate
	gen       uint64
	expiresAt time.Time
}

type httpSemanticPostSearcher struct {
	client    *http.Client
	aiBaseURL string
	token     string

	cacheMu sync.RWMutex
	cache   map[string]semanticPostCacheEntry
	sf      singleflight.Group
}

func newHTTPSemanticPostSearcher() *httpSemanticPostSearcher {
	baseURL := strings.TrimRight(os.Getenv("SHAREO_AI_BASE_URL"), "/")
	if baseURL == "" {
		baseURL = "http://127.0.0.1:8000"
	}
	return &httpSemanticPostSearcher{
		client:    &http.Client{Timeout: 8 * time.Second},
		aiBaseURL: baseURL,
		token:     os.Getenv("SHAREO_INTERNAL_TOKEN"),
		cache:     make(map[string]semanticPostCacheEntry, 64),
	}
}

func (s *httpSemanticPostSearcher) getCached(key string, now time.Time) ([]semanticPostCandidate, bool) {
	currentGen := SearchCacheGeneration()
	s.cacheMu.RLock()
	entry, ok := s.cache[key]
	s.cacheMu.RUnlock()
	if !ok || entry.gen != currentGen || !entry.expiresAt.After(now) {
		return nil, false
	}
	return entry.results, true
}

func (s *httpSemanticPostSearcher) setCachedIfUnchanged(expectedGen uint64, key string, results []semanticPostCandidate, now time.Time) {
	if SearchCacheGeneration() != expectedGen {
		return
	}
	s.cacheMu.Lock()
	if SearchCacheGeneration() != expectedGen {
		s.cacheMu.Unlock()
		return
	}
	if len(s.cache) >= semanticSearchCacheMaxSize {
		for k, v := range s.cache {
			if v.gen != expectedGen || !v.expiresAt.After(now) {
				delete(s.cache, k)
			}
		}
		if len(s.cache) >= semanticSearchCacheMaxSize {
			s.cache = make(map[string]semanticPostCacheEntry, 64)
		}
	}
	s.cache[key] = semanticPostCacheEntry{results: results, gen: expectedGen, expiresAt: now.Add(semanticSearchCacheTTL)}
	s.cacheMu.Unlock()
}

// Search checks the bounded result cache and singleflight BEFORE acquiring the
// 4-concurrency AI search gate so identical concurrent/repeated queries do not
// waste AI slots.
func (s *httpSemanticPostSearcher) Search(ctx context.Context, query string, limit int) ([]semanticPostCandidate, error) {
	cacheKey := fmt.Sprintf("%s|%d", strings.TrimSpace(strings.ToLower(query)), limit)
	if cached, ok := s.getCached(cacheKey, time.Now()); ok {
		return cached, nil
	}

	ch := s.sf.DoChan(cacheKey, func() (any, error) {
		if cached, ok := s.getCached(cacheKey, time.Now()); ok {
			return cached, nil
		}
		expectedGen := SearchCacheGeneration()
		results, err := s.fetchRemote(context.WithoutCancel(ctx), query, limit)
		if err != nil {
			return nil, err
		}
		s.setCachedIfUnchanged(expectedGen, cacheKey, results, time.Now())
		return results, nil
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case res := <-ch:
		if res.Err != nil {
			return nil, res.Err
		}
		return res.Val.([]semanticPostCandidate), nil
	}
}

func (s *httpSemanticPostSearcher) fetchRemote(ctx context.Context, query string, limit int) ([]semanticPostCandidate, error) {
	release, ok := TryAcquireAISearchSlot()
	if !ok {
		return nil, ErrAISearchBusy
	}
	defer release()
	reqCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	body, err := json.Marshal(map[string]any{"query": query, "limit": limit})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, s.aiBaseURL+"/v1/search/posts", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if s.token != "" {
		req.Header.Set("X-Internal-Token", s.token)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, errors.New("semantic post search unavailable")
	}
	var payload semanticPostResponse
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return nil, err
	}
	return payload.Results, nil
}

type hybridPostSearch struct {
	repo              postSearchRepository
	semantic          semanticPostSearcher
	semanticThreshold float64
}

func newHybridPostSearch(repo postSearchRepository) *hybridPostSearch {
	threshold := defaultPostSemanticThreshold
	if raw := strings.TrimSpace(os.Getenv("SHAREO_POST_SEARCH_SEMANTIC_THRESHOLD")); raw != "" {
		if value, err := strconv.ParseFloat(raw, 64); err == nil && value >= 0 && value <= 1 {
			threshold = value
		}
	}
	return &hybridPostSearch{
		repo: repo, semantic: newHTTPSemanticPostSearcher(), semanticThreshold: threshold,
	}
}

type rankedCandidate struct {
	postID    int64
	createdAt time.Time
	score     float64
	fullPost  *model.Post // set only in fallback path when meta repo is unavailable
}

func (s *hybridPostSearch) Search(ctx context.Context, query string, page, pageSize int) ([]model.Post, int64, error) {
	// Concurrent independent recall: failure of one branch must NOT cancel the other.
	var (
		keyword     []repository.PostSearchCandidate
		keywordErr  error
		semantic    []semanticPostCandidate
		semanticErr error
		wg          sync.WaitGroup
	)
	metaRepo, hasMetaRepo := s.repo.(postSearchMetaRepository)

	wg.Add(2)
	go func() {
		defer wg.Done()
		if hasMetaRepo {
			keyword, keywordErr = metaRepo.SearchKeywordCandidatesContext(ctx, query, postSearchCandidateLimit)
		} else {
			keyword, keywordErr = s.repo.SearchKeywordCandidates(query, postSearchCandidateLimit)
		}
	}()
	go func() {
		defer wg.Done()
		semantic, semanticErr = s.semantic.Search(ctx, query, postSearchCandidateLimit)
	}()
	wg.Wait()

	if keywordErr != nil && semanticErr != nil {
		if errors.Is(semanticErr, ErrAISearchBusy) {
			return nil, 0, fmt.Errorf("%w: %w", ErrPostSearchUnavailable, ErrAISearchBusy)
		}
		return nil, 0, ErrPostSearchUnavailable
	}

	// Hoist query normalization and n-gram counting outside candidate loops.
	normalizedQuery := normalizeSearchText(query)
	queryCount, queryTermLen := countSearchNgrams(normalizedQuery)

	keywordRanks := make(map[int64]int, len(keyword))
	semanticRanks := make(map[int64]int, len(semantic))
	keywordByID := make(map[int64]repository.PostSearchCandidate, len(keyword))
	ids := make([]int64, 0, len(keyword)+len(semantic))
	seen := make(map[int64]struct{}, len(keyword)+len(semantic))

	for index, item := range keyword {
		if item.PostID <= 0 || !keywordCandidateAcceptedPrepared(normalizedQuery, queryCount, queryTermLen, item.Content) {
			continue
		}
		if _, ok := keywordRanks[item.PostID]; !ok {
			keywordRanks[item.PostID] = index + 1
			keywordByID[item.PostID] = item
		}
		if _, ok := seen[item.PostID]; !ok {
			seen[item.PostID] = struct{}{}
			ids = append(ids, item.PostID)
		}
	}
	semanticOnlyIDs := make([]int64, 0, len(semantic))
	for index, item := range semantic {
		if item.PostID <= 0 || item.Score < s.semanticThreshold {
			continue
		}
		if _, ok := semanticRanks[item.PostID]; !ok {
			semanticRanks[item.PostID] = index + 1
		}
		if _, ok := seen[item.PostID]; !ok {
			seen[item.PostID] = struct{}{}
			ids = append(ids, item.PostID)
			semanticOnlyIDs = append(semanticOnlyIDs, item.PostID)
		}
	}

	if len(ids) == 0 {
		return []model.Post{}, 0, nil
	}

	var ranked []rankedCandidate
	if hasMetaRepo {
		// Two-stage hydration: verify visibility & score using lightweight (id, content, created_at).
		candidates := make([]repository.PostSearchCandidate, 0, len(ids))
		for _, id := range ids {
			if kw, ok := keywordByID[id]; ok {
				candidates = append(candidates, kw)
			}
		}
		if len(semanticOnlyIDs) > 0 {
			metaRows, err := metaRepo.FindSearchMetaByIDs(ctx, semanticOnlyIDs)
			if err != nil {
				return nil, 0, err
			}
			candidates = append(candidates, metaRows...)
		}
		ranked = make([]rankedCandidate, 0, len(candidates))
		for _, cand := range candidates {
			ranked = append(ranked, rankedCandidate{
				postID:    cand.PostID,
				createdAt: cand.CreatedAt,
				score:     scoreHybridCandidate(normalizedQuery, queryCount, queryTermLen, cand.Content, semanticRanks[cand.PostID], keywordRanks[cand.PostID]),
			})
		}
	} else {
		// Compatibility fallback for lightweight test repositories.
		posts, err := s.repo.FindByIDs(ids)
		if err != nil {
			return nil, 0, err
		}
		ranked = make([]rankedCandidate, 0, len(posts))
		for i := range posts {
			p := posts[i]
			ranked = append(ranked, rankedCandidate{
				postID:    p.ID,
				createdAt: p.CreatedAt,
				score:     scoreHybridCandidate(normalizedQuery, queryCount, queryTermLen, p.Content, semanticRanks[p.ID], keywordRanks[p.ID]),
				fullPost:  &p,
			})
		}
	}

	sort.SliceStable(ranked, func(i, j int) bool {
		if math.Abs(ranked[i].score-ranked[j].score) > 1e-12 {
			return ranked[i].score > ranked[j].score
		}
		if !ranked[i].createdAt.Equal(ranked[j].createdAt) {
			return ranked[i].createdAt.After(ranked[j].createdAt)
		}
		return ranked[i].postID > ranked[j].postID
	})

	total := int64(len(ranked))
	if page <= 0 {
		page = 1
	}
	if pageSize <= 0 || pageSize > 50 {
		pageSize = 12
	}
	start := (page - 1) * pageSize
	if start >= len(ranked) {
		return []model.Post{}, total, nil
	}
	end := min(start+pageSize, len(ranked))
	pageSlice := ranked[start:end]

	if !hasMetaRepo {
		result := make([]model.Post, 0, len(pageSlice))
		for _, item := range pageSlice {
			result = append(result, *item.fullPost)
		}
		return result, total, nil
	}

	// Stage 2: hydrate full posts (authors + images) ONLY for the final page slice.
	pageIDs := make([]int64, 0, len(pageSlice))
	for _, item := range pageSlice {
		pageIDs = append(pageIDs, item.postID)
	}
	posts, err := s.repo.FindByIDs(pageIDs)
	if err != nil {
		return nil, 0, err
	}
	return posts, total, nil
}

func scoreHybridCandidate(normalizedQuery string, queryCount map[string]int, queryTermLen int, content string, semanticRank, keywordRank int) float64 {
	semanticScore := rankScore(semanticRank)
	keywordScore := rankScore(keywordRank)
	normalizedContent := normalizeSearchText(content)
	overlap := lexicalOverlapPrepared(queryCount, queryTermLen, normalizedContent)
	exact := 0.0
	if normalizedQuery != "" && strings.Contains(normalizedContent, normalizedQuery) {
		exact = 1
	}
	return 0.60*semanticScore + 0.20*keywordScore + 0.15*overlap + 0.05*exact
}

func keywordCandidateAccepted(query, content string) bool {
	normalizedQuery := normalizeSearchText(query)
	queryCount, queryTermLen := countSearchNgrams(normalizedQuery)
	return keywordCandidateAcceptedPrepared(normalizedQuery, queryCount, queryTermLen, content)
}

func keywordCandidateAcceptedPrepared(normalizedQuery string, queryCount map[string]int, queryTermLen int, content string) bool {
	normalizedContent := normalizeSearchText(content)
	if normalizedQuery == "" || normalizedContent == "" {
		return false
	}
	return strings.Contains(normalizedContent, normalizedQuery) ||
		lexicalOverlapPrepared(queryCount, queryTermLen, normalizedContent) >= minKeywordLexicalOverlap
}

func rankScore(rank int) float64 {
	if rank <= 0 {
		return 0
	}
	return 1 / math.Log2(float64(rank)+1)
}

func normalizeSearchText(value string) string {
	var builder strings.Builder
	for _, r := range strings.ToLower(value) {
		if unicode.IsLetter(r) || unicode.IsNumber(r) {
			builder.WriteRune(r)
		}
	}
	return builder.String()
}

func searchNgramsNormalized(normalized string) []string {
	runes := []rune(normalized)
	if len(runes) == 0 {
		return nil
	}
	if len(runes) == 1 {
		return []string{string(runes)}
	}
	result := make([]string, 0, len(runes)-1)
	for index := 0; index < len(runes)-1; index++ {
		result = append(result, string(runes[index:index+2]))
	}
	return result
}

func countSearchNgrams(normalized string) (map[string]int, int) {
	terms := searchNgramsNormalized(normalized)
	if len(terms) == 0 {
		return nil, 0
	}
	counts := make(map[string]int, len(terms))
	for _, term := range terms {
		counts[term]++
	}
	return counts, len(terms)
}

func lexicalOverlapPrepared(queryCount map[string]int, queryTermLen int, normalizedContent string) float64 {
	if queryTermLen == 0 {
		return 0
	}
	contentCount, contentTermLen := countSearchNgrams(normalizedContent)
	if contentTermLen == 0 {
		return 0
	}
	intersection := 0
	for term, count := range queryCount {
		intersection += min(count, contentCount[term])
	}
	return 2 * float64(intersection) / float64(queryTermLen+contentTermLen)
}

func lexicalOverlap(query, content string) float64 {
	queryCount, queryTermLen := countSearchNgrams(normalizeSearchText(query))
	return lexicalOverlapPrepared(queryCount, queryTermLen, normalizeSearchText(content))
}
