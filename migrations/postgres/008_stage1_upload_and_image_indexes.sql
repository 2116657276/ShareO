-- Covering index for IsApprovedImage fallback lookup on post_images.
CREATE INDEX IF NOT EXISTS idx_post_images_url
    ON post_images (image_url) INCLUDE (post_id);

-- Durable cleanup queue for expired or unregistered upload objects.
CREATE TABLE IF NOT EXISTS upload_cleanup_tasks (
    id BIGSERIAL PRIMARY KEY,
    object_key VARCHAR(500) NOT NULL UNIQUE,
    status VARCHAR(20) NOT NULL DEFAULT 'pending',
    attempts INTEGER NOT NULL DEFAULT 0,
    next_retry_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    last_error TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE INDEX IF NOT EXISTS idx_upload_cleanup_tasks_due
    ON upload_cleanup_tasks (next_retry_at, id)
    WHERE status = 'pending';
