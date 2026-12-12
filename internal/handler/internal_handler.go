package handler

import (
	"errors"
	"github.com/go-chi/chi/v5"
	"net/http"
	"strconv"
	"strings"

	"github.com/zhoujianlin/ShareO/internal/model"
	"github.com/zhoujianlin/ShareO/internal/pkg/response"
	"github.com/zhoujianlin/ShareO/internal/repository"
	"github.com/zhoujianlin/ShareO/internal/service"
)

// InternalHandler handles /internal/* routes for ai-service communication.
type InternalHandler struct {
	postRepo *repository.PostRepo
	chatSvc  *service.ChatService
}

const (
	agentEvalIsolatedHeader = "X-ShareO-Agent-Eval-Isolated"
	retryReasonHeader       = "X-ShareO-Retry-Reason"
	retryReasonOrderPending = "order_pending"
)

func NewInternalHandler(postRepo *repository.PostRepo, chatServices ...*service.ChatService) *InternalHandler {
	if postRepo == nil {
		postRepo = repository.NewPostRepo()
	}
	handler := &InternalHandler{postRepo: postRepo}
	if len(chatServices) > 0 {
		handler.chatSvc = chatServices[0]
	}
	return handler
}

// HealthCheck returns service health for internal monitoring by ai-service.
func (h *InternalHandler) HealthCheck(w http.ResponseWriter, r *http.Request) {
	response.Success(w, map[string]any{"service": "shareo", "status": "ok"})
}

func (h *InternalHandler) IndexPayload(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil || id <= 0 {
		response.BadRequest(w, "无效的帖子 ID")
		return
	}
	payload, err := h.postRepo.GetIndexPayload(id)
	if err != nil {
		response.InternalError(w, "索引数据暂不可用")
		return
	}
	if payload == nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	response.Success(w, payload)
}

func (h *InternalHandler) ListIndexPayloads(w http.ResponseWriter, r *http.Request) {
	afterID, err := strconv.ParseInt(queryDefault(r, "after_id", "0"), 10, 64)
	if err != nil || afterID < 0 {
		response.BadRequest(w, "after_id 必须是非负整数")
		return
	}
	limit, err := strconv.Atoi(queryDefault(r, "limit", "100"))
	if err != nil || limit < 1 || limit > 200 {
		response.BadRequest(w, "limit 必须为 1-200")
		return
	}
	payloads, err := h.postRepo.ListIndexPayloads(afterID, limit)
	if err != nil {
		response.InternalError(w, "索引清单暂不可用")
		return
	}
	nextAfterID := afterID
	if len(payloads) > 0 {
		nextAfterID = payloads[len(payloads)-1].PostID
	}
	response.Success(w, map[string]any{"items": payloads, "next_after_id": nextAfterID})
}

func (h *InternalHandler) SearchAgentPosts(w http.ResponseWriter, r *http.Request) {
	query := strings.TrimSpace(r.URL.Query().Get("q"))
	if query == "" || len([]rune(query)) > 200 {
		response.BadRequest(w, "搜索关键词必须为 1-200 个字符")
		return
	}
	limit, err := strconv.Atoi(queryDefault(r, "limit", "10"))
	if err != nil || limit < 1 || limit > 10 {
		response.BadRequest(w, "limit 必须为 1-10")
		return
	}
	items, err := h.postRepo.SearchApprovedPosts(query, limit)
	if err != nil {
		response.InternalError(w, "Agent 搜索暂不可用")
		return
	}
	response.Success(w, map[string]any{"items": items})
}

func (h *InternalHandler) ReadAgentPosts(w http.ResponseWriter, r *http.Request) {
	var req struct {
		PostIDs []int64 `json:"post_ids" binding:"required"`
	}
	if err := bindJSON(r, &req); err != nil || len(req.PostIDs) == 0 || len(req.PostIDs) > 10 {
		response.BadRequest(w, "post_ids 必须包含 1-10 个帖子 ID")
		return
	}
	seen := make(map[int64]struct{}, len(req.PostIDs))
	for _, id := range req.PostIDs {
		if id <= 0 {
			response.BadRequest(w, "post_ids 必须为正整数")
			return
		}
		if _, ok := seen[id]; ok {
			response.BadRequest(w, "post_ids 不得重复")
			return
		}
		seen[id] = struct{}{}
	}
	items, err := h.postRepo.ReadApprovedPosts(req.PostIDs)
	if err != nil {
		response.InternalError(w, "Agent 帖子读取暂不可用")
		return
	}
	response.Success(w, map[string]any{"items": items})
}

func (h *InternalHandler) BotTask(w http.ResponseWriter, r *http.Request) {
	if h.chatSvc == nil {
		response.InternalError(w, "Bot 服务未配置")
		return
	}
	messageID, err := strconv.ParseInt(chi.URLParam(r, "message_id"), 10, 64)
	if err != nil || messageID <= 0 {
		response.BadRequest(w, "消息 ID 无效")
		return
	}
	var task *service.BotTask
	if r.Header.Get(agentEvalIsolatedHeader) == "1" {
		task, err = h.chatSvc.GetBotTaskWithoutHistory(r.Context(), messageID)
	} else {
		task, err = h.chatSvc.GetBotTask(r.Context(), messageID)
	}
	if err != nil {
		if errors.Is(err, service.ErrBotTaskOrderPending) {
			w.Header().Set(retryReasonHeader, retryReasonOrderPending)
			response.Error(w, http.StatusConflict, response.ErrCodeConflict, "前序 Bot 消息仍在处理中")
			return
		}
		handleChatError(w, err)
		return
	}
	response.Success(w, task)
}

func (h *InternalHandler) BotReply(w http.ResponseWriter, r *http.Request) {
	if h.chatSvc == nil {
		response.InternalError(w, "Bot 服务未配置")
		return
	}
	var req struct {
		SourceMessageID int64               `json:"source_message_id" binding:"required"`
		ConversationID  int64               `json:"conversation_id" binding:"required"`
		Content         string              `json:"content" binding:"required"`
		Citations       []model.BotCitation `json:"citations"`
		Mode            model.AIMode        `json:"ai_mode"`
		AgentTrace      *model.AgentTrace   `json:"agent_trace"`
	}
	if err := bindJSON(r, &req); err != nil {
		response.BadRequest(w, "Bot 回复格式无效")
		return
	}
	message, err := h.chatSvc.ReplyAsBot(
		r.Context(), req.SourceMessageID, req.ConversationID, req.Content, req.Citations,
		model.BotReplyMeta{Mode: req.Mode, Trace: req.AgentTrace},
	)
	if err != nil {
		if errors.Is(err, service.ErrBotTaskOrderPending) {
			w.Header().Set(retryReasonHeader, retryReasonOrderPending)
			response.Error(w, http.StatusConflict, response.ErrCodeConflict, "前序 Bot 消息仍在处理中")
			return
		}
		handleChatError(w, err)
		return
	}
	response.Success(w, message)
}
