package model

import "time"

// Conversation represents a private direct-message chat.
type Conversation struct {
	ID            int64     `json:"id"`
	DmKey         string    `json:"dm_key"`
	LastMessageID *int64    `json:"-"`
	CreatedAt     time.Time `json:"created_at"`
	UpdatedAt     time.Time `json:"updated_at"`

	// Non-persisted: populated by service layer for API responses
	Title       string               `json:"title"`
	LastMessage *Message             `json:"last_message,omitempty"`
	Members     []ConversationMember `json:"members,omitempty"`
	UnreadCount int64                `json:"unread_count"`
}

// ConversationMember links one of the two users to a private conversation.
type ConversationMember struct {
	ID                int64     `json:"id"`
	ConversationID    int64     `json:"conversation_id"`
	UserID            int64     `json:"user_id"`
	LastReadMessageID int64     `json:"last_read_message_id"`
	UnreadCount       int       `json:"-"`
	JoinedAt          time.Time `json:"joined_at"`

	// Association
	User *User `json:"user,omitempty"`
}

// Message represents a chat message.
type Message struct {
	ID             int64     `json:"id"`
	ConversationID int64     `json:"conversation_id"`
	SenderID       int64     `json:"sender_id"`
	Content        string    `json:"content"`
	Meta           *string   `json:"meta,omitempty"`
	CreatedAt      time.Time `json:"created_at"`

	// Association
	Sender *User `json:"sender,omitempty"`
}

type BotReply struct {
	ID              int64     `json:"id"`
	SourceMessageID int64     `json:"source_message_id"`
	ReplyMessageID  int64     `json:"reply_message_id"`
	CreatedAt       time.Time `json:"created_at"`
}

// BotTaskOutbox stores a bot task beside the user message. Redis is only the
// delivery mechanism; a pending row is the durable source for replay after a
// publish failure or process restart.
type BotTaskOutbox struct {
	ID             int64      `json:"id"`
	ConversationID int64      `json:"conversation_id"`
	MessageID      int64      `json:"message_id"`
	SenderID       int64      `json:"sender_id,omitempty"`
	Status         string     `json:"status"`
	Attempts       int        `json:"attempts"`
	NextAttemptAt  time.Time  `json:"next_attempt_at"`
	LastError      string     `json:"last_error"`
	PublishedAt    *time.Time `json:"published_at,omitempty"`
	CompletedAt    *time.Time `json:"completed_at,omitempty"`
	TerminalReason string     `json:"terminal_reason,omitempty"`
	CreatedAt      time.Time  `json:"created_at"`
}

type BotCitation struct {
	PostID  int64            `json:"post_id"`
	ChunkID string           `json:"chunk_id"`
	Preview *CitationPreview `json:"preview,omitempty"`
}

// CitationPreview is attached to authenticated chat responses after the
// citation has passed the approved/non-deleted visibility check. It is not
// written by the AI service and is intentionally a small response DTO.
type CitationPreview struct {
	ImageURL string         `json:"image_url,omitempty"`
	Content  string         `json:"content,omitempty"`
	Author   CitationAuthor `json:"author,omitempty"`
}

type CitationAuthor struct {
	ID        int64  `json:"id"`
	Username  string `json:"username"`
	AvatarURL string `json:"avatar_url,omitempty"`
}

type AIMode string

const (
	AIModeRAG   AIMode = "rag"
	AIModeAgent AIMode = "agent"
)

type AgentTraceStep struct {
	Index       int    `json:"index"`
	Tool        string `json:"tool"`
	Status      string `json:"status"`
	ResultCount int    `json:"result_count"`
	DurationMS  int64  `json:"duration_ms"`
}

type AgentTrace struct {
	Version           string           `json:"version"`
	Status            string           `json:"status"`
	StopReason        string           `json:"stop_reason"`
	FailureCategory   string           `json:"failure_category,omitempty"`
	ProviderAttempts  int              `json:"provider_attempts"`
	ProviderRetries   int              `json:"provider_retries"`
	RejectedToolCalls int              `json:"rejected_tool_calls"`
	TotalDurationMS   int64            `json:"total_duration_ms"`
	Steps             []AgentTraceStep `json:"steps"`
}

type BotReplyMeta struct {
	Mode  AIMode      `json:"ai_mode,omitempty"`
	Trace *AgentTrace `json:"agent_trace,omitempty"`
}

type MessageMeta struct {
	SourceMessageID int64         `json:"source_message_id,omitempty"`
	Citations       []BotCitation `json:"citations,omitempty"`
	Mode            AIMode        `json:"ai_mode,omitempty"`
	AgentTrace      *AgentTrace   `json:"agent_trace,omitempty"`
}
