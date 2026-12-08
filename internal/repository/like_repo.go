package repository

import (
	"context"
	"log/slog"

	"github.com/jackc/pgx/v5"
	"github.com/zhoujianlin/ShareO/internal/model"
)

type LikeRepo struct{}

func NewLikeRepo() *LikeRepo { return &LikeRepo{} }

type likePostLockRow struct {
	ID int64 `db:"id"`
}

type likeStateRow struct {
	Liked bool `db:"liked"`
}

type likeCountRow struct {
	Count int64 `db:"count"`
}

type likePostIDRow struct {
	PostID int64 `db:"post_id"`
}

// Toggle returns true if liked, false if unliked.
// Locking the post row serializes toggles so the like row and like_count stay consistent.
func (r *LikeRepo) Toggle(userID, postID int64) (bool, error) {
	ctx := context.Background()
	var liked bool
	err := pgx.BeginFunc(ctx, DB, func(tx pgx.Tx) error {
		if _, err := selectRow[likePostLockRow](ctx, tx, `
			SELECT id FROM posts WHERE id = $1 FOR UPDATE`, postID); err != nil {
			return err
		}

		state, err := selectRow[likeStateRow](ctx, tx, `
			WITH removed AS (
				DELETE FROM likes
				WHERE user_id = $1 AND post_id = $2
				RETURNING 1
			),
			inserted AS (
				INSERT INTO likes (user_id, post_id, created_at)
				SELECT $1, $2, now()
				WHERE NOT EXISTS (SELECT 1 FROM removed)
				RETURNING 1
			)
			SELECT EXISTS (SELECT 1 FROM inserted) AS liked`,
			userID, postID)
		if err != nil {
			return err
		}

		delta := -1
		if state.Liked {
			delta = 1
		}
		if _, err := tx.Exec(ctx, `
			UPDATE posts
			SET like_count = GREATEST(0, like_count + $2)
			WHERE id = $1`, postID, delta); err != nil {
			return err
		}
		liked = state.Liked
		return nil
	})
	return liked, err
}

func (r *LikeRepo) CountTotal() int64 {
	row, err := selectRow[likeCountRow](context.Background(), DB, `
		SELECT count(*)::bigint AS count FROM likes`)
	if err != nil {
		slog.Warn("failed to count likes", "err", err)
		return 0
	}
	return row.Count
}

func (r *LikeRepo) IsLiked(userID, postID int64) bool {
	row, err := selectRow[likeStateRow](context.Background(), DB, `
		SELECT EXISTS (
			SELECT 1 FROM likes WHERE user_id = $1 AND post_id = $2
		) AS liked`, userID, postID)
	if err != nil {
		slog.Warn("failed to query like state", "user_id", userID, "post_id", postID, "err", err)
		return false
	}
	return row.Liked
}

func (r *LikeRepo) GetUserLikedPostIDs(userID int64, postIDs []int64) map[int64]bool {
	result := make(map[int64]bool)
	if len(postIDs) == 0 {
		return result
	}

	rows, err := selectRows[likePostIDRow](context.Background(), DB, `
		SELECT post_id
		FROM likes
		WHERE user_id = $1 AND post_id = ANY($2::bigint[])`, userID, postIDs)
	if err != nil {
		slog.Warn("failed to query user liked posts", "user_id", userID, "err", err)
		return result
	}
	for _, row := range rows {
		result[row.PostID] = true
	}
	return result
}

func (r *LikeRepo) GetUserLikedPosts(userID int64, page, pageSize int) ([]model.Post, int64, error) {
	ctx := context.Background()
	count, err := selectRow[likeCountRow](ctx, DB, `
		SELECT count(*)::bigint AS count
		FROM likes AS l
		JOIN posts AS p ON p.id = l.post_id
		WHERE l.user_id = $1 AND p.is_deleted = 0 AND p.status = $2`,
		userID, model.StatusApproved)
	if err != nil {
		return nil, 0, err
	}

	rows, err := selectRows[likePostIDRow](ctx, DB, `
		SELECT l.post_id
		FROM likes AS l
		JOIN posts AS p ON p.id = l.post_id
		WHERE l.user_id = $1 AND p.is_deleted = 0 AND p.status = $2
		ORDER BY l.created_at DESC
		OFFSET $3 LIMIT $4`,
		userID, model.StatusApproved, (page-1)*pageSize, pageSize)
	if err != nil {
		return nil, 0, err
	}
	if len(rows) == 0 {
		return []model.Post{}, count.Count, nil
	}

	postIDs := make([]int64, len(rows))
	for index, row := range rows {
		postIDs[index] = row.PostID
	}
	posts, err := approvedPostsByID(ctx, DB, postIDs)
	if err != nil {
		return nil, 0, err
	}
	if posts == nil {
		posts = []model.Post{}
	}
	return posts, count.Count, nil
}
