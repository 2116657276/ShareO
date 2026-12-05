package repository

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
)

// CommentLikeRepo owns the comment_like row and the denormalized comment counter
// in the same transaction, mirroring the existing post like repository.
type CommentLikeRepo struct{}

type commentLikeLookupRow struct {
	ID int64 `db:"id"`
}

type commentLikeCountRow struct {
	LikeCount int `db:"like_count"`
}

type likedCommentRow struct {
	CommentID int64 `db:"comment_id"`
}

func NewCommentLikeRepo() *CommentLikeRepo { return &CommentLikeRepo{} }

// Toggle returns the new like state and the authoritative counter value.
func (r *CommentLikeRepo) Toggle(userID, commentID int64) (bool, int, error) {
	var liked bool
	var likeCount int
	ctx := context.Background()
	err := pgx.BeginFunc(ctx, DB, func(tx pgx.Tx) error {
		comment, err := selectRow[commentLikeCountRow](
			ctx,
			tx,
			`SELECT like_count
			 FROM comments
			 WHERE id = $1 AND is_deleted = 0
			 FOR UPDATE`,
			commentID,
		)
		if err != nil {
			return err
		}
		if comment == nil {
			return ErrNotFound
		}

		existing, err := selectRow[commentLikeLookupRow](
			ctx,
			tx,
			`SELECT id
			 FROM comment_likes
			 WHERE user_id = $1 AND comment_id = $2
			 FOR UPDATE`,
			userID,
			commentID,
		)
		if errors.Is(err, ErrNotFound) {
			existing = nil
			err = nil
		}
		if err != nil {
			return err
		}
		if existing != nil {
			tag, err := tx.Exec(
				ctx,
				`DELETE FROM comment_likes WHERE user_id = $1 AND comment_id = $2`,
				userID,
				commentID,
			)
			if err := requireAffected(tag, err); err != nil {
				return err
			}
			liked = false
		} else {
			_, err = tx.Exec(
				ctx,
				`INSERT INTO comment_likes (user_id, comment_id) VALUES ($1, $2)`,
				userID,
				commentID,
			)
			if err != nil {
				return err
			}
			liked = true
		}

		tag, err := tx.Exec(
			ctx,
			`UPDATE comments
			 SET like_count = (
			     SELECT COUNT(*)
			     FROM comment_likes
			     WHERE comment_id = $1
			 )
			 WHERE id = $1`,
			commentID,
		)
		if err := requireAffected(tag, err); err != nil {
			return err
		}
		row, err := selectRow[commentLikeCountRow](
			ctx,
			tx,
			`SELECT like_count FROM comments WHERE id = $1`,
			commentID,
		)
		if err != nil {
			return err
		}
		if row == nil {
			return ErrNotFound
		}
		likeCount = row.LikeCount
		return nil
	})
	return liked, likeCount, err
}

func (r *CommentLikeRepo) GetUserLikedCommentIDs(userID int64, commentIDs []int64) map[int64]bool {
	result := make(map[int64]bool)
	if userID <= 0 || len(commentIDs) == 0 {
		return result
	}
	rows, err := selectRows[likedCommentRow](
		context.Background(),
		DB,
		`SELECT comment_id
		 FROM comment_likes
		 WHERE user_id = $1 AND comment_id = ANY($2)`,
		userID,
		commentIDs,
	)
	if err != nil {
		return result
	}
	for _, row := range rows {
		result[row.CommentID] = true
	}
	return result
}
