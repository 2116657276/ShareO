package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/zhoujianlin/ShareO/internal/model"
	"github.com/zhoujianlin/ShareO/internal/repository"
	"golang.org/x/sync/singleflight"
)

const (
	feedL1TTL          = 30 * time.Second
	feedL1MaxPages     = 64
	feedL1MaxCachePage = 5
)

type feedPageCacheEntry struct {
	posts     []model.Post
	total     int64
	expiresAt time.Time
}

type feedL1Cache struct {
	mu      sync.RWMutex
	gen     uint64
	entries map[string]feedPageCacheEntry
	sf      singleflight.Group
}

var defaultFeedL1 = &feedL1Cache{
	entries: make(map[string]feedPageCacheEntry, 16),
}

func (c *feedL1Cache) get(key string, now time.Time) ([]model.Post, int64, bool) {
	c.mu.RLock()
	entry, ok := c.entries[key]
	c.mu.RUnlock()
	if !ok || !entry.expiresAt.After(now) {
		return nil, 0, false
	}
	return cloneFeedPosts(entry.posts), entry.total, true
}

func (c *feedL1Cache) generation() uint64 {
	c.mu.RLock()
	g := c.gen
	c.mu.RUnlock()
	return g
}

func (c *feedL1Cache) setIfUnchanged(expectedGen uint64, key string, posts []model.Post, total int64, now time.Time) {
	c.mu.Lock()
	if c.gen != expectedGen {
		c.mu.Unlock()
		return
	}
	if len(c.entries) >= feedL1MaxPages {
		// Evict expired or clear to stay strictly bounded.
		for k, v := range c.entries {
			if !v.expiresAt.After(now) {
				delete(c.entries, k)
			}
		}
		if len(c.entries) >= feedL1MaxPages {
			c.entries = make(map[string]feedPageCacheEntry, 16)
		}
	}
	c.entries[key] = feedPageCacheEntry{
		posts:     cloneFeedPosts(posts),
		total:     total,
		expiresAt: now.Add(feedL1TTL),
	}
	c.mu.Unlock()
}

func (c *feedL1Cache) invalidateAll() {
	c.mu.Lock()
	c.gen++
	c.entries = make(map[string]feedPageCacheEntry, 16)
	c.mu.Unlock()
}

// cloneFeedPosts shallow-copies the posts slice and each FeaturedComment struct
// so per-user IsLiked mutations never race on shared cached objects.
func cloneFeedPosts(src []model.Post) []model.Post {
	if len(src) == 0 {
		return []model.Post{}
	}
	dst := make([]model.Post, len(src))
	copy(dst, src)
	for i := range dst {
		if dst[i].FeaturedComment != nil {
			fc := *dst[i].FeaturedComment
			dst[i].FeaturedComment = &fc
		}
	}
	return dst
}

// InvalidateFeedL1Cache clears the in-process public feed page cache.
func InvalidateFeedL1Cache() {
	defaultFeedL1.invalidateAll()
}

type FeedService struct {
	postRepo        *repository.PostRepo
	likeRepo        *repository.LikeRepo
	commentRepo     *repository.CommentRepo
	commentLikeRepo *repository.CommentLikeRepo
	search          *hybridPostSearch
}

func NewFeedService() *FeedService {
	postRepo := repository.NewPostRepo()
	return &FeedService{
		postRepo:        postRepo,
		likeRepo:        repository.NewLikeRepo(),
		commentRepo:     repository.NewCommentRepo(),
		commentLikeRepo: repository.NewCommentLikeRepo(),
		search:          newHybridPostSearch(postRepo),
	}
}

type FeedReq struct {
	Sort     string `form:"sort"` // model.SortLatest (default) or "hot"
	UserID   *int64 `form:"user_id"`
	Page     int    `form:"page"`
	PageSize int    `form:"page_size"`
}

func (s *FeedService) GetFeed(req FeedReq, currentUserID int64) ([]model.Post, int64, error) {
	if req.Page <= 0 {
		req.Page = 1
	}
	if req.PageSize <= 0 || req.PageSize > 50 {
		req.PageSize = 20
	}
	if req.Sort == "" {
		req.Sort = model.SortLatest
	}

	// Process-local whole-page + featured-comment L1 cache with singleflight for
	// public feed pages (latest & hot, pages 1..5).
	if req.UserID == nil && req.Page <= feedL1MaxCachePage && (req.Sort == model.SortLatest || req.Sort == model.SortHot) {
		cacheKey := fmt.Sprintf("feed:%s:%d:%d", req.Sort, req.Page, req.PageSize)
		now := time.Now()
		if cached, total, ok := defaultFeedL1.get(cacheKey, now); ok {
			s.fillUserInteraction(cached, currentUserID)
			s.fillFeaturedCommentLikes(cached, currentUserID)
			return cached, total, nil
		}
		type sfResult struct {
			posts []model.Post
			total int64
		}
		v, err, _ := defaultFeedL1.sf.Do(cacheKey, func() (any, error) {
			if cached, total, ok := defaultFeedL1.get(cacheKey, time.Now()); ok {
				return sfResult{posts: cached, total: total}, nil
			}
			gen := defaultFeedL1.generation()
			posts, total, err := s.loadPublicFeedPage(req)
			if err != nil {
				return nil, err
			}
			defaultFeedL1.setIfUnchanged(gen, cacheKey, posts, total, time.Now())
			return sfResult{posts: posts, total: total}, nil
		})
		if err != nil {
			return nil, 0, err
		}
		res := v.(sfResult)
		posts := cloneFeedPosts(res.posts)
		s.fillUserInteraction(posts, currentUserID)
		s.fillFeaturedCommentLikes(posts, currentUserID)
		return posts, res.total, nil
	}

	q := repository.FeedQuery{
		UserID:   req.UserID,
		Sort:     req.Sort,
		Page:     req.Page,
		PageSize: req.PageSize,
	}

	posts, total, err := s.postRepo.Feed(q)
	if err != nil {
		return nil, 0, err
	}

	s.fillUserInteraction(posts, currentUserID)
	s.fillFeaturedComments(posts, currentUserID)
	return posts, total, nil
}

// loadPublicFeedPage loads a public feed page (anonymous base + featured comments)
// using Redis ID cache for latest page 1 when available, falling back to PostgreSQL.
func (s *FeedService) loadPublicFeedPage(req FeedReq) ([]model.Post, int64, error) {
	if req.Page == 1 && req.Sort == model.SortLatest && req.UserID == nil {
		cached, cachedTotal, ok := s.getCachedFeed()
		if ok && (len(cached) >= req.PageSize || int64(len(cached)) == cachedTotal) {
			result := cached
			if len(result) > req.PageSize {
				result = result[:req.PageSize]
			}
			s.fillFeaturedComments(result, 0)
			return result, cachedTotal, nil
		}
	}

	q := repository.FeedQuery{
		UserID:   req.UserID,
		Sort:     req.Sort,
		Page:     req.Page,
		PageSize: req.PageSize,
	}
	posts, total, err := s.postRepo.Feed(q)
	if err != nil {
		return nil, 0, err
	}
	s.fillFeaturedComments(posts, 0)

	if req.Page == 1 && req.Sort == model.SortLatest && req.UserID == nil {
		s.cacheFeed(posts, total)
	}
	return posts, total, nil
}

func (s *FeedService) GetFollowingFeed(req FeedReq, currentUserID int64) ([]model.Post, int64, error) {
	if currentUserID <= 0 {
		return nil, 0, errors.New("following feed requires authentication")
	}
	if req.Page <= 0 {
		req.Page = 1
	}
	if req.PageSize <= 0 || req.PageSize > 50 {
		req.PageSize = 20
	}
	posts, total, err := s.postRepo.FollowingFeed(currentUserID, req.Page, req.PageSize)
	if err != nil {
		return nil, 0, err
	}
	s.fillUserInteraction(posts, currentUserID)
	s.fillFeaturedComments(posts, currentUserID)
	return posts, total, nil
}

func (s *FeedService) Search(ctx context.Context, q string, page, pageSize int, currentUserID int64) ([]model.Post, int64, error) {
	posts, total, err := s.search.Search(ctx, q, page, pageSize)
	if err != nil {
		return nil, 0, err
	}
	s.fillUserInteraction(posts, currentUserID)
	s.fillFeaturedComments(posts, currentUserID)
	return posts, total, nil
}

func (s *FeedService) fillUserInteraction(posts []model.Post, userID int64) {
	if userID <= 0 || len(posts) == 0 {
		return
	}
	postIDs := make([]int64, len(posts))
	for i, p := range posts {
		postIDs[i] = p.ID
	}
	likedMap := s.likeRepo.GetUserLikedPostIDs(userID, postIDs)
	for i := range posts {
		posts[i].IsLiked = likedMap[posts[i].ID]
	}
}

func (s *FeedService) fillFeaturedComments(posts []model.Post, userID int64) {
	if len(posts) == 0 || s.commentRepo == nil {
		return
	}
	postIDs := make([]int64, len(posts))
	for i := range posts {
		postIDs[i] = posts[i].ID
	}
	featured, err := s.commentRepo.FindFeaturedByPostIDs(postIDs, userID)
	if err != nil {
		// The post feed remains usable if an older database has not received
		// the additive comment-like migration yet; the preview is optional.
		slog.Warn("failed to load featured comments", "err", err)
		return
	}
	for i := range posts {
		posts[i].FeaturedComment = featured[posts[i].ID]
	}
}

func (s *FeedService) fillFeaturedCommentLikes(posts []model.Post, userID int64) {
	if userID <= 0 || len(posts) == 0 {
		return
	}
	featuredIDs := make([]int64, 0, len(posts))
	for i := range posts {
		if posts[i].FeaturedComment != nil {
			featuredIDs = append(featuredIDs, posts[i].FeaturedComment.ID)
		}
	}
	if len(featuredIDs) == 0 {
		return
	}
	likeRepo := s.commentLikeRepo
	if likeRepo == nil {
		likeRepo = repository.NewCommentLikeRepo()
	}
	liked := likeRepo.GetUserLikedCommentIDs(userID, featuredIDs)
	for i := range posts {
		if posts[i].FeaturedComment != nil {
			posts[i].FeaturedComment.IsLiked = liked[posts[i].FeaturedComment.ID]
		}
	}
}

// cachedFeedData stores only post IDs and total count — not full Post objects.
// This reduces Redis memory pressure and ensures user data (avatars, usernames) is always fresh.
type cachedFeedData struct {
	PostIDs []int64 `json:"post_ids"`
	Total   int64   `json:"total"`
}

func (s *FeedService) cacheFeed(posts []model.Post, total int64) {
	if repository.RDB == nil {
		return
	}
	ctx := context.Background()
	key := "feed:latest:page1"
	ids := make([]int64, len(posts))
	for i, p := range posts {
		ids[i] = p.ID
	}
	data, err := json.Marshal(cachedFeedData{PostIDs: ids, Total: total})
	if err != nil {
		return
	}
	repository.RDB.Set(ctx, key, data, 2*time.Minute)
}

func (s *FeedService) InvalidateCache() {
	if repository.RDB != nil {
		repository.RDB.Del(context.Background(), "feed:latest:page1")
	}
	InvalidateFeedL1Cache()
}

func (s *FeedService) getCachedFeed() ([]model.Post, int64, bool) {
	if repository.RDB == nil {
		return nil, 0, false
	}
	ctx := context.Background()
	key := "feed:latest:page1"
	bytes, err := repository.RDB.Get(ctx, key).Bytes()
	if err != nil {
		return nil, 0, false
	}
	var data cachedFeedData
	if err := json.Unmarshal(bytes, &data); err != nil {
		return nil, 0, false
	}
	// Re-query from DB to get fresh data (avatars, usernames, etc.)
	posts, err := s.postRepo.FindByIDs(data.PostIDs)
	if err != nil {
		slog.Warn("failed to re-query cached feed posts", "err", err)
		return nil, 0, false
	}
	slog.Debug("feed served from Redis cache", "cache_format", "ids")
	return posts, data.Total, true
}
