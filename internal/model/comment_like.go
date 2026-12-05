package model

import "time"

// CommentLike records one user's like on one comment.
// The unique user/comment pair is enforced by the database migration.
type CommentLike struct {
	ID        int64     `json:"id"`
	UserID    int64     `json:"user_id"`
	CommentID int64     `json:"comment_id"`
	CreatedAt time.Time `json:"created_at"`
}
