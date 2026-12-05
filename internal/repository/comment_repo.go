package repository

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/zhoujianlin/ShareO/internal/model"
)

type CommentRepo struct {
	likeRepo *CommentLikeRepo
}

type commentRow struct {
	ID         int64     `db:"id"`
	PostID     int64     `db:"post_id"`
	UserID     int64     `db:"user_id"`
	ParentID   *int64    `db:"parent_id"`
	ReplyToUID *int64    `db:"reply_to_uid"`
	Content    string    `db:"content"`
	LikeCount  int       `db:"like_count"`
	IsDeleted  int8      `db:"is_deleted"`
	CreatedAt  time.Time `db:"created_at"`
}

func (r commentRow) model() *model.Comment {
	return &model.Comment{
		ID:         r.ID,
		PostID:     r.PostID,
		UserID:     r.UserID,
		ParentID:   r.ParentID,
		ReplyToUID: r.ReplyToUID,
		Content:    r.Content,
		LikeCount:  r.LikeCount,
		IsDeleted:  r.IsDeleted,
		CreatedAt:  r.CreatedAt,
	}
}

type commentCountRow struct {
	Count int64 `db:"count"`
}

type commentDeleteRow struct {
	PostID int64 `db:"post_id"`
	UserID int64 `db:"user_id"`
}

type commentPostRow struct {
	PostID int64 `db:"post_id"`
}

func NewCommentRepo() *CommentRepo { return &CommentRepo{likeRepo: NewCommentLikeRepo()} }

func (r *CommentRepo) CountNonDeleted() int64 {
	row, err := selectRow[commentCountRow](
		context.Background(),
		DB,
		`SELECT COUNT(*) AS count FROM comments WHERE is_deleted = 0`,
	)
	if err != nil {
		slog.Warn("failed to count comments", "err", err)
		return 0
	}
	if row == nil {
		return 0
	}
	return row.Count
}

// HasUserCommented checks whether a user has commented on a given post.
func (r *CommentRepo) HasUserCommented(postID, userID int64) (bool, error) {
	row, err := selectRow[commentCountRow](
		context.Background(),
		DB,
		`SELECT COUNT(*) AS count
		 FROM comments
		 WHERE post_id = $1 AND user_id = $2 AND is_deleted = 0`,
		postID,
		userID,
	)
	if err != nil {
		return false, err
	}
	return row != nil && row.Count > 0, nil
}

func (r *CommentRepo) Create(comment *model.Comment) error {
	ctx := context.Background()
	return pgx.BeginFunc(ctx, DB, func(tx pgx.Tx) error {
		row, err := selectRow[commentRow](
			ctx,
			tx,
			`INSERT INTO comments (post_id, user_id, parent_id, reply_to_uid, content)
			 VALUES ($1, $2, $3, $4, $5)
			 RETURNING id, post_id, user_id, parent_id, reply_to_uid, content,
			           like_count, is_deleted, created_at`,
			comment.PostID,
			comment.UserID,
			comment.ParentID,
			comment.ReplyToUID,
			comment.Content,
		)
		if err != nil {
			return err
		}
		if row == nil {
			return ErrNotFound
		}
		created := row.model()
		comment.ID = created.ID
		comment.PostID = created.PostID
		comment.UserID = created.UserID
		comment.ParentID = created.ParentID
		comment.ReplyToUID = created.ReplyToUID
		comment.Content = created.Content
		comment.LikeCount = created.LikeCount
		comment.IsDeleted = created.IsDeleted
		comment.CreatedAt = created.CreatedAt

		tag, err := tx.Exec(
			ctx,
			`UPDATE posts
			 SET comment_count = (
			     SELECT COUNT(*)
			     FROM comments
			     WHERE post_id = $1 AND is_deleted = 0
			 )
			 WHERE id = $1`,
			comment.PostID,
		)
		return requireAffected(tag, err)
	})
}

func (r *CommentRepo) FindByPostID(postID int64, page, pageSize int) ([]model.Comment, int64, error) {
	return r.FindByPostIDForUser(postID, page, pageSize, 0)
}

func (r *CommentRepo) FindByPostIDForUser(postID int64, page, pageSize int, currentUserID int64) ([]model.Comment, int64, error) {
	ctx := context.Background()
	countRow, err := selectRow[commentCountRow](
		ctx,
		DB,
		`SELECT COUNT(*) AS count
		 FROM comments AS c
		 JOIN posts AS p ON p.id = c.post_id
		 WHERE c.post_id = $1
		   AND c.parent_id IS NULL
		   AND c.is_deleted = 0
		   AND p.is_deleted = 0
		   AND p.status = $2`,
		postID,
		model.StatusApproved,
	)
	if err != nil {
		return nil, 0, err
	}
	var total int64
	if countRow != nil {
		total = countRow.Count
	}

	topRows, err := selectRows[commentRow](
		ctx,
		DB,
		`SELECT c.id, c.post_id, c.user_id, c.parent_id, c.reply_to_uid,
		        c.content, c.like_count, c.is_deleted, c.created_at
		 FROM comments AS c
		 JOIN posts AS p ON p.id = c.post_id
		 WHERE c.post_id = $1
		   AND c.parent_id IS NULL
		   AND c.is_deleted = 0
		   AND p.is_deleted = 0
		   AND p.status = $2
		 ORDER BY c.created_at ASC, c.id ASC
		 OFFSET $3
		 LIMIT $4`,
		postID,
		model.StatusApproved,
		(page-1)*pageSize,
		pageSize,
	)
	if err != nil {
		return nil, 0, err
	}

	comments := make([]model.Comment, len(topRows))
	allComments := make([]*model.Comment, 0, len(topRows))
	commentByID := make(map[int64]*model.Comment, len(topRows))
	topIDs := make([]int64, 0, len(topRows))
	for index := range topRows {
		comments[index] = *topRows[index].model()
		comment := &comments[index]
		allComments = append(allComments, comment)
		commentByID[comment.ID] = comment
		topIDs = append(topIDs, comment.ID)
	}

	if len(topIDs) > 0 {
		childRows, err := selectRows[commentRow](
			ctx,
			DB,
			`WITH RECURSIVE descendants AS (
			     SELECT c.id, c.post_id, c.user_id, c.parent_id, c.reply_to_uid,
			            c.content, c.like_count, c.is_deleted, c.created_at,
			            ARRAY[c.id] AS visited
			     FROM comments AS c
			     WHERE c.parent_id = ANY($1)
			       AND c.post_id = $2
			       AND c.is_deleted = 0
			     UNION ALL
			     SELECT c.id, c.post_id, c.user_id, c.parent_id, c.reply_to_uid,
			            c.content, c.like_count, c.is_deleted, c.created_at,
			            d.visited || c.id
			     FROM comments AS c
			     JOIN descendants AS d ON c.parent_id = d.id
			     WHERE c.post_id = $2
			       AND c.is_deleted = 0
			       AND NOT c.id = ANY(d.visited)
			 )
			 SELECT id, post_id, user_id, parent_id, reply_to_uid,
			        content, like_count, is_deleted, created_at
			 FROM descendants
			 ORDER BY created_at ASC, id ASC`,
			topIDs,
			postID,
		)
		if err != nil {
			return nil, 0, err
		}

		childByID := make(map[int64]*model.Comment, len(childRows))
		for index := range childRows {
			child := childRows[index].model()
			childByID[child.ID] = child
			commentByID[child.ID] = child
			allComments = append(allComments, child)
		}
		for index := range childRows {
			row := childRows[index]
			if row.ParentID == nil {
				continue
			}
			child := childByID[row.ID]
			parent := commentByID[*row.ParentID]
			if child == nil || parent == nil || child == parent {
				continue
			}
			parent.Children = append(parent.Children, child)
		}
	}

	if err := enrichCommentUsers(ctx, allComments); err != nil {
		return nil, 0, err
	}
	r.fillLikeState(comments, currentUserID)
	return comments, total, nil
}

// FindFeaturedByPostIDs loads all eligible top-level comments in one ordered
// query. The first row for each post is the deterministic high-heat comment;
// User is preloaded in one additional association query rather than per post.
func (r *CommentRepo) FindFeaturedByPostIDs(postIDs []int64, currentUserID int64) (map[int64]*model.Comment, error) {
	result := make(map[int64]*model.Comment)
	if len(postIDs) == 0 {
		return result, nil
	}

	ctx := context.Background()
	rows, err := selectRows[commentRow](
		ctx,
		DB,
		`SELECT DISTINCT ON (c.post_id)
		        c.id, c.post_id, c.user_id, c.parent_id, c.reply_to_uid,
		        c.content, c.like_count, c.is_deleted, c.created_at
		 FROM comments AS c
		 JOIN posts AS p ON p.id = c.post_id
		 WHERE c.post_id = ANY($1)
		   AND c.parent_id IS NULL
		   AND c.is_deleted = 0
		   AND p.is_deleted = 0
		   AND p.status = $2
		 ORDER BY c.post_id ASC, c.like_count DESC, c.created_at DESC, c.id DESC`,
		postIDs,
		model.StatusApproved,
	)
	if err != nil {
		return nil, err
	}

	comments := make([]*model.Comment, 0, len(rows))
	featuredIDs := make([]int64, 0, len(rows))
	for index := range rows {
		comment := rows[index].model()
		result[comment.PostID] = comment
		comments = append(comments, comment)
		featuredIDs = append(featuredIDs, comment.ID)
	}
	if err := enrichCommentUsers(ctx, comments); err != nil {
		return nil, err
	}

	likeRepo := r.likeRepo
	if likeRepo == nil {
		likeRepo = NewCommentLikeRepo()
	}
	liked := likeRepo.GetUserLikedCommentIDs(currentUserID, featuredIDs)
	for _, comment := range result {
		comment.IsLiked = liked[comment.ID]
	}
	return result, nil
}

func (r *CommentRepo) FindVisibleByID(id int64) (*model.Comment, error) {
	row, err := selectRow[commentRow](
		context.Background(),
		DB,
		`SELECT c.id, c.post_id, c.user_id, c.parent_id, c.reply_to_uid,
		        c.content, c.like_count, c.is_deleted, c.created_at
		 FROM comments AS c
		 JOIN posts AS p ON p.id = c.post_id
		 WHERE c.id = $1
		   AND c.is_deleted = 0
		   AND p.is_deleted = 0
		   AND p.status = $2`,
		id,
		model.StatusApproved,
	)
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if row == nil {
		return nil, nil
	}
	return row.model(), nil
}

// FindVisibleTopLevelForPost validates the parent boundary before a reply is
// inserted. A reply may only point to a visible top-level comment on the same
// post; this keeps the comment tree and its denormalized counter consistent.
func (r *CommentRepo) FindVisibleTopLevelForPost(ctx context.Context, postID, commentID int64) (*model.Comment, error) {
	row, err := selectRow[commentRow](
		ctx,
		DB,
		`SELECT c.id, c.post_id, c.user_id, c.parent_id, c.reply_to_uid,
		        c.content, c.like_count, c.is_deleted, c.created_at
		 FROM comments AS c
		 JOIN posts AS p ON p.id = c.post_id
		 WHERE c.id = $1
		   AND c.post_id = $2
		   AND c.parent_id IS NULL
		   AND c.is_deleted = 0
		   AND p.is_deleted = 0
		   AND p.status = $3`,
		commentID,
		postID,
		model.StatusApproved,
	)
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if row == nil {
		return nil, nil
	}
	return row.model(), nil
}

func (r *CommentRepo) fillLikeState(comments []model.Comment, currentUserID int64) {
	if currentUserID <= 0 || len(comments) == 0 {
		return
	}

	ids := make([]int64, 0, len(comments))
	var collectIDs func(*model.Comment)
	collectIDs = func(comment *model.Comment) {
		if comment == nil {
			return
		}
		ids = append(ids, comment.ID)
		for _, child := range comment.Children {
			collectIDs(child)
		}
	}
	for index := range comments {
		collectIDs(&comments[index])
	}

	likeRepo := r.likeRepo
	if likeRepo == nil {
		likeRepo = NewCommentLikeRepo()
	}
	liked := likeRepo.GetUserLikedCommentIDs(currentUserID, ids)
	var applyLikeState func(*model.Comment)
	applyLikeState = func(comment *model.Comment) {
		if comment == nil {
			return
		}
		comment.IsLiked = liked[comment.ID]
		for _, child := range comment.Children {
			applyLikeState(child)
		}
	}
	for index := range comments {
		applyLikeState(&comments[index])
	}
}

func enrichCommentUsers(ctx context.Context, comments []*model.Comment) error {
	if len(comments) == 0 {
		return nil
	}
	userIDs := make([]int64, 0, len(comments)*2)
	seen := make(map[int64]struct{}, len(comments)*2)
	for _, comment := range comments {
		if comment == nil {
			continue
		}
		if _, exists := seen[comment.UserID]; !exists {
			seen[comment.UserID] = struct{}{}
			userIDs = append(userIDs, comment.UserID)
		}
		if comment.ReplyToUID != nil {
			if _, exists := seen[*comment.ReplyToUID]; !exists {
				seen[*comment.ReplyToUID] = struct{}{}
				userIDs = append(userIDs, *comment.ReplyToUID)
			}
		}
	}
	users, err := loadUsers(ctx, DB, userIDs)
	if err != nil {
		return err
	}
	for _, comment := range comments {
		if comment == nil {
			continue
		}
		comment.User = users[comment.UserID]
		if comment.ReplyToUID != nil {
			comment.ReplyTo = users[*comment.ReplyToUID]
		}
	}
	return nil
}

func (r *CommentRepo) SoftDelete(id, userID int64) error {
	ctx := context.Background()
	return pgx.BeginFunc(ctx, DB, func(tx pgx.Tx) error {
		comment, err := selectRow[commentDeleteRow](
			ctx,
			tx,
			`SELECT post_id, user_id
			 FROM comments
			 WHERE id = $1
			 FOR UPDATE`,
			id,
		)
		if err != nil {
			return err
		}
		if comment == nil || comment.UserID != userID {
			return ErrNotFound
		}

		postRows, err := selectRows[commentPostRow](
			ctx,
			tx,
			`WITH RECURSIVE descendants AS (
			     SELECT c.id, c.post_id, ARRAY[c.id] AS visited
			     FROM comments AS c
			     WHERE c.parent_id = $1
			     UNION ALL
			     SELECT c.id, c.post_id, d.visited || c.id
			     FROM comments AS c
			     JOIN descendants AS d ON c.parent_id = d.id
			     WHERE NOT c.id = ANY(d.visited)
			 )
			 SELECT DISTINCT post_id
			 FROM (
			     SELECT $2::bigint AS post_id
			     UNION ALL
			     SELECT post_id FROM descendants
			 ) AS affected`,
			id,
			comment.PostID,
		)
		if err != nil {
			return err
		}
		affectedPostIDs := make([]int64, 0, len(postRows))
		for _, row := range postRows {
			affectedPostIDs = append(affectedPostIDs, row.PostID)
		}

		tag, err := tx.Exec(
			ctx,
			`UPDATE comments
			 SET is_deleted = 1
			 WHERE id = $1 AND user_id = $2`,
			id,
			userID,
		)
		if err := requireAffected(tag, err); err != nil {
			return err
		}

		_, err = tx.Exec(
			ctx,
			`WITH RECURSIVE descendants AS (
			     SELECT c.id, ARRAY[c.id] AS visited
			     FROM comments AS c
			     WHERE c.parent_id = $1
			     UNION ALL
			     SELECT c.id, d.visited || c.id
			     FROM comments AS c
			     JOIN descendants AS d ON c.parent_id = d.id
			     WHERE NOT c.id = ANY(d.visited)
			 )
			 UPDATE comments AS c
			 SET is_deleted = 1
			 WHERE c.id IN (SELECT id FROM descendants)`,
			id,
		)
		if err != nil {
			return err
		}

		tag, err = tx.Exec(
			ctx,
			`UPDATE posts
			 SET comment_count = (
			     SELECT COUNT(*)
			     FROM comments AS c
			     WHERE c.post_id = posts.id AND c.is_deleted = 0
			 )
			 WHERE id = ANY($1)`,
			affectedPostIDs,
		)
		return requireAffected(tag, err)
	})
}
