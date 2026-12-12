-- Stage 3.3: Persistent Bot outbox terminal states and per-conversation ordering.
-- Keeps bot_replies untouched as the durable idempotency table.

ALTER TABLE bot_task_outbox
    ADD COLUMN IF NOT EXISTS completed_at TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS terminal_reason TEXT NOT NULL DEFAULT '';

-- Expand status CHECK constraint to cover terminal outcomes:
--   pending   : awaiting Redis Stream publication
--   published : published to Redis Stream, awaiting reply/drop
--   replied   : Bot reply committed in bot_replies
--   dropped   : permanently invalid/discarded task (will never block later tasks)
ALTER TABLE bot_task_outbox
    DROP CONSTRAINT IF EXISTS bot_task_outbox_status_check;

ALTER TABLE bot_task_outbox
    ADD CONSTRAINT bot_task_outbox_status_check
    CHECK (status IN ('pending', 'published', 'replied', 'dropped'));

-- Backfill already-replied outbox rows so predecessor ordering checks stay accurate.
UPDATE bot_task_outbox AS bto
SET status = 'replied',
    completed_at = COALESCE(bto.completed_at, NOW())
WHERE bto.status IN ('pending', 'published')
  AND EXISTS (
      SELECT 1 FROM bot_replies AS br WHERE br.source_message_id = bto.message_id
  );

-- Fast per-conversation predecessor check for active tasks.
CREATE INDEX IF NOT EXISTS idx_bot_outbox_conv_active
    ON bot_task_outbox (conversation_id, message_id ASC)
    WHERE status IN ('pending', 'published');

-- Fast retention cleanup scan for terminal rows only (bot_replies is never pruned).
CREATE INDEX IF NOT EXISTS idx_bot_outbox_terminal_completed
    ON bot_task_outbox (completed_at)
    WHERE status IN ('replied', 'dropped');
