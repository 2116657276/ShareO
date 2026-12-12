-- Backward-compatible text chunk fingerprint metadata for accurate reconciliation.
ALTER TABLE ai.post_chunk_embeddings
    ADD COLUMN IF NOT EXISTS source_content_hash VARCHAR(64) NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS chunk_version VARCHAR(64) NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS model_revision VARCHAR(255) NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS chunk_count INTEGER NOT NULL DEFAULT 0;
