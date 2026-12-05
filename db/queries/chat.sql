-- name: CountPendingBotTasks :one
SELECT count(*) FROM bot_task_outbox AS task
JOIN messages AS message ON message.id = task.message_id
WHERE message.sender_id = sqlc.arg(sender_id)
  AND task.status IN ('pending', 'published')
  AND NOT EXISTS (SELECT 1 FROM bot_replies AS reply WHERE reply.source_message_id = task.message_id);

-- name: EnqueueBotTask :exec
INSERT INTO bot_task_outbox (conversation_id, message_id)
VALUES (sqlc.arg(conversation_id), sqlc.arg(message_id));

-- name: AdvanceReadMarker :execrows
UPDATE conversation_members SET last_read_message_id = GREATEST(last_read_message_id, sqlc.arg(message_id)::bigint)
WHERE conversation_id = sqlc.arg(conversation_id) AND user_id = sqlc.arg(user_id);

-- name: GetBotReplyID :one
SELECT reply_message_id FROM bot_replies WHERE source_message_id = $1;

-- name: LinkBotReply :exec
INSERT INTO bot_replies (source_message_id, reply_message_id)
VALUES (sqlc.arg(source_message_id), sqlc.arg(reply_message_id));
