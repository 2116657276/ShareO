-- Stage 4C: Replace full-precision vector HNSW indexes with halfvec expression
-- HNSW indexes (~50% smaller on 512d, ~67% smaller on 1024d) while preserving
-- full-precision vector(D) base columns for exact second-stage reranking.
--
-- Rollback: recreate idx_ai_*_embedding USING hnsw (embedding vector_cosine_ops)
-- and drop idx_ai_*_embedding_halfvec.

CREATE INDEX IF NOT EXISTS idx_ai_image_embeddings_embedding_halfvec
    ON ai.image_embeddings USING hnsw ((embedding::halfvec(512)) halfvec_cosine_ops);
DROP INDEX IF EXISTS ai.idx_ai_image_embeddings_embedding;

CREATE INDEX IF NOT EXISTS idx_ai_post_chunk_embeddings_embedding_halfvec
    ON ai.post_chunk_embeddings USING hnsw ((embedding::halfvec(512)) halfvec_cosine_ops);
DROP INDEX IF EXISTS ai.idx_ai_post_chunk_embeddings_embedding;

CREATE INDEX IF NOT EXISTS idx_ai_image_embeddings_rn50_embedding_halfvec
    ON ai.image_embeddings_rn50 USING hnsw ((embedding::halfvec(1024)) halfvec_cosine_ops);
DROP INDEX IF EXISTS ai.idx_ai_image_embeddings_rn50_embedding;

CREATE INDEX IF NOT EXISTS idx_ai_image_embeddings_vit_int8_embedding_halfvec
    ON ai.image_embeddings_vit_int8 USING hnsw ((embedding::halfvec(512)) halfvec_cosine_ops);
DROP INDEX IF EXISTS ai.idx_ai_image_embeddings_vit_int8_embedding;
