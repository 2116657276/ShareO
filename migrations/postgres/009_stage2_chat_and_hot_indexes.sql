-- Stage 2: Materialized conversation last_message_id & unread_count,
-- public hot post expression partial index, and bot_task_outbox sender_id index.

ALTER TABLE conversations
    ADD COLUMN IF NOT EXISTS last_message_id BIGINT;

ALTER TABLE conversation_members
    ADD COLUMN IF NOT EXISTS unread_count INTEGER NOT NULL DEFAULT 0;

-- Prevent backfill-only updates to conversations.last_message_id from overwriting
-- historical conversations.updated_at (runtime message inserts explicitly set updated_at).
DROP TRIGGER IF EXISTS trg_conversations_updated_at ON conversations;
CREATE TRIGGER trg_conversations_updated_at BEFORE UPDATE ON conversations
FOR EACH ROW
WHEN (OLD.dm_key IS DISTINCT FROM NEW.dm_key)
EXECUTE FUNCTION shareo_touch_updated_at();

-- Safe locked backfill in ascending conversation_id order to match runtime lock ordering.
DO $$
DECLARE
    conv_rec RECORD;
    latest_id BIGINT;
BEGIN
    FOR conv_rec IN
        SELECT id FROM conversations ORDER BY id ASC
    LOOP
        PERFORM 1 FROM conversations WHERE id = conv_rec.id FOR UPDATE;

        SELECT MAX(id) INTO latest_id
        FROM messages
        WHERE conversation_id = conv_rec.id;

        UPDATE conversations
        SET last_message_id = latest_id
        WHERE id = conv_rec.id;

        UPDATE conversation_members AS cm
        SET unread_count = (
            SELECT COUNT(*)::integer
            FROM messages AS m
            WHERE m.conversation_id = conv_rec.id
              AND m.id > cm.last_read_message_id
              AND m.sender_id <> cm.user_id
        )
        WHERE cm.conversation_id = conv_rec.id;
    END LOOP;
END $$;

-- Expression partial index for public hot posts feed (matches literal status = 'approved' AND is_deleted = 0).
CREATE INDEX IF NOT EXISTS idx_posts_approved_hot_score
    ON posts (((like_count * 3 + comment_count * 2 + view_count)) DESC, created_at DESC)
    WHERE status = 'approved' AND is_deleted = 0;

-- Denormalize sender_id onto bot_task_outbox to avoid joining messages on every pending-count check.
ALTER TABLE bot_task_outbox
    ADD COLUMN IF NOT EXISTS sender_id BIGINT NOT NULL DEFAULT 0;

UPDATE bot_task_outbox AS task
SET sender_id = msg.sender_id
FROM messages AS msg
WHERE msg.id = task.message_id
  AND task.sender_id = 0;

CREATE INDEX IF NOT EXISTS idx_bot_outbox_sender_active
    ON bot_task_outbox (sender_id, message_id)
    WHERE status IN ('pending', 'published');

-- Prevent counter-only updates (view_count, like_count, comment_count) from mutating posts.updated_at.
DROP TRIGGER IF EXISTS trg_posts_updated_at ON posts;
CREATE TRIGGER trg_posts_updated_at BEFORE UPDATE ON posts
FOR EACH ROW
WHEN (
    OLD.content IS DISTINCT FROM NEW.content
    OR OLD.cover_image IS DISTINCT FROM NEW.cover_image
    OR OLD.status IS DISTINCT FROM NEW.status
    OR OLD.review_comment IS DISTINCT FROM NEW.review_comment
    OR OLD.reviewed_by IS DISTINCT FROM NEW.reviewed_by
    OR OLD.reviewed_at IS DISTINCT FROM NEW.reviewed_at
    OR OLD.is_deleted IS DISTINCT FROM NEW.is_deleted
)
EXECUTE FUNCTION shareo_touch_updated_at();
