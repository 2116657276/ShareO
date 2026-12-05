package model

import "time"

type Post struct {
	ID            int64      `json:"id"`
	UserID        int64      `json:"user_id"`
	Content       string     `json:"content"`
	CoverImage    string     `json:"cover_image"`
	ViewCount     int        `json:"view_count"`
	LikeCount     int        `json:"like_count"`
	CommentCount  int        `json:"comment_count"`
	Status        string     `json:"status"`
	ReviewComment string     `json:"review_comment"`
	ReviewedBy    *int64     `json:"reviewed_by"`
	ReviewedAt    *time.Time `json:"reviewed_at"`
	IsDeleted     int8       `json:"is_deleted"`
	CreatedAt     time.Time  `json:"created_at"`
	UpdatedAt     time.Time  `json:"updated_at"`

	User            *User       `json:"user,omitempty"`
	Images          []PostImage `json:"images,omitempty"`
	Reviewer        *User       `json:"reviewer,omitempty"`
	FeaturedComment *Comment    `json:"featured_comment,omitempty"`
	IsLiked         bool        `json:"is_liked"`
	IsFavorited     bool        `json:"is_favorited"`
}
