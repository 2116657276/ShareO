package repository

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/zhoujianlin/ShareO/internal/model"
	"github.com/zhoujianlin/ShareO/internal/repository/sqlcgen"
)

type ChatRepo struct {
	db *pgxpool.Pool
}

var ErrInvalidBotConversation = errors.New("invalid bot conversation")
var ErrBotTaskCapacity = errors.New("bot task capacity exceeded")

const maxPendingBotTasksPerUser = 20

func NewChatRepo(db *pgxpool.Pool) *ChatRepo { return &ChatRepo{db: db} }

func mediumCitationImageURL(value string) string {
	return strings.NewReplacer("/posts/original/", "/posts/medium/", "/posts/thumb/", "/posts/medium/").Replace(value)
}

func truncateCitationContent(value string) string {
	value = strings.Join(strings.Fields(value), " ")
	runes := []rune(value)
	if len(runes) > 120 {
		return string(runes[:120]) + "…"
	}
	return value
}

func validChunkID(postID int64, chunkID string) bool {
	prefix := strconv.FormatInt(postID, 10) + ":"
	if !strings.HasPrefix(chunkID, prefix) {
		return false
	}
	suffix := strings.TrimPrefix(chunkID, prefix)
	chunkNo, err := strconv.ParseInt(suffix, 10, 32)
	return err == nil && chunkNo >= 0 && strconv.FormatInt(chunkNo, 10) == suffix
}

func dmKey(a, b int64) string {
	if a < b {
		return fmt.Sprintf("%d:%d", a, b)
	}
	return fmt.Sprintf("%d:%d", b, a)
}

func (r *ChatRepo) ValidateActiveUsers(ctx context.Context, userIDs []int64) error {
	if len(userIDs) == 0 {
		return nil
	}
	var count int64
	if err := r.db.QueryRow(ctx, "SELECT count(*) FROM users WHERE id = ANY($1::bigint[]) AND status = 1", userIDs).Scan(&count); err != nil {
		return err
	}
	if count != int64(len(userIDs)) {
		return ErrNotFound
	}
	return nil
}

func (r *ChatRepo) EnsureDM(ctx context.Context, user1ID, user2ID int64) (*model.Conversation, error) {
	key := dmKey(user1ID, user2ID)
	var conversation *model.Conversation
	err := pgx.BeginFunc(ctx, r.db, func(tx pgx.Tx) error {
		// The conflicting insert waits for the winning transaction before the read.
		if _, err := tx.Exec(ctx, "INSERT INTO conversations (dm_key) VALUES ($1) ON CONFLICT (dm_key) DO NOTHING", key); err != nil {
			return err
		}
		var err error
		conversation, err = selectRow[model.Conversation](ctx, tx, "SELECT * FROM conversations WHERE dm_key = $1", key)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `
            INSERT INTO conversation_members (conversation_id, user_id) VALUES ($1, $2), ($1, $3)
            ON CONFLICT (conversation_id, user_id) DO NOTHING`, conversation.ID, user1ID, user2ID)
		return err
	})
	return conversation, err
}

func (r *ChatRepo) GetConversation(ctx context.Context, convID int64) (*model.Conversation, error) {
	return selectRow[model.Conversation](ctx, r.db, "SELECT * FROM conversations WHERE id = $1", convID)
}

const maxListedConversations = 200

func (r *ChatRepo) ListConversations(ctx context.Context, userID int64) ([]model.Conversation, error) {
	return selectRows[model.Conversation](ctx, r.db, `
        SELECT c.* FROM conversations AS c
        JOIN conversation_members AS cm ON cm.conversation_id = c.id
        WHERE cm.user_id = $1 ORDER BY c.updated_at DESC, c.id DESC LIMIT $2`, userID, maxListedConversations)
}

type ConversationPreview struct {
	Conversation model.Conversation
	LastMessage  *model.Message
	Members      []model.ConversationMember
	UnreadCount  int64
}

func (r *ChatRepo) ListConversationPreviews(ctx context.Context, userID int64) ([]ConversationPreview, error) {
	conversations, err := r.ListConversations(ctx, userID)
	if err != nil || len(conversations) == 0 {
		return []ConversationPreview{}, err
	}
	ids := make([]int64, 0, len(conversations))
	for _, conversation := range conversations {
		ids = append(ids, conversation.ID)
	}
	members, err := conversationMembers(ctx, r.db, ids)
	if err != nil {
		return nil, err
	}
	membersByConversation := make(map[int64][]model.ConversationMember, len(ids))
	for _, member := range members {
		membersByConversation[member.ConversationID] = append(membersByConversation[member.ConversationID], member)
	}

	rows, err := r.db.Query(ctx, `
        SELECT latest.id, latest.conversation_id, latest.sender_id, latest.content, latest.meta, latest.created_at,
            sender.id, sender.username, sender.password_hash, sender.email, sender.avatar_url, sender.bio,
            sender.role, sender.status, sender.is_bot, sender.session_version, sender.created_at, sender.updated_at
        FROM conversations AS c
        JOIN LATERAL (
            SELECT m.* FROM messages AS m WHERE m.conversation_id = c.id ORDER BY m.id DESC LIMIT 1
        ) AS latest ON true
        JOIN users AS sender ON sender.id = latest.sender_id
        WHERE c.id = ANY($1::bigint[])`, ids)
	if err != nil {
		return nil, err
	}
	lastMessages, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (model.Message, error) {
		var message model.Message
		sender := new(model.User)
		message.Sender = sender
		err := row.Scan(&message.ID, &message.ConversationID, &message.SenderID, &message.Content, &message.Meta, &message.CreatedAt,
			&sender.ID, &sender.Username, &sender.PasswordHash, &sender.Email, &sender.AvatarURL, &sender.Bio,
			&sender.Role, &sender.Status, &sender.IsBot, &sender.SessionVersion, &sender.CreatedAt, &sender.UpdatedAt)
		return message, err
	})
	if err != nil {
		return nil, err
	}
	lastByConversation := make(map[int64]*model.Message, len(lastMessages))
	for i := range lastMessages {
		lastByConversation[lastMessages[i].ConversationID] = &lastMessages[i]
	}

	type unreadRow struct {
		ConversationID int64
		Count          int64
	}
	unreadRows, err := selectRows[unreadRow](ctx, r.db, `
        SELECT m.conversation_id, count(*) AS count FROM messages AS m
        JOIN conversation_members AS cm ON cm.conversation_id = m.conversation_id
        WHERE cm.user_id = $1 AND m.id > cm.last_read_message_id AND m.sender_id <> $1
            AND m.conversation_id = ANY($2::bigint[]) GROUP BY m.conversation_id`, userID, ids)
	if err != nil {
		return nil, err
	}
	unreadByConversation := make(map[int64]int64, len(unreadRows))
	for _, row := range unreadRows {
		unreadByConversation[row.ConversationID] = row.Count
	}
	result := make([]ConversationPreview, 0, len(conversations))
	for _, conversation := range conversations {
		result = append(result, ConversationPreview{
			Conversation: conversation,
			LastMessage:  lastByConversation[conversation.ID],
			Members:      membersByConversation[conversation.ID],
			UnreadCount:  unreadByConversation[conversation.ID],
		})
	}
	return result, nil
}

func (r *ChatRepo) GetFollowedAt(ctx context.Context, followerID int64, followeeIDs []int64) (map[int64]time.Time, error) {
	return followedAt(ctx, r.db, followerID, followeeIDs)
}

func (r *ChatRepo) IsMember(ctx context.Context, convID, userID int64) (bool, error) {
	var member bool
	err := r.db.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM conversation_members WHERE conversation_id = $1 AND user_id = $2)", convID, userID).Scan(&member)
	return member, err
}

func (r *ChatRepo) GetMembers(ctx context.Context, convID int64) ([]model.ConversationMember, error) {
	return conversationMembers(ctx, r.db, []int64{convID})
}

func conversationMembers(ctx context.Context, db sqlcgen.DBTX, conversationIDs []int64) ([]model.ConversationMember, error) {
	members, err := selectRows[model.ConversationMember](ctx, db, `
        SELECT * FROM conversation_members WHERE conversation_id = ANY($1::bigint[])`, conversationIDs)
	if err != nil || len(members) == 0 {
		return members, err
	}
	ids := make([]int64, 0, len(members))
	for _, member := range members {
		ids = append(ids, member.UserID)
	}
	users, err := loadUsers(ctx, db, ids)
	if err != nil {
		return nil, err
	}
	for i := range members {
		members[i].User = users[members[i].UserID]
	}
	return members, nil
}

func (r *ChatRepo) CreateMessage(ctx context.Context, msg *model.Message) error {
	return r.CreateMessageWithBotTask(ctx, msg, false)
}

// CreateMessageWithBotTask commits the message, read marker, and optional outbox row together.
func (r *ChatRepo) CreateMessageWithBotTask(ctx context.Context, msg *model.Message, enqueueBotTask bool) error {
	return pgx.BeginFunc(ctx, r.db, func(tx pgx.Tx) error {
		queries := sqlcgen.New(r.db).WithTx(tx)
		if enqueueBotTask {
			if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", msg.SenderID); err != nil {
				return err
			}
			pending, err := queries.CountPendingBotTasks(ctx, msg.SenderID)
			if err != nil {
				return err
			}
			if pending >= maxPendingBotTasksPerUser {
				return ErrBotTaskCapacity
			}
		}
		if err := insertMessage(ctx, tx, queries, msg); err != nil {
			return err
		}
		if enqueueBotTask {
			return queries.EnqueueBotTask(ctx, sqlcgen.EnqueueBotTaskParams{
				ConversationID: msg.ConversationID, MessageID: msg.ID,
			})
		}
		return nil
	})
}

func insertMessage(ctx context.Context, tx pgx.Tx, queries *sqlcgen.Queries, msg *model.Message) error {
	if err := tx.QueryRow(ctx, `
        INSERT INTO messages (conversation_id, sender_id, content, meta)
        VALUES ($1, $2, $3, $4::jsonb) RETURNING id, created_at`,
		msg.ConversationID, msg.SenderID, msg.Content, msg.Meta,
	).Scan(&msg.ID, &msg.CreatedAt); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, "UPDATE conversations SET updated_at = CURRENT_TIMESTAMP WHERE id = $1", msg.ConversationID); err != nil {
		return err
	}
	updated, err := queries.AdvanceReadMarker(ctx, sqlcgen.AdvanceReadMarkerParams{
		MessageID: msg.ID, ConversationID: msg.ConversationID, UserID: msg.SenderID,
	})
	if err == nil && updated == 0 {
		return ErrNotFound
	}
	return err
}

// CountPendingBotTasks includes published work until the callback creates a reply.
func (r *ChatRepo) CountPendingBotTasks(ctx context.Context, userID int64) (int64, error) {
	return sqlcgen.New(r.db).CountPendingBotTasks(ctx, userID)
}

func (r *ChatRepo) ListPendingBotTasks(ctx context.Context, limit int) ([]model.BotTaskOutbox, error) {
	if r.db == nil {
		return nil, nil
	}
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	return selectRows[model.BotTaskOutbox](ctx, r.db, `
        SELECT * FROM bot_task_outbox WHERE status = 'pending' AND next_attempt_at <= $1
        ORDER BY next_attempt_at, id LIMIT $2`, time.Now(), limit)
}

func (r *ChatRepo) MarkBotTaskPublished(ctx context.Context, taskID int64) error {
	if r.db == nil {
		return nil
	}
	_, err := r.db.Exec(ctx, "UPDATE bot_task_outbox SET status = 'published', published_at = $2 WHERE id = $1 AND status = 'pending'", taskID, time.Now())
	return err
}

func (r *ChatRepo) MarkBotTaskFailed(ctx context.Context, taskID int64, publishErr string) error {
	if r.db == nil {
		return nil
	}
	task, err := selectRow[model.BotTaskOutbox](ctx, r.db, "SELECT * FROM bot_task_outbox WHERE id = $1", taskID)
	if err != nil || task.Status != "pending" {
		return err
	}
	attempts := task.Attempts + 1
	backoff := time.Second * time.Duration(1<<min(attempts, 8))
	if len(publishErr) > 500 {
		// Keep the VARCHAR limit while leaving valid UTF-8 intact.
		publishErr = strings.ToValidUTF8(publishErr[:500], "")
	}
	_, err = r.db.Exec(ctx, `
        UPDATE bot_task_outbox SET attempts = $2, next_attempt_at = $3, last_error = $4
        WHERE id = $1 AND status = 'pending'`, taskID, attempts, time.Now().Add(backoff), publishErr)
	return err
}

func (r *ChatRepo) GetMessageByID(ctx context.Context, messageID int64) (*model.Message, error) {
	messages, err := messagesWithSender(ctx, r.db, "SELECT * FROM messages WHERE id = $1", messageID)
	if err != nil || len(messages) == 0 {
		return nil, err
	}
	return &messages[0], nil
}

func (r *ChatRepo) VisiblePostIDs(ctx context.Context, postIDs []int64) (map[int64]struct{}, error) {
	visible := make(map[int64]struct{})
	if len(postIDs) == 0 {
		return visible, nil
	}
	ids, err := sqlcgen.New(r.db).VisiblePostIDs(ctx, postIDs)
	for _, id := range ids {
		visible[id] = struct{}{}
	}
	return visible, err
}

func (r *ChatRepo) VisiblePostPreviews(ctx context.Context, postIDs []int64) (map[int64]model.CitationPreview, error) {
	previews := make(map[int64]model.CitationPreview)
	posts, err := approvedPostsByID(ctx, r.db, postIDs)
	if err != nil {
		return nil, err
	}
	for _, post := range posts {
		preview := model.CitationPreview{Content: truncateCitationContent(post.Content)}
		if post.User != nil {
			preview.Author = model.CitationAuthor{
				ID: post.User.ID, Username: post.User.Username, AvatarURL: post.User.AvatarURL,
			}
		}
		if len(post.Images) > 0 {
			preview.ImageURL = mediumCitationImageURL(post.Images[0].ImageURL)
		}
		previews[post.ID] = preview
	}
	return previews, nil
}

func filterBotCitations(ctx context.Context, queries *sqlcgen.Queries, citations []model.BotCitation) ([]model.BotCitation, error) {
	postIDs := make([]int64, 0, len(citations))
	for _, citation := range citations {
		if citation.PostID > 0 {
			postIDs = append(postIDs, citation.PostID)
		}
	}
	visible := make(map[int64]struct{})
	if len(postIDs) > 0 {
		ids, err := queries.LockVisiblePostIDs(ctx, postIDs)
		if err != nil {
			return nil, err
		}
		for _, id := range ids {
			visible[id] = struct{}{}
		}
	}
	filtered := make([]model.BotCitation, 0, len(citations))
	seen := make(map[string]struct{})
	for _, citation := range citations {
		if _, ok := visible[citation.PostID]; !ok || !validChunkID(citation.PostID, citation.ChunkID) {
			continue
		}
		if _, duplicate := seen[citation.ChunkID]; duplicate {
			continue
		}
		seen[citation.ChunkID] = struct{}{}
		filtered = append(filtered, model.BotCitation{PostID: citation.PostID, ChunkID: citation.ChunkID})
	}
	return filtered, nil
}

func (r *ChatRepo) CreateBotReply(ctx context.Context, sourceMessageID, conversationID int64, content string, citations []model.BotCitation) (*model.Message, bool, error) {
	return r.CreateBotReplyWithMeta(ctx, sourceMessageID, conversationID, content, citations, model.BotReplyMeta{Mode: model.AIModeRAG})
}

func (r *ChatRepo) CreateBotReplyWithMeta(ctx context.Context, sourceMessageID, conversationID int64, content string, citations []model.BotCitation, replyMeta model.BotReplyMeta) (*model.Message, bool, error) {
	var result *model.Message
	created := false
	err := pgx.BeginFunc(ctx, r.db, func(tx pgx.Tx) error {
		source, err := selectRow[model.Message](ctx, tx, "SELECT * FROM messages WHERE id = $1 FOR UPDATE", sourceMessageID)
		if err != nil {
			return err
		}
		if source.ConversationID != conversationID {
			return ErrInvalidBotConversation
		}
		members, err := conversationMembers(ctx, tx, []int64{conversationID})
		if err != nil {
			return err
		}
		bot := botConversationUser(members, source.SenderID)
		if bot == nil {
			return ErrInvalidBotConversation
		}
		queries := sqlcgen.New(r.db).WithTx(tx)
		existingID, err := queries.GetBotReplyID(ctx, sourceMessageID)
		if err == nil {
			messages, err := messagesWithSender(ctx, tx, "SELECT * FROM messages WHERE id = $1", existingID)
			if err == nil && len(messages) > 0 {
				result = &messages[0]
			} else if err == nil {
				err = ErrNotFound
			}
			return err
		}
		if !errors.Is(err, ErrNotFound) {
			return err
		}
		filtered, err := filterBotCitations(ctx, queries, citations)
		if err != nil {
			return err
		}
		rawMeta, err := json.Marshal(model.MessageMeta{
			SourceMessageID: sourceMessageID, Citations: filtered, Mode: replyMeta.Mode, AgentTrace: replyMeta.Trace,
		})
		if err != nil {
			return err
		}
		meta := string(rawMeta)
		message := &model.Message{ConversationID: conversationID, SenderID: bot.ID, Content: content, Meta: &meta, Sender: bot}
		if err := insertMessage(ctx, tx, queries, message); err != nil {
			if errors.Is(err, ErrNotFound) {
				return ErrInvalidBotConversation
			}
			return err
		}
		if err := queries.LinkBotReply(ctx, sqlcgen.LinkBotReplyParams{SourceMessageID: sourceMessageID, ReplyMessageID: message.ID}); err != nil {
			return err
		}
		result, created = message, true
		return nil
	})
	return result, created, err
}

func botConversationUser(members []model.ConversationMember, sourceID int64) *model.User {
	if len(members) != 2 {
		return nil
	}
	var bot *model.User
	activeSender := false
	for _, member := range members {
		if member.User == nil || member.User.Status != model.UserStatusActive {
			return nil
		}
		if member.User.IsBot != 0 && member.User.Username == model.ShareOBotUsername {
			if bot != nil {
				return nil
			}
			bot = member.User
		} else if member.UserID == sourceID && member.User.IsBot == 0 {
			activeSender = true
		}
	}
	if !activeSender {
		return nil
	}
	return bot
}

func messagesWithSender(ctx context.Context, db sqlcgen.DBTX, statement string, args ...any) ([]model.Message, error) {
	messages, err := selectRows[model.Message](ctx, db, statement, args...)
	if err != nil || len(messages) == 0 {
		return messages, err
	}
	ids := make([]int64, 0, len(messages))
	for _, message := range messages {
		ids = append(ids, message.SenderID)
	}
	senders, err := loadUsers(ctx, db, ids)
	if err != nil {
		return nil, err
	}
	for i := range messages {
		messages[i].Sender = senders[messages[i].SenderID]
	}
	return messages, nil
}

func (r *ChatRepo) GetMessages(ctx context.Context, convID, beforeID, afterID int64, limit int) ([]model.Message, error) {
	if limit <= 0 || limit > 100 {
		limit = 30
	}
	if afterID > 0 {
		return messagesWithSender(ctx, r.db, `
            SELECT * FROM messages WHERE conversation_id = $1 AND id > $2 ORDER BY id ASC LIMIT $3`, convID, afterID, limit)
	}
	if beforeID > 0 {
		return messagesWithSender(ctx, r.db, `
            SELECT * FROM messages WHERE conversation_id = $1 AND id < $2 ORDER BY id DESC LIMIT $3`, convID, beforeID, limit)
	}
	return r.GetRecentMessages(ctx, convID, limit)
}

func (r *ChatRepo) GetLastMessage(ctx context.Context, convID int64) (*model.Message, error) {
	messages, err := r.GetRecentMessages(ctx, convID, 1)
	if err != nil || len(messages) == 0 {
		return nil, err
	}
	return &messages[0], nil
}

func (r *ChatRepo) GetRecentMessages(ctx context.Context, convID int64, n int) ([]model.Message, error) {
	var limit *int
	if n >= 0 {
		limit = &n
	}
	return messagesWithSender(ctx, r.db, "SELECT * FROM messages WHERE conversation_id = $1 ORDER BY id DESC LIMIT $2", convID, limit)
}

func (r *ChatRepo) UpdateReadMarker(ctx context.Context, convID, userID, messageID int64) error {
	return pgx.BeginFunc(ctx, r.db, func(tx pgx.Tx) error {
		var membershipID int64
		if err := tx.QueryRow(ctx, `
            SELECT id FROM conversation_members WHERE conversation_id = $1 AND user_id = $2 FOR UPDATE`, convID, userID).Scan(&membershipID); err != nil {
			return err
		}
		var existing int64
		if err := tx.QueryRow(ctx, "SELECT id FROM messages WHERE id = $1 AND conversation_id = $2", messageID, convID).Scan(&existing); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, "UPDATE conversation_members SET last_read_message_id = GREATEST(last_read_message_id, $2) WHERE id = $1",
			membershipID, messageID)
		return err
	})
}

func (r *ChatRepo) GetUnreadCount(ctx context.Context, userID int64) (int64, error) {
	var count int64
	err := r.db.QueryRow(ctx, `
        SELECT count(*) FROM messages AS m JOIN conversation_members AS cm ON cm.conversation_id = m.conversation_id
        WHERE cm.user_id = $1 AND m.id > cm.last_read_message_id AND m.sender_id <> $1`, userID).Scan(&count)
	return count, err
}

func (r *ChatRepo) GetConversationUnreadCount(ctx context.Context, convID, userID int64) (int64, error) {
	var count int64
	err := r.db.QueryRow(ctx, `
        SELECT count(*) FROM messages AS m JOIN conversation_members AS cm ON cm.conversation_id = m.conversation_id
        WHERE cm.conversation_id = $1 AND cm.user_id = $2 AND m.id > cm.last_read_message_id AND m.sender_id <> $2`, convID, userID).Scan(&count)
	return count, err
}

func (r *ChatRepo) SearchActiveUsers(ctx context.Context, query string, excludeUserID int64, limit int) ([]model.User, error) {
	pattern := "%" + strings.NewReplacer("\\", "\\\\", "%", "\\%", "_", "\\_").Replace(query) + "%"
	return selectRows[model.User](ctx, r.db, `
        SELECT id, username, avatar_url, is_bot FROM users
        WHERE status = 1 AND id <> $1 AND username LIKE $2 ESCAPE '\'
        ORDER BY username LIMIT $3`, excludeUserID, pattern, limit)
}
