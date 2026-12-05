package model

import "time"

// Notification types
const (
	NotifTypeLike    = "like"
	NotifTypeComment = "comment"
	NotifTypeFollow  = "follow"
	NotifTypeReview  = "review"
)

type Notification struct {
	ID        int64     `json:"id"`
	UserID    int64     `json:"user_id"`
	Type      string    `json:"type"`
	ActorID   int64     `json:"actor_id"`
	TargetID  int64     `json:"target_id"`
	IsRead    int8      `json:"is_read"`
	CreatedAt time.Time `json:"created_at"`

	Actor *User `json:"actor,omitempty"`
}
