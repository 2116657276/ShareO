package repository

import (
	"context"

	"github.com/zhoujianlin/ShareO/internal/model"
)

type FavoriteRepo struct{}

func NewFavoriteRepo() *FavoriteRepo { return &FavoriteRepo{} }

type favoriteCountRow struct {
	Count int64 `db:"count"`
}

type favoritePostIDRow struct {
	PostID int64 `db:"post_id"`
}

type favoriteExistsRow struct {
	Exists bool `db:"exists"`
}

func (r *FavoriteRepo) Ensure(ctx context.Context, userID, postID int64) error {
	_, err := DB.Exec(ctx, `
		INSERT INTO favorites (user_id, post_id, created_at)
		VALUES ($1, $2, now())
		ON CONFLICT (user_id, post_id) DO NOTHING`, userID, postID)
	return err
}

func (r *FavoriteRepo) Remove(ctx context.Context, userID, postID int64) error {
	_, err := DB.Exec(ctx, `
		DELETE FROM favorites WHERE user_id = $1 AND post_id = $2`, userID, postID)
	return err
}

func (r *FavoriteRepo) IsFavorited(ctx context.Context, userID, postID int64) bool {
	if userID <= 0 || postID <= 0 {
		return false
	}
	row, err := selectRow[favoriteExistsRow](ctx, DB, `
		SELECT EXISTS (
			SELECT 1 FROM favorites WHERE user_id = $1 AND post_id = $2
		) AS exists`, userID, postID)
	return err == nil && row.Exists
}

func (r *FavoriteRepo) ListVisible(ctx context.Context, userID int64, page, pageSize int) ([]model.Post, int64, error) {
	count, err := selectRow[favoriteCountRow](ctx, DB, `
		SELECT count(*)::bigint AS count
		FROM favorites AS f
		JOIN posts AS p ON p.id = f.post_id
		WHERE f.user_id = $1 AND p.is_deleted = 0 AND p.status = $2`,
		userID, model.StatusApproved)
	if err != nil {
		return nil, 0, err
	}

	rows, err := selectRows[favoritePostIDRow](ctx, DB, `
		SELECT f.post_id
		FROM favorites AS f
		JOIN posts AS p ON p.id = f.post_id
		WHERE f.user_id = $1 AND p.is_deleted = 0 AND p.status = $2
		ORDER BY f.created_at DESC, f.id DESC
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
