-- Each image encoder uses a separate vector space.
CREATE TABLE IF NOT EXISTS ai.image_embeddings_rn50 (
    image_id BIGINT PRIMARY KEY,
    post_id BIGINT NOT NULL,
    object_key VARCHAR(500) NOT NULL,
    created_at TIMESTAMPTZ NOT NULL,
    model_revision VARCHAR(255) NOT NULL DEFAULT '',
    embedding vector(1024) NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_ai_image_embeddings_rn50_post ON ai.image_embeddings_rn50(post_id);
DO $$
BEGIN
    IF to_regclass('ai.idx_ai_image_embeddings_rn50_embedding_halfvec') IS NULL THEN
        CREATE INDEX IF NOT EXISTS idx_ai_image_embeddings_rn50_embedding
            ON ai.image_embeddings_rn50 USING hnsw (embedding vector_cosine_ops);
    END IF;
END $$;

CREATE TABLE IF NOT EXISTS ai.image_embeddings_vit_int8 (
    image_id BIGINT PRIMARY KEY,
    post_id BIGINT NOT NULL,
    object_key VARCHAR(500) NOT NULL,
    created_at TIMESTAMPTZ NOT NULL,
    model_revision VARCHAR(255) NOT NULL DEFAULT '',
    embedding vector(512) NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_ai_image_embeddings_vit_int8_post ON ai.image_embeddings_vit_int8(post_id);
DO $$
BEGIN
    IF to_regclass('ai.idx_ai_image_embeddings_vit_int8_embedding_halfvec') IS NULL THEN
        CREATE INDEX IF NOT EXISTS idx_ai_image_embeddings_vit_int8_embedding
            ON ai.image_embeddings_vit_int8 USING hnsw (embedding vector_cosine_ops);
    END IF;
END $$;
