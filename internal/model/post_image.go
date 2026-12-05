package model

import "time"

type PostImage struct {
	ID        int64     `json:"id"`
	PostID    int64     `json:"post_id"`
	ImageURL  string    `json:"image_url"`
	SortOrder int       `json:"sort_order"`
	Width     int       `json:"width"`
	Height    int       `json:"height"`
	CreatedAt time.Time `json:"created_at"`
}
