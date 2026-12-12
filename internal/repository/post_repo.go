package repository

import (
	"context"
	"errors"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/zhoujianlin/ShareO/internal/model"
	"github.com/zhoujianlin/ShareO/internal/pkg/upload"
	"github.com/zhoujianlin/ShareO/internal/repository/sqlcgen"
)

type PostRepo struct{}

func NewPostRepo() *PostRepo { return &PostRepo{} }

type IndexImage struct {
	ImageID   int64     `json:"image_id"`
	ObjectKey string    `json:"object_key"`
	ImageURL  string    `json:"image_url"`
	CreatedAt time.Time `json:"created_at"`
}

type IndexPayload struct {
	PostID    int64        `json:"post_id"`
	Status    string       `json:"status"`
	Content   string       `json:"content"`
	CreatedAt time.Time    `json:"created_at"`
	Images    []IndexImage `json:"images"`
}

type PostSearchCandidate struct {
	PostID    int64     `json:"post_id"`
	Content   string    `json:"content"`
	Score     float64   `json:"score"`
	CreatedAt time.Time `json:"created_at"`
}

func buildIndexPayload(post model.Post) IndexPayload {
	payload := IndexPayload{PostID: post.ID, Status: post.Status, Content: post.Content, CreatedAt: post.CreatedAt}
	for _, image := range post.Images {
		objectKey := image.ImageURL
		if marker := strings.Index(objectKey, "/api/v1/images/"); marker >= 0 {
			objectKey = objectKey[marker+len("/api/v1/images/"):]
		}
		objectKey = strings.TrimPrefix(objectKey, "/")
		if objectKey == "" {
			continue
		}
		payload.Images = append(payload.Images, IndexImage{
			ImageID: image.ID, ObjectKey: objectKey,
			ImageURL: "/api/v1/images/" + objectKey, CreatedAt: image.CreatedAt,
		})
	}
	return payload
}

// escapeLikePattern escapes backslashes and LIKE wildcard characters.
func escapeLikePattern(q string) string {
	return strings.NewReplacer("\\", "\\\\", "%", "\\%", "_", "\\_").Replace(q)
}

func (r *PostRepo) SearchKeywordCandidates(query string, limit int) ([]PostSearchCandidate, error) {
	return r.SearchKeywordCandidatesContext(context.Background(), query, limit)
}

func (r *PostRepo) SearchKeywordCandidatesContext(ctx context.Context, query string, limit int) ([]PostSearchCandidate, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return nil, nil
	}
	if limit < 1 || limit > 200 {
		limit = 200
	}
	return selectRows[PostSearchCandidate](ctx, DB, `
        SELECT id AS post_id, content, created_at, 0::double precision AS score FROM posts
        WHERE status = 'approved' AND is_deleted = 0 AND content LIKE $1 ESCAPE '\'
        ORDER BY created_at DESC, id DESC LIMIT $2`, "%"+escapeLikePattern(query)+"%", limit)
}

// FindSearchMetaByIDs loads only the minimal columns required for visibility
// filtering, hybrid ranking, and pagination before hydrating the final page.
func (r *PostRepo) FindSearchMetaByIDs(ctx context.Context, ids []int64) ([]PostSearchCandidate, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	return selectRows[PostSearchCandidate](ctx, DB, `
        SELECT id AS post_id, content, created_at, 0::double precision AS score
        FROM posts
        WHERE id = ANY($1::bigint[]) AND status = 'approved' AND is_deleted = 0`, ids)
}

func (r *PostRepo) SearchApprovedPosts(query string, limit int) ([]IndexPayload, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return nil, nil
	}
	if limit < 1 || limit > 10 {
		limit = 10
	}
	return listIndexPayloads(`
        SELECT * FROM posts WHERE status = 'approved' AND is_deleted = 0 AND content LIKE $1 ESCAPE '\'
        ORDER BY id DESC LIMIT $2`, "%"+escapeLikePattern(query)+"%", limit)
}

func (r *PostRepo) ReadApprovedPosts(ids []int64) ([]IndexPayload, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	if len(ids) > 10 {
		ids = ids[:10]
	}
	posts, err := r.FindByIDs(ids)
	if err != nil {
		return nil, err
	}
	return indexPayloads(posts), nil
}

func (r *PostRepo) Create(post *model.Post) error {
	ctx := context.Background()
	return pgx.BeginFunc(ctx, DB, func(tx pgx.Tx) error {
		return insertPost(ctx, tx, post)
	})
}

func insertPost(ctx context.Context, tx pgx.Tx, post *model.Post) error {
	if post.Status == "" {
		post.Status = model.StatusPending
	}
	err := tx.QueryRow(ctx, `
        INSERT INTO posts (user_id, content, cover_image, view_count, like_count, comment_count,
                           status, review_comment, reviewed_by, reviewed_at, is_deleted)
        VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11) RETURNING id, created_at, updated_at`,
		post.UserID, post.Content, post.CoverImage, post.ViewCount, post.LikeCount, post.CommentCount,
		post.Status, post.ReviewComment, post.ReviewedBy, post.ReviewedAt, post.IsDeleted,
	).Scan(&post.ID, &post.CreatedAt, &post.UpdatedAt)
	if err != nil {
		return err
	}
	for i := range post.Images {
		image := &post.Images[i]
		image.PostID = post.ID
		if err := tx.QueryRow(ctx, `
            INSERT INTO post_images (post_id, image_url, sort_order, width, height)
            VALUES ($1,$2,$3,$4,$5) RETURNING id, created_at`,
			post.ID, image.ImageURL, image.SortOrder, image.Width, image.Height,
		).Scan(&image.ID, &image.CreatedAt); err != nil {
			return err
		}
	}
	return nil
}

func (r *PostRepo) CreateWithUploadedArtifacts(ctx context.Context, userID int64, post *model.Post) error {
	if post == nil || post.UserID != userID || len(post.Images) == 0 {
		return ErrUploadArtifactInvalid
	}
	objectKeys := make([]string, 0, len(post.Images))
	for _, image := range post.Images {
		key, err := upload.ObjectKeyFromImageURL(image.ImageURL)
		if err != nil {
			return ErrUploadArtifactInvalid
		}
		objectKeys = append(objectKeys, key)
	}
	if DB == nil {
		return errors.New("database not initialized")
	}
	return pgx.BeginFunc(ctx, DB, func(tx pgx.Tx) error {
		if err := insertPost(ctx, tx, post); err != nil {
			return err
		}
		return bindArtifactsForPost(ctx, tx, userID, post.ID, objectKeys)
	})
}

func (r *PostRepo) FindByID(id int64) (*model.Post, error) {
	ctx := context.Background()
	posts, err := postsWithDetails(ctx, DB, "SELECT * FROM posts WHERE id = $1", id)
	if err != nil || len(posts) == 0 {
		return nil, err
	}
	return &posts[0], nil
}

func (r *PostRepo) FindByIDs(ids []int64) ([]model.Post, error) {
	return approvedPostsByID(context.Background(), DB, ids)
}

func approvedPostsByID(ctx context.Context, db sqlcgen.DBTX, ids []int64) ([]model.Post, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	posts, err := postsWithDetails(ctx, db, `
        SELECT * FROM posts WHERE id = ANY($1::bigint[]) AND status = 'approved' AND is_deleted = 0`, ids)
	if err != nil {
		return nil, err
	}
	order := make(map[int64]int, len(ids))
	for index, id := range ids {
		order[id] = index
	}
	sort.Slice(posts, func(i, j int) bool { return order[posts[i].ID] < order[posts[j].ID] })
	return posts, nil
}

func postsWithDetails(ctx context.Context, db sqlcgen.DBTX, statement string, args ...any) ([]model.Post, error) {
	posts, err := selectRows[model.Post](ctx, db, statement, args...)
	if err != nil || len(posts) == 0 {
		return posts, err
	}
	ids := make([]int64, 0, len(posts))
	for _, post := range posts {
		ids = append(ids, post.UserID)
	}
	users, err := loadUsers(ctx, db, ids)
	if err != nil {
		return nil, err
	}
	for i := range posts {
		posts[i].User = users[posts[i].UserID]
	}
	return posts, attachPostImages(ctx, db, posts)
}

func attachPostImages(ctx context.Context, db sqlcgen.DBTX, posts []model.Post) error {
	if len(posts) == 0 {
		return nil
	}
	ids := make([]int64, 0, len(posts))
	byID := make(map[int64]*model.Post, len(posts))
	for i := range posts {
		ids = append(ids, posts[i].ID)
		byID[posts[i].ID] = &posts[i]
	}
	images, err := selectRows[model.PostImage](ctx, db, `
        SELECT * FROM post_images WHERE post_id = ANY($1::bigint[]) ORDER BY sort_order, id`, ids)
	if err != nil {
		return err
	}
	for _, image := range images {
		post := byID[image.PostID]
		post.Images = append(post.Images, image)
	}
	return nil
}

func (r *PostRepo) FindByIDLight(id int64) (*model.Post, error) {
	post, err := selectRow[model.Post](context.Background(), DB, "SELECT * FROM posts WHERE id = $1", id)
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	return post, err
}

func (r *PostRepo) IsApprovedImage(ctx context.Context, objectName string) (bool, error) {
	if DB == nil {
		return false, errors.New("database not initialized")
	}
	return sqlcgen.New(DB).IsApprovedImage(ctx, sqlcgen.IsApprovedImageParams{
		ImageUrl: "/api/v1/images/" + objectName, ObjectKey: objectName,
	})
}

func (r *PostRepo) GetIndexPayload(id int64) (*IndexPayload, error) {
	items, err := listIndexPayloads("SELECT * FROM posts WHERE id = $1 AND status = 'approved' AND is_deleted = 0", id)
	if err != nil || len(items) == 0 {
		return nil, err
	}
	return &items[0], nil
}

func (r *PostRepo) ListIndexPayloads(afterID int64, limit int) ([]IndexPayload, error) {
	return listIndexPayloads(`
        SELECT * FROM posts WHERE id > $1 AND status = 'approved' AND is_deleted = 0
        ORDER BY id LIMIT $2`, afterID, limit)
}

func listIndexPayloads(statement string, args ...any) ([]IndexPayload, error) {
	ctx := context.Background()
	posts, err := selectRows[model.Post](ctx, DB, statement, args...)
	if err != nil {
		return nil, err
	}
	if err := attachPostImages(ctx, DB, posts); err != nil {
		return nil, err
	}
	return indexPayloads(posts), nil
}

func indexPayloads(posts []model.Post) []IndexPayload {
	result := make([]IndexPayload, 0, len(posts))
	for _, post := range posts {
		result = append(result, buildIndexPayload(post))
	}
	return result
}

func (r *PostRepo) Update(post *model.Post) error {
	return requireAffected(DB.Exec(context.Background(), `
        UPDATE posts SET content = $1, status = $2
        WHERE id = $3 AND user_id = $4 AND is_deleted = 0`, post.Content, post.Status, post.ID, post.UserID))
}

func (r *PostRepo) SoftDelete(id, userID int64) error {
	return deletePost(id, &userID)
}

func (r *PostRepo) AdminSoftDelete(id int64) error {
	return deletePost(id, nil)
}

func deletePost(id int64, owner *int64) error {
	ctx := context.Background()
	return pgx.BeginFunc(ctx, DB, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, "UPDATE posts SET is_deleted = 1 WHERE id = $1 AND ($2::bigint IS NULL OR user_id = $2)", id, owner)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			if owner == nil {
				return ErrNotFound
			}
			return nil
		}
		return releaseArtifactsForPost(ctx, tx, id)
	})
}

// FeedQuery holds the filters and pagination for the feed.
type FeedQuery struct {
	UserID   *int64
	Status   string
	Sort     string
	Page     int
	PageSize int
}

func (r *PostRepo) Feed(q FeedQuery) ([]model.Post, int64, error) {
	ctx := context.Background()
	if q.Status == "" {
		q.Status = model.StatusApproved
	}
	offset := (q.Page - 1) * q.PageSize
	// Public feed fast path uses literal status = 'approved' AND is_deleted = 0
	// so PostgreSQL can use the partial expression index idx_posts_approved_hot_score.
	if q.Status == model.StatusApproved && q.UserID == nil {
		const pubFilter = " FROM posts WHERE status = 'approved' AND is_deleted = 0"
		var total int64
		if err := DB.QueryRow(ctx, "SELECT count(*)"+pubFilter).Scan(&total); err != nil {
			return nil, 0, err
		}
		order := "created_at DESC"
		if q.Sort == model.SortHot {
			order = "(like_count * 3 + comment_count * 2 + view_count) DESC, created_at DESC"
		}
		posts, err := postsWithDetails(ctx, DB, "SELECT *"+pubFilter+" ORDER BY "+order+" LIMIT $1 OFFSET $2",
			q.PageSize, offset)
		return posts, total, err
	}

	const filter = " FROM posts WHERE status = $1 AND is_deleted = 0 AND ($2::bigint IS NULL OR user_id = $2)"
	var total int64
	if err := DB.QueryRow(ctx, "SELECT count(*)"+filter, q.Status, q.UserID).Scan(&total); err != nil {
		return nil, 0, err
	}
	order := "created_at DESC"
	if q.Sort == model.SortHot {
		order = "(like_count * 3 + comment_count * 2 + view_count) DESC, created_at DESC"
	}
	posts, err := postsWithDetails(ctx, DB, "SELECT *"+filter+" ORDER BY "+order+" LIMIT $3 OFFSET $4",
		q.Status, q.UserID, q.PageSize, offset)
	return posts, total, err
}

func (r *PostRepo) FollowingFeed(userID int64, page, pageSize int) ([]model.Post, int64, error) {
	ctx := context.Background()
	const filter = `
        FROM posts AS p JOIN follows AS f ON f.followee_id = p.user_id AND f.follower_id = $1
        WHERE p.is_deleted = 0 AND p.status = 'approved'`
	var total int64
	if err := DB.QueryRow(ctx, "SELECT count(*) "+filter, userID).Scan(&total); err != nil {
		return nil, 0, err
	}
	posts, err := postsWithDetails(ctx, DB, "SELECT p.* "+filter+" ORDER BY p.created_at DESC, p.id DESC LIMIT $2 OFFSET $3",
		userID, pageSize, (page-1)*pageSize)
	if err != nil {
		return nil, 0, err
	}
	return posts, total, nil
}

func (r *PostRepo) IncrementView(id int64) {
	if _, err := DB.Exec(context.Background(), "UPDATE posts SET view_count = view_count + 1 WHERE id = $1", id); err != nil {
		slog.Warn("failed to increment post view count", "post_id", id, "err", err)
	}
}

// sortedViewDeltas filters valid positive entries and returns parallel (ids, counts)
// slices sorted by ascending post ID so multi-row UPDATE acquires row locks in a
// deterministic global order and cannot deadlock with concurrent updates.
func sortedViewDeltas(deltas map[int64]int32) ([]int64, []int32) {
	if len(deltas) == 0 {
		return nil, nil
	}
	ids := make([]int64, 0, len(deltas))
	for id, delta := range deltas {
		if id > 0 && delta > 0 {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	counts := make([]int32, len(ids))
	for i, id := range ids {
		counts[i] = deltas[id]
	}
	return ids, counts
}

// BatchIncrementViews applies aggregated view count deltas in one set-based UPDATE
// without modifying updated_at (guarded by the conditional trg_posts_updated_at trigger).
func (r *PostRepo) BatchIncrementViews(ctx context.Context, deltas map[int64]int32) error {
	if DB == nil || len(deltas) == 0 {
		return nil
	}
	ids, counts := sortedViewDeltas(deltas)
	if len(ids) == 0 {
		return nil
	}
	_, err := DB.Exec(ctx, `
        UPDATE posts AS p
        SET view_count = p.view_count + v.delta
        FROM unnest($1::bigint[], $2::integer[]) AS v(id, delta)
        WHERE p.id = v.id`, ids, counts)
	return err
}

func (r *PostRepo) UpdateStatus(id int64, status, comment string, reviewerID int64) error {
	return requireAffected(DB.Exec(context.Background(), `
        UPDATE posts SET status = $2, review_comment = COALESCE(NULLIF($3, ''), review_comment),
            reviewed_by = $4, reviewed_at = $5 WHERE id = $1`, id, status, comment, reviewerID, time.Now()))
}

func (r *PostRepo) CountByStatus(status string) int64 {
	return countPosts("SELECT count(*) FROM posts WHERE status = $1 AND is_deleted = 0", status)
}

func (r *PostRepo) CountTotal() int64 {
	return countPosts("SELECT count(*) FROM posts WHERE is_deleted = 0")
}

func (r *PostRepo) CountByUser(userID int64) int64 {
	return countPosts("SELECT count(*) FROM posts WHERE user_id = $1 AND is_deleted = 0 AND status = 'approved'", userID)
}

func countPosts(statement string, args ...any) int64 {
	var count int64
	if err := DB.QueryRow(context.Background(), statement, args...).Scan(&count); err != nil {
		slog.Warn("failed to count posts", "err", err)
	}
	return count
}

func (r *PostRepo) Search(q string, page, pageSize int) ([]model.Post, int64, error) {
	ctx := context.Background()
	const filter = ` FROM posts WHERE is_deleted = 0 AND status = 'approved' AND content LIKE $1 ESCAPE '\'`
	pattern := "%" + escapeLikePattern(q) + "%"
	var total int64
	if err := DB.QueryRow(ctx, "SELECT count(*)"+filter, pattern).Scan(&total); err != nil {
		return nil, 0, err
	}
	posts, err := postsWithDetails(ctx, DB, "SELECT *"+filter+" ORDER BY created_at DESC LIMIT $2 OFFSET $3", pattern, pageSize, (page-1)*pageSize)
	return posts, total, err
}
