package model

import "time"

const ShareOBotUsername = "shareo_bot"

type User struct {
	ID             int64      `json:"id"`
	Username       string     `json:"username"`
	PasswordHash   string     `json:"-"`
	Email          string     `json:"email"`
	AvatarURL      string     `json:"avatar_url"`
	Bio            string     `json:"bio"`
	Role           string     `json:"role"`
	Status         int8       `json:"status"`
	IsBot          int8       `json:"is_bot"`
	SessionVersion int64      `json:"-"`
	CreatedAt      time.Time  `json:"created_at"`
	UpdatedAt      time.Time  `json:"updated_at"`
	FollowedAt     *time.Time `json:"followed_at,omitempty"`

	// Associations
	Posts    []Post    `json:"posts,omitempty"`
	Comments []Comment `json:"-"`
}
