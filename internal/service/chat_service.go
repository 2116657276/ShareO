package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/zhoujianlin/ShareO/internal/model"
	"github.com/zhoujianlin/ShareO/internal/repository"
)

const (
	MaxMessageLength          = 2000
	MaxPendingBotTasksPerUser = 20
	presenceTTL               = 60 * time.Second
)

var (
	ErrChatInvalid         = errors.New("chat invalid input")
	ErrChatForbidden       = errors.New("chat forbidden")
	ErrChatNotFound        = errors.New("chat not found")
	ErrChatConflict        = errors.New("chat conflict")
	ErrChatCapacity        = errors.New("chat capacity exceeded")
	ErrBotTaskOrderPending = errors.New("predecessor bot task still pending")
)

type botHistoryBeforeRepository interface {
	GetRecentMessagesBefore(ctx context.Context, convID, beforeMessageID int64, n int) ([]model.Message, error)
}

type botOutboxOrderingRepository interface {
	HasPendingEarlierBotTask(ctx context.Context, convID, messageID int64) (bool, error)
	MarkBotTaskDropped(ctx context.Context, messageID int64, reason string) error
}

type ChatRepository interface {
	ValidateActiveUsers(context.Context, []int64) error
	EnsureDM(context.Context, int64, int64) (*model.Conversation, error)
	GetConversation(context.Context, int64) (*model.Conversation, error)
	ListConversations(context.Context, int64) ([]model.Conversation, error)
	GetFollowedAt(context.Context, int64, []int64) (map[int64]time.Time, error)
	IsMember(context.Context, int64, int64) (bool, error)
	GetMembers(context.Context, int64) ([]model.ConversationMember, error)
	CreateMessage(context.Context, *model.Message) error
	GetMessageByID(context.Context, int64) (*model.Message, error)
	CreateBotReply(context.Context, int64, int64, string, []model.BotCitation) (*model.Message, bool, error)
	VisiblePostIDs(context.Context, []int64) (map[int64]struct{}, error)
	GetMessages(context.Context, int64, int64, int64, int) ([]model.Message, error)
	GetLastMessage(context.Context, int64) (*model.Message, error)
	GetRecentMessages(context.Context, int64, int) ([]model.Message, error)
	UpdateReadMarker(context.Context, int64, int64, int64) error
	GetUnreadCount(context.Context, int64) (int64, error)
	GetConversationUnreadCount(context.Context, int64, int64) (int64, error)
	SearchActiveUsers(context.Context, string, int64, int) ([]model.User, error)
}

// CitationPreviewRepository is optional so lightweight chat fakes and older
// repository implementations can keep serving citation IDs without changing
// the core chat contract. The production repository enriches visible posts.
type CitationPreviewRepository interface {
	VisiblePostPreviews(context.Context, []int64) (map[int64]model.CitationPreview, error)
}

// ConversationPreviewRepository is the production fast path for the chat
// list. Repositories that do not implement it continue to use the small,
// compatibility fallback below.
type ConversationPreviewRepository interface {
	ListConversationPreviews(context.Context, int64) ([]repository.ConversationPreview, error)
}

// BotTaskOutboxRepository is implemented by the production chat repository.
// It is optional in the service contract so small test repositories can keep
// the legacy direct-publish behavior without weakening the production path.
type BotTaskOutboxRepository interface {
	CreateMessageWithBotTask(context.Context, *model.Message, bool) error
	ListPendingBotTasks(context.Context, int) ([]model.BotTaskOutbox, error)
	MarkBotTaskPublished(context.Context, int64) error
	MarkBotTaskFailed(context.Context, int64, string) error
}

// BotTaskBudgetRepository is optional so small chat fakes can keep the core
// message contract without implementing the production queue-budget query.
type BotTaskBudgetRepository interface {
	CountPendingBotTasks(context.Context, int64) (int64, error)
}

type BotReplyMetaRepository interface {
	CreateBotReplyWithMeta(context.Context, int64, int64, string, []model.BotCitation, model.BotReplyMeta) (*model.Message, bool, error)
}

type PresenceStore interface {
	SetOnline(context.Context, int64, time.Duration) error
	SetOffline(context.Context, int64) error
	IsOnline(context.Context, int64) (bool, error)
	IsOnlineMany(context.Context, []int64) (map[int64]bool, error)
}

type MessageHub interface {
	SendToUsers([]int64, any)
	IsOnline(int64) bool
	DisconnectUser(int64)
}

type OnlineEpochHub interface {
	OnlineEpoch() uint64
}

type ChatService struct {
	repo               ChatRepository
	presence           PresenceStore
	hub                MessageHub
	aiBridge           *AIBridge
	convCache          *conversationListCache
	singleNodePresence bool
}

func multiNodePresenceEnabled() bool {
	v := strings.TrimSpace(os.Getenv("SHAREO_MULTI_NODE_PRESENCE"))
	return strings.EqualFold(v, "true") || v == "1"
}

func NewChatService(repo ChatRepository, presence PresenceStore, hub MessageHub, bridges ...*AIBridge) *ChatService {
	cache := newConversationListCache(defaultConvCacheMaxUsers, defaultConvCacheMaxBytes)
	registerConversationCache(cache)
	_, hubHasEpoch := hub.(OnlineEpochHub)
	_, isRedisPresence := presence.(*repository.RedisPresenceStore)
	singleNode := !multiNodePresenceEnabled() && hubHasEpoch && (presence == nil || isRedisPresence)
	svc := &ChatService{
		repo:               repo,
		presence:           presence,
		hub:                hub,
		convCache:          cache,
		singleNodePresence: singleNode,
	}
	if len(bridges) > 0 {
		svc.aiBridge = bridges[0]
	}
	return svc
}

// Close releases global cache registry references held by this ChatService.
func (s *ChatService) Close() {
	if s != nil && s.convCache != nil {
		unregisterConversationCache(s.convCache)
	}
}

func chatError(kind error, message string) error { return fmt.Errorf("%w: %s", kind, message) }

func (s *ChatService) EnsureDM(ctx context.Context, user1ID, user2ID int64) (*model.Conversation, error) {
	if user2ID <= 0 || user1ID == user2ID {
		return nil, chatError(ErrChatInvalid, "不能和自己或无效用户创建私聊")
	}
	if err := s.repo.ValidateActiveUsers(ctx, []int64{user1ID, user2ID}); err != nil {
		if errors.Is(err, repository.ErrNotFound) {
			return nil, chatError(ErrChatNotFound, "用户不存在或不可用")
		}
		return nil, err
	}
	conv, err := s.repo.EnsureDM(ctx, user1ID, user2ID)
	if err == nil && s.convCache != nil {
		s.convCache.InvalidateUsers(user1ID, user2ID)
	}
	return conv, err
}

type WsMessage struct {
	Type string        `json:"type"`
	Data WsMessageData `json:"data"`
}

type WsMessageData struct {
	Message *PublicMessage `json:"message"`
}

func (s *ChatService) SendMessage(ctx context.Context, senderID, convID int64, content string, modes ...model.AIMode) (*model.Message, error) {
	content = strings.TrimSpace(content)
	if content == "" || len([]rune(content)) > MaxMessageLength {
		return nil, chatError(ErrChatInvalid, "消息长度必须为 1-2000 个字符")
	}
	mode := model.AIModeRAG
	if len(modes) > 1 {
		return nil, chatError(ErrChatInvalid, "AI 模式参数无效")
	}
	if len(modes) == 1 && modes[0] != "" {
		mode = modes[0]
	}
	if mode != model.AIModeRAG && mode != model.AIModeAgent {
		return nil, chatError(ErrChatInvalid, "AI 模式参数无效")
	}
	if convID <= 0 {
		return nil, chatError(ErrChatInvalid, "会话 ID 无效")
	}
	members, err := s.repo.GetMembers(ctx, convID)
	if err != nil {
		return nil, err
	}
	if len(members) == 0 {
		if _, err := s.conversation(ctx, convID); err != nil {
			return nil, err
		}
		return nil, chatError(ErrChatForbidden, "不是该会话的成员")
	}
	senderIsMember := false
	for _, member := range members {
		if member.UserID == senderID {
			senderIsMember = true
			break
		}
	}
	if !senderIsMember {
		return nil, chatError(ErrChatForbidden, "不是该会话的成员")
	}
	message := &model.Message{ConversationID: convID, SenderID: senderID, Content: content}
	if mode == model.AIModeAgent {
		if !validBotConversation(members, senderID) {
			return nil, chatError(ErrChatInvalid, "深度分析仅支持 shareo_bot 私聊")
		}
		metaBytes, err := json.Marshal(model.MessageMeta{Mode: mode})
		if err != nil {
			return nil, err
		}
		meta := string(metaBytes)
		message.Meta = &meta
	}
	enqueueBotTask := s.aiBridge != nil && botTaskRequired(members, senderID)
	outboxRepo, usesOutbox := s.repo.(BotTaskOutboxRepository)
	if enqueueBotTask && !usesOutbox {
		if budgetRepo, ok := s.repo.(BotTaskBudgetRepository); ok {
			pending, err := budgetRepo.CountPendingBotTasks(ctx, senderID)
			if err != nil {
				return nil, err
			}
			if pending >= MaxPendingBotTasksPerUser {
				return nil, chatError(ErrChatCapacity, "Bot 消息较多，请稍后再试")
			}
		}
	}
	var createErr error
	if usesOutbox && s.aiBridge != nil {
		createErr = outboxRepo.CreateMessageWithBotTask(ctx, message, enqueueBotTask)
	} else {
		createErr = s.repo.CreateMessage(ctx, message)
	}
	if createErr != nil {
		if errors.Is(createErr, repository.ErrBotTaskCapacity) {
			return nil, chatError(ErrChatCapacity, "Bot 消息较多，请稍后再试")
		}
		return nil, createErr
	}
	memberIDs := make([]int64, 0, len(members))
	for _, member := range members {
		memberIDs = append(memberIDs, member.UserID)
	}
	if s.convCache != nil {
		s.convCache.InvalidateUsers(memberIDs...)
	}
	s.hub.SendToUsers(memberIDs, WsMessage{Type: "new_message", Data: WsMessageData{Message: ToPublicMessage(message)}})
	senderIsBot := false
	for _, member := range members {
		if member.UserID == senderID {
			senderIsBot = member.User != nil && member.User.IsBot != 0
			break
		}
	}
	if senderIsBot {
		return message, nil
	}
	if enqueueBotTask {
		if usesOutbox {
			s.aiBridge.Notify()
		} else {
			s.aiBridge.PublishBotTask(convID, message.ID)
		}
	}
	return message, nil
}

func (s *ChatService) GetMessages(ctx context.Context, convID, userID, beforeID, afterID int64, limit int) ([]model.Message, error) {
	if beforeID > 0 && afterID > 0 {
		return nil, chatError(ErrChatInvalid, "before_id 与 after_id 不能同时使用")
	}
	if err := s.requireMember(ctx, convID, userID); err != nil {
		return nil, err
	}
	messages, err := s.repo.GetMessages(ctx, convID, beforeID, afterID, limit)
	if err != nil {
		return nil, err
	}
	if err := s.sanitizeMessageCitations(ctx, messages); err != nil {
		return nil, err
	}
	return messages, nil
}

func (s *ChatService) MarkRead(ctx context.Context, convID, userID, messageID int64) error {
	if messageID <= 0 {
		return chatError(ErrChatInvalid, "消息 ID 无效")
	}
	members, err := s.repo.GetMembers(ctx, convID)
	if err != nil {
		return err
	}
	if len(members) == 0 {
		if _, err := s.conversation(ctx, convID); err != nil {
			return err
		}
		return chatError(ErrChatForbidden, "不是该会话的成员")
	}
	isMember := false
	memberIDs := make([]int64, 0, len(members))
	for _, member := range members {
		memberIDs = append(memberIDs, member.UserID)
		if member.UserID == userID {
			isMember = true
		}
	}
	if !isMember {
		return chatError(ErrChatForbidden, "不是该会话的成员")
	}
	if err := s.repo.UpdateReadMarker(ctx, convID, userID, messageID); err != nil {
		if errors.Is(err, repository.ErrNotFound) {
			return chatError(ErrChatNotFound, "消息不存在")
		}
		return err
	}
	if s.convCache != nil {
		s.convCache.InvalidateUsers(memberIDs...)
	}
	return nil
}

func (s *ChatService) UnreadCount(ctx context.Context, userID int64) (int64, error) {
	return s.repo.GetUnreadCount(ctx, userID)
}

type ConversationWithMeta struct {
	model.Conversation
	LastMessage *model.Message             `json:"last_message,omitempty"`
	Members     []model.ConversationMember `json:"members,omitempty"`
	UnreadCount int64                      `json:"unread_count"`
	Online      bool                       `json:"online"`
	FollowedAt  *time.Time                 `json:"followed_at,omitempty"`
}

func (s *ChatService) ListConversations(ctx context.Context, userID int64) ([]ConversationWithMeta, error) {
	if previewRepo, ok := s.repo.(ConversationPreviewRepository); ok {
		previews, err := previewRepo.ListConversationPreviews(ctx, userID)
		if err != nil {
			return nil, err
		}
		return s.buildConversationPreviews(ctx, userID, previews)
	}

	conversations, err := s.repo.ListConversations(ctx, userID)
	if err != nil {
		return nil, err
	}
	result := make([]ConversationWithMeta, 0, len(conversations))
	peerIDs := make([]int64, 0, len(conversations))
	for _, conv := range conversations {
		lastMessage, err := s.repo.GetLastMessage(ctx, conv.ID)
		if err != nil {
			return nil, err
		}
		if lastMessage != nil {
			messages := []model.Message{*lastMessage}
			if err := s.sanitizeMessageCitations(ctx, messages); err != nil {
				return nil, err
			}
			lastMessage = &messages[0]
		}
		members, err := s.repo.GetMembers(ctx, conv.ID)
		if err != nil {
			return nil, err
		}
		unread, err := s.repo.GetConversationUnreadCount(ctx, conv.ID, userID)
		if err != nil {
			return nil, err
		}
		for _, member := range members {
			if member.UserID != userID && member.User != nil {
				conv.Title = member.User.Username
				peerIDs = append(peerIDs, member.UserID)
				break
			}
		}
		result = append(result, ConversationWithMeta{
			Conversation: conv, LastMessage: lastMessage, Members: members,
			UnreadCount: unread,
		})
	}
	onlineByUser := s.onlineStatus(ctx, peerIDs)
	for i := range result {
		result[i].Online = peerOnline(result[i].Members, userID, onlineByUser)
	}
	if len(peerIDs) > 0 {
		followedAt, err := s.repo.GetFollowedAt(ctx, userID, peerIDs)
		if err != nil {
			return nil, err
		}
		for i := range result {
			for _, member := range result[i].Members {
				if member.UserID == userID {
					continue
				}
				if timestamp, ok := followedAt[member.UserID]; ok {
					followed := timestamp
					result[i].FollowedAt = &followed
				}
				break
			}
		}
	}
	sortConversationPreviews(result)
	return result, nil
}

func (s *ChatService) buildConversationPreviews(ctx context.Context, userID int64, previews []repository.ConversationPreview) ([]ConversationWithMeta, error) {
	if len(previews) == 0 {
		return []ConversationWithMeta{}, nil
	}
	result := make([]ConversationWithMeta, 0, len(previews))
	peerIDs := make([]int64, 0, len(previews))
	var lastMessages []model.Message
	var messageIndices []int
	for i, preview := range previews {
		conv := preview.Conversation
		if preview.LastMessage != nil {
			lastMessages = append(lastMessages, *preview.LastMessage)
			messageIndices = append(messageIndices, i)
		}
		members := preview.Members
		for _, member := range members {
			if member.UserID != userID && member.User != nil {
				conv.Title = member.User.Username
				peerIDs = append(peerIDs, member.UserID)
				break
			}
		}
		result = append(result, ConversationWithMeta{
			Conversation: conv, Members: members,
			UnreadCount: preview.UnreadCount,
		})
	}
	if len(lastMessages) > 0 {
		if err := s.sanitizeMessageCitations(ctx, lastMessages); err != nil {
			return nil, err
		}
		for i, index := range messageIndices {
			result[index].LastMessage = &lastMessages[i]
		}
	}
	onlineByUser := s.onlineStatus(ctx, peerIDs)
	for i := range result {
		result[i].Online = peerOnline(result[i].Members, userID, onlineByUser)
	}
	allHaveFollowedAt := true
	for i, preview := range previews {
		if !preview.HasFollowedAt {
			allHaveFollowedAt = false
			break
		}
		result[i].FollowedAt = preview.FollowedAt
	}
	if !allHaveFollowedAt && len(peerIDs) > 0 {
		followedAt, err := s.repo.GetFollowedAt(ctx, userID, peerIDs)
		if err != nil {
			return nil, err
		}
		for i := range result {
			for _, member := range result[i].Members {
				if member.UserID == userID {
					continue
				}
				if timestamp, ok := followedAt[member.UserID]; ok {
					followed := timestamp
					result[i].FollowedAt = &followed
				}
				break
			}
		}
	}
	sortConversationPreviews(result)
	return result, nil
}

// ListConversationsEncoded returns pre-serialized JSON and optional pre-compressed
// Gzip bytes for the user's conversation list, hitting the bounded L1 cache when
// single-node OnlineEpoch matches.
func (s *ChatService) ListConversationsEncoded(ctx context.Context, userID int64) (jsonBytes, gzipBytes []byte, err error) {
	epochHub, hasEpoch := s.hub.(OnlineEpochHub)
	canCache := s.convCache != nil && hasEpoch && s.singleNodePresence
	var (
		epoch   uint64
		allGen  uint64
		userGen uint64
	)
	if canCache {
		epoch = epochHub.OnlineEpoch()
		if j, gz, ok := s.convCache.Get(userID, epoch); ok {
			return j, gz, nil
		}
		allGen, userGen = s.convCache.GenerationForUser(userID)
	}
	conversations, err := s.ListConversations(ctx, userID)
	if err != nil {
		return nil, nil, err
	}
	jsonBytes, gzipBytes, err = encodeConversationResponse(conversations)
	if err != nil {
		return nil, nil, err
	}
	if canCache && epochHub.OnlineEpoch() == epoch {
		s.convCache.SetIfUnchanged(allGen, userGen, userID, epoch, jsonBytes, gzipBytes)
	}
	return jsonBytes, gzipBytes, nil
}

func sortConversationPreviews(items []ConversationWithMeta) {
	sort.SliceStable(items, func(i, j int) bool {
		left := conversationPreviewTime(items[i])
		right := conversationPreviewTime(items[j])
		if !left.Equal(right) {
			return left.After(right)
		}
		return items[i].ID > items[j].ID
	})
}

func conversationPreviewTime(item ConversationWithMeta) time.Time {
	if item.LastMessage != nil && !item.LastMessage.CreatedAt.IsZero() {
		return item.LastMessage.CreatedAt
	}
	if item.FollowedAt != nil && !item.FollowedAt.IsZero() {
		return *item.FollowedAt
	}
	return item.CreatedAt
}

func (s *ChatService) SearchUsers(ctx context.Context, query string, callerID int64, limit int) ([]model.User, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return nil, chatError(ErrChatInvalid, "搜索关键词不能为空")
	}
	if limit <= 0 || limit > 20 {
		limit = 20
	}
	return s.repo.SearchActiveUsers(ctx, query, callerID, limit)
}

func (s *ChatService) SetUserOnline(ctx context.Context, userID int64) error {
	return s.presence.SetOnline(ctx, userID, presenceTTL)
}

func (s *ChatService) SetUserOffline(ctx context.Context, userID int64) error {
	if s.hub.IsOnline(userID) {
		return nil
	}
	return s.presence.SetOffline(ctx, userID)
}

func (s *ChatService) IsUserOnline(ctx context.Context, userID int64) bool {
	if s.hub.IsOnline(userID) {
		return true
	}
	online, err := s.presence.IsOnline(ctx, userID)
	return err == nil && online
}

// onlineStatus checks the local Hub first, then resolves only cache misses in
// one Redis call. Presence is advisory: a failed lookup must not fail the chat
// list, so misses stay offline and ordering continues unchanged.
func (s *ChatService) onlineStatus(ctx context.Context, userIDs []int64) map[int64]bool {
	online := make(map[int64]bool, len(userIDs))
	pending := make([]int64, 0, len(userIDs))
	seen := make(map[int64]struct{}, len(userIDs))
	for _, userID := range userIDs {
		if _, ok := seen[userID]; ok {
			continue
		}
		seen[userID] = struct{}{}
		if s.hub.IsOnline(userID) {
			online[userID] = true
			continue
		}
		pending = append(pending, userID)
	}
	if len(pending) == 0 || s.singleNodePresence || s.presence == nil {
		return online
	}
	fromRedis, err := s.presence.IsOnlineMany(ctx, pending)
	if err != nil {
		return online
	}
	for userID, value := range fromRedis {
		if value {
			online[userID] = true
		}
	}
	return online
}

func peerOnline(members []model.ConversationMember, userID int64, online map[int64]bool) bool {
	for _, member := range members {
		if member.UserID != userID && member.User != nil {
			return online[member.UserID]
		}
	}
	return false
}

func (s *ChatService) DisconnectUser(userID int64) { s.hub.DisconnectUser(userID) }

func (s *ChatService) ValidateUser(ctx context.Context, userID int64) error {
	if userID <= 0 {
		return chatError(ErrChatForbidden, "账号不可用")
	}
	if err := s.repo.ValidateActiveUsers(ctx, []int64{userID}); err != nil {
		if errors.Is(err, repository.ErrNotFound) {
			return chatError(ErrChatForbidden, "账号不可用")
		}
		return err
	}
	return nil
}

func (s *ChatService) conversation(ctx context.Context, convID int64) (*model.Conversation, error) {
	if convID <= 0 {
		return nil, chatError(ErrChatInvalid, "会话 ID 无效")
	}
	conv, err := s.repo.GetConversation(ctx, convID)
	if errors.Is(err, repository.ErrNotFound) {
		return nil, chatError(ErrChatNotFound, "会话不存在")
	}
	return conv, err
}

func (s *ChatService) requireMember(ctx context.Context, convID, userID int64) error {
	if _, err := s.conversation(ctx, convID); err != nil {
		return err
	}
	member, err := s.repo.IsMember(ctx, convID, userID)
	if err != nil {
		return err
	}
	if !member {
		return chatError(ErrChatForbidden, "不是该会话的成员")
	}
	return nil
}

type BotTask struct {
	Message      *model.Message      `json:"message"`
	History      []model.Message     `json:"history"`
	Bot          *model.User         `json:"bot"`
	Conversation *model.Conversation `json:"conversation"`
}

func (s *ChatService) GetBotTask(ctx context.Context, messageID int64) (*BotTask, error) {
	return s.getBotTask(ctx, messageID, true)
}

// GetBotTaskWithoutHistory is reserved for authenticated internal evaluation
// calls. It keeps each evaluation question independent without changing the
// normal Bot conversation history semantics.
func (s *ChatService) GetBotTaskWithoutHistory(ctx context.Context, messageID int64) (*BotTask, error) {
	return s.getBotTask(ctx, messageID, false)
}

func (s *ChatService) getBotTask(ctx context.Context, messageID int64, includeHistory bool) (*BotTask, error) {
	if messageID <= 0 {
		return nil, chatError(ErrChatInvalid, "消息 ID 无效")
	}
	dropIfPermanent := func(reason string, retErr error) (*BotTask, error) {
		if orderRepo, ok := s.repo.(botOutboxOrderingRepository); ok {
			if dropErr := orderRepo.MarkBotTaskDropped(ctx, messageID, reason); dropErr != nil {
				slog.Warn("failed to mark permanently invalid bot task dropped", "message_id", messageID, "err", dropErr)
			}
		}
		return nil, retErr
	}
	message, err := s.repo.GetMessageByID(ctx, messageID)
	if err != nil {
		return nil, err
	}
	if message == nil {
		return dropIfPermanent("message_not_found", chatError(ErrChatNotFound, "消息不存在"))
	}
	conversation, err := s.conversation(ctx, message.ConversationID)
	if err != nil {
		if errors.Is(err, ErrChatNotFound) {
			return dropIfPermanent("conversation_not_found", err)
		}
		return nil, err
	}
	members, err := s.repo.GetMembers(ctx, conversation.ID)
	if err != nil {
		return nil, err
	}
	if len(members) != 2 {
		return dropIfPermanent("invalid_bot_conversation", chatError(ErrChatForbidden, "不是有效的 Bot 私聊"))
	}
	var bot *model.User
	senderIsMember := false
	for _, member := range members {
		if member.User == nil || member.User.Status != model.UserStatusActive {
			return dropIfPermanent("inactive_member", chatError(ErrChatForbidden, "会话成员不可用"))
		}
		if member.User.IsBot != 0 && member.User.Username == model.ShareOBotUsername {
			if bot != nil {
				return dropIfPermanent("duplicate_bot_member", chatError(ErrChatForbidden, "不是有效的 Bot 私聊"))
			}
			copy := *member.User
			bot = &copy
		} else if member.UserID == message.SenderID && member.User.IsBot == 0 {
			senderIsMember = true
		}
	}
	if bot == nil || bot.ID == message.SenderID || !senderIsMember {
		return dropIfPermanent("invalid_bot_sender", chatError(ErrChatForbidden, "不是有效的 Bot 私聊"))
	}
	if includeHistory {
		if orderRepo, ok := s.repo.(botOutboxOrderingRepository); ok {
			blocked, orderErr := orderRepo.HasPendingEarlierBotTask(ctx, conversation.ID, message.ID)
			if orderErr != nil {
				return nil, orderErr
			}
			if blocked {
				return nil, ErrBotTaskOrderPending
			}
		}
	}
	history := make([]model.Message, 0)
	if includeHistory {
		if beforeRepo, ok := s.repo.(botHistoryBeforeRepository); ok {
			history, err = beforeRepo.GetRecentMessagesBefore(ctx, conversation.ID, message.ID, 20)
		} else {
			history, err = s.repo.GetRecentMessages(ctx, conversation.ID, 20)
		}
		if err != nil {
			return nil, err
		}
		for left, right := 0, len(history)-1; left < right; left, right = left+1, right-1 {
			history[left], history[right] = history[right], history[left]
		}
	}
	return &BotTask{Message: message, History: history, Bot: bot, Conversation: conversation}, nil
}

func (s *ChatService) ReplyAsBot(
	ctx context.Context,
	sourceMessageID, conversationID int64,
	content string,
	citations []model.BotCitation,
	metadata ...model.BotReplyMeta,
) (*model.Message, error) {
	content = strings.TrimSpace(content)
	if sourceMessageID <= 0 || conversationID <= 0 || content == "" || len([]rune(content)) > MaxMessageLength {
		return nil, chatError(ErrChatInvalid, "Bot 回复参数无效")
	}
	if len(citations) > 5 {
		return nil, chatError(ErrChatInvalid, "引用数量不能超过 5")
	}
	meta := model.BotReplyMeta{Mode: model.AIModeRAG}
	if len(metadata) > 1 {
		return nil, chatError(ErrChatInvalid, "Bot 元数据参数无效")
	}
	if len(metadata) == 1 {
		meta = metadata[0]
		if meta.Mode == "" {
			meta.Mode = model.AIModeRAG
		}
	}
	if err := validateBotReplyMeta(meta); err != nil {
		return nil, err
	}
	var message *model.Message
	var created bool
	var err error
	if meta.Mode != model.AIModeRAG || meta.Trace != nil {
		metadataRepo, ok := s.repo.(BotReplyMetaRepository)
		if !ok {
			return nil, chatError(ErrChatInvalid, "Bot 元数据暂不支持")
		}
		message, created, err = metadataRepo.CreateBotReplyWithMeta(
			ctx, sourceMessageID, conversationID, content, citations, meta,
		)
	} else {
		message, created, err = s.repo.CreateBotReply(
			ctx, sourceMessageID, conversationID, content, citations,
		)
	}
	if errors.Is(err, repository.ErrBotTaskOrderPending) {
		return nil, ErrBotTaskOrderPending
	}
	if errors.Is(err, repository.ErrInvalidBotConversation) || errors.Is(err, repository.ErrNotFound) {
		if orderRepo, ok := s.repo.(botOutboxOrderingRepository); ok {
			if dropErr := orderRepo.MarkBotTaskDropped(ctx, sourceMessageID, "invalid_bot_reply"); dropErr != nil {
				slog.Warn("failed to mark permanently invalid bot reply dropped", "message_id", sourceMessageID, "err", dropErr)
			}
		}
		return nil, chatError(ErrChatForbidden, "不是有效的 Bot 私聊")
	}
	if err != nil {
		return nil, err
	}
	messages := []model.Message{*message}
	if err := s.sanitizeMessageCitations(ctx, messages); err != nil {
		return nil, err
	}
	message = &messages[0]
	if !created {
		return message, nil
	}
	members, err := s.repo.GetMembers(ctx, conversationID)
	if err != nil {
		slog.Warn("bot reply committed but websocket members could not be loaded",
			"conversation_id", conversationID, "message_id", message.ID, "err", err)
		return message, nil
	}
	memberIDs := make([]int64, 0, len(members))
	for _, member := range members {
		memberIDs = append(memberIDs, member.UserID)
	}
	if s.convCache != nil {
		s.convCache.InvalidateUsers(memberIDs...)
	}
	s.hub.SendToUsers(memberIDs, WsMessage{Type: "new_message", Data: WsMessageData{Message: ToPublicMessage(message)}})
	return message, nil
}

func validBotConversation(members []model.ConversationMember, senderID int64) bool {
	if len(members) != 2 {
		return false
	}
	botFound := false
	userFound := false
	for _, member := range members {
		if member.User == nil || member.User.Status != model.UserStatusActive {
			return false
		}
		if member.User.IsBot != 0 && member.User.Username == model.ShareOBotUsername {
			botFound = true
		}
		if member.UserID == senderID && member.User.IsBot == 0 {
			userFound = true
		}
	}
	return botFound && userFound
}

func botTaskRequired(members []model.ConversationMember, senderID int64) bool {
	if len(members) != 2 {
		return false
	}
	for _, member := range members {
		if member.UserID == senderID && (member.User == nil || member.User.IsBot != 0) {
			return false
		}
	}
	for _, member := range members {
		if member.UserID != senderID && member.User != nil && member.User.IsBot != 0 && member.User.Username == model.ShareOBotUsername && member.User.Status == model.UserStatusActive {
			return true
		}
	}
	return false
}

func validateBotReplyMeta(meta model.BotReplyMeta) error {
	if meta.Mode != model.AIModeRAG && meta.Mode != model.AIModeAgent {
		return chatError(ErrChatInvalid, "Bot AI 模式无效")
	}
	if meta.Trace == nil {
		if meta.Mode == model.AIModeAgent {
			return chatError(ErrChatInvalid, "Agent 回复缺少执行轨迹")
		}
		return nil
	}
	if meta.Trace.Version == "" || meta.Trace.Status == "" || meta.Trace.StopReason == "" {
		return chatError(ErrChatInvalid, "Agent 执行轨迹缺少版本或状态")
	}
	if meta.Trace.Status != "completed" && meta.Trace.Status != "failed" {
		return chatError(ErrChatInvalid, "Agent 执行轨迹状态无效")
	}
	if meta.Trace.FailureCategory != "" {
		allowedCategories := map[string]struct{}{
			"configuration":        {},
			"provider":             {},
			"provider_error":       {},
			"provider_unavailable": {},
			"request":              {},
			"timeout":              {},
			"transport":            {},
			"rate_limit":           {},
			"server":               {},
			"response":             {},
			"structured_output":    {},
			"agent_disabled":       {},
		}
		if _, ok := allowedCategories[meta.Trace.FailureCategory]; !ok {
			return chatError(ErrChatInvalid, "Agent 失败类别无效")
		}
	}
	if meta.Trace.ProviderAttempts < 0 || meta.Trace.ProviderAttempts > 10 ||
		meta.Trace.ProviderRetries < 0 || meta.Trace.ProviderRetries > meta.Trace.ProviderAttempts {
		return chatError(ErrChatInvalid, "Agent Provider 计数无效")
	}
	if meta.Trace.RejectedToolCalls < 0 || meta.Trace.RejectedToolCalls > 128 {
		return chatError(ErrChatInvalid, "Agent 拒绝工具计数无效")
	}
	if len(meta.Trace.Steps) > 6 || meta.Trace.TotalDurationMS < 0 || meta.Trace.TotalDurationMS > 120_000 {
		return chatError(ErrChatInvalid, "Agent 执行轨迹超出限制")
	}
	allowedTools := map[string]struct{}{
		"semantic_search_posts": {},
		"keyword_search_posts":  {},
		"read_posts":            {},
		"search_images":         {},
	}
	for index, step := range meta.Trace.Steps {
		if step.Index != index || step.Tool == "" || step.Status == "" || step.ResultCount < 0 || step.ResultCount > 10 || step.DurationMS < 0 || step.DurationMS > 60_000 {
			return chatError(ErrChatInvalid, "Agent 执行轨迹格式无效")
		}
		if _, ok := allowedTools[step.Tool]; !ok {
			return chatError(ErrChatInvalid, "Agent 工具不在白名单")
		}
	}
	return nil
}

func (s *ChatService) sanitizeMessageCitations(ctx context.Context, messages []model.Message) error {
	postIDs := make([]int64, 0)
	seenPostIDs := make(map[int64]struct{})
	metas := make([]*model.MessageMeta, len(messages))
	for index := range messages {
		if messages[index].Meta == nil {
			continue
		}
		var meta model.MessageMeta
		if err := json.Unmarshal([]byte(*messages[index].Meta), &meta); err != nil {
			messages[index].Meta = nil
			continue
		}
		metas[index] = &meta
		for _, citation := range meta.Citations {
			if citation.PostID <= 0 {
				continue
			}
			if _, seen := seenPostIDs[citation.PostID]; !seen {
				seenPostIDs[citation.PostID] = struct{}{}
				postIDs = append(postIDs, citation.PostID)
			}
		}
	}
	visible, err := s.repo.VisiblePostIDs(ctx, postIDs)
	if err != nil {
		return err
	}
	previews := make(map[int64]model.CitationPreview)
	if previewRepo, ok := s.repo.(CitationPreviewRepository); ok && len(visible) > 0 {
		previews, err = previewRepo.VisiblePostPreviews(ctx, postIDs)
		if err != nil {
			// A missing image or a transient preload failure must not make an
			// otherwise valid Bot response disappear; the citation link remains.
			slog.Warn("failed to load citation previews", "post_ids", postIDs, "err", err)
			previews = make(map[int64]model.CitationPreview)
		}
	}
	for index, meta := range metas {
		if meta == nil {
			continue
		}
		filtered := meta.Citations[:0]
		for _, citation := range meta.Citations {
			if _, ok := visible[citation.PostID]; ok {
				citation.Preview = nil
				if preview, exists := previews[citation.PostID]; exists {
					copy := preview
					citation.Preview = &copy
				}
				filtered = append(filtered, citation)
			}
		}
		meta.Citations = filtered
		encoded, err := json.Marshal(meta)
		if err != nil {
			return err
		}
		value := string(encoded)
		messages[index].Meta = &value
	}
	return nil
}
