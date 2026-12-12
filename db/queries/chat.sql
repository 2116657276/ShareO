-- name: CountPendingBotTasks :one
SELECT count(*) FROM bot_task_outbox AS task
WHERE task.sender_id = sqlc.arg(sender_id)
  AND task.status IN ('pending', 'published')
  AND NOT EXISTS (SELECT 1 FROM bot_replies AS reply WHERE reply.source_message_id = task.message_id);

-- name: EnqueueBotTask :exec
INSERT INTO bot_task_outbox (conversation_id, message_id, sender_id)
VALUES (sqlc.arg(conversation_id), sqlc.arg(message_id), sqlc.arg(sender_id));

-- name: AdvanceReadMarker :execrows
UPDATE conversation_members
SET last_read_message_id = GREATEST(last_read_message_id, sqlc.arg(message_id)::bigint),
    unread_count = 0
WHERE conversation_id = sqlc.arg(conversation_id) AND user_id = sqlc.arg(user_id);

-- name: GetBotReplyID :one
SELECT reply_message_id FROM bot_replies WHERE source_message_id = $1;

-- name: LinkBotReply :exec
INSERT INTO bot_replies (source_message_id, reply_message_id)
VALUES (sqlc.arg(source_message_id), sqlc.arg(reply_message_id));

-- name: ListConversationPreviews :many
SELECT
    c.id AS conversation_id,
    c.dm_key,
    c.created_at AS conversation_created_at,
    c.updated_at AS conversation_updated_at,
    c.last_message_id,
    self_cm.id AS self_member_id,
    self_cm.last_read_message_id AS self_last_read_message_id,
    self_cm.unread_count AS self_unread_count,
    self_cm.joined_at AS self_joined_at,
    self_u.username AS self_username,
    self_u.avatar_url AS self_avatar_url,
    self_u.bio AS self_bio,
    self_u.is_bot AS self_is_bot,
    peer_cm.id AS peer_member_id,
    peer_cm.user_id AS peer_user_id,
    peer_cm.last_read_message_id AS peer_last_read_message_id,
    peer_cm.joined_at AS peer_joined_at,
    peer_u.username AS peer_username,
    peer_u.avatar_url AS peer_avatar_url,
    peer_u.bio AS peer_bio,
    peer_u.is_bot AS peer_is_bot,
    lm.id AS last_msg_id,
    lm.sender_id AS last_msg_sender_id,
    lm.content AS last_msg_content,
    lm.meta::text AS last_msg_meta,
    lm.created_at AS last_msg_created_at,
    f.created_at AS followed_at
FROM conversation_members AS self_cm
JOIN conversations AS c ON c.id = self_cm.conversation_id
JOIN users AS self_u ON self_u.id = self_cm.user_id
LEFT JOIN conversation_members AS peer_cm
    ON peer_cm.conversation_id = c.id AND peer_cm.user_id <> self_cm.user_id
LEFT JOIN users AS peer_u ON peer_u.id = peer_cm.user_id
LEFT JOIN messages AS lm ON lm.id = c.last_message_id
LEFT JOIN follows AS f ON f.follower_id = self_cm.user_id AND f.followee_id = peer_cm.user_id
WHERE self_cm.user_id = sqlc.arg(user_id)
ORDER BY c.updated_at DESC, c.id DESC
LIMIT sqlc.arg(limit_count);
