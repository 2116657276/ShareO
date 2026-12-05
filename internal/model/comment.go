package model

import "time"

type Comment struct {
	ID         int64     `json:"id"`
	PostID     int64     `json:"post_id"`
	UserID     int64     `json:"user_id"`
	ParentID   *int64    `json:"parent_id"`
	ReplyToUID *int64    `json:"reply_to_uid"`
	Content    string    `json:"content"`
	LikeCount  int       `json:"like_count"`
	IsDeleted  int8      `json:"is_deleted"`
	CreatedAt  time.Time `json:"created_at"`

	// Associations
	User     *User      `json:"user,omitempty"`
	ReplyTo  *User      `json:"reply_to,omitempty"`
	Children []*Comment `json:"children,omitempty"`
	IsLiked  bool       `json:"is_liked"`
}
