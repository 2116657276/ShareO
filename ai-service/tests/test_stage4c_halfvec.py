"""Stage 4C tests: halfvec HNSW expression indexes and two-stage exact reranking."""

from __future__ import annotations

import os
import uuid
from datetime import datetime, timezone
from unittest.mock import AsyncMock

import numpy as np
import pytest
from pgvector import HalfVector, Vector

from app.config import settings
from app.core.pgvector import PostgresVectorDatabase
from app.core.vectorstore import ImageVectorStore, image_payload
from app.rag.vectorstore import TextVectorStore


@pytest.mark.asyncio
async def test_text_store_search_uses_halfvec_candidate_and_exact_rerank():
    database = AsyncMock()
    database.fetch_one.return_value = {"type_name": "vector(512)"}
    database.fetch_all.return_value = [
        {"post_id": 10, "chunk_id": "10:0", "chunk_text": "hello", "score": 0.95}
    ]
    store = TextVectorStore(database)

    assert await store.search([1.0] * 512, 0) == []
    database.fetch_all.assert_not_awaited()

    rows = await store.search([1.0] * 512, 10)
    assert rows == [{"post_id": 10, "chunk_id": "10:0", "chunk_text": "hello", "score": 0.95}]
    sql, params = database.fetch_all.call_args.args
    assert "WITH candidates AS" in sql
    assert "(embedding::halfvec(512)) <=>" in sql
    assert "ORDER BY embedding <=>" in sql
    assert isinstance(params[0], HalfVector)
    assert params[1] == 40  # max(10 * 3, 40)
    assert isinstance(params[2], Vector)
    assert isinstance(params[3], Vector)
    assert params[4] == 10
    assert database.fetch_all.call_args.kwargs == {}

    # When candidate_limit > 40, raise hnsw.ef_search locally so HNSW does not truncate at 40.
    await store.search([1.0] * 512, 20)
    assert database.fetch_all.call_args.kwargs == {"local_settings": [("hnsw.ef_search", "60")]}


@pytest.mark.asyncio
async def test_image_store_search_uses_halfvec_and_clean_revision_filter(monkeypatch):
    monkeypatch.setattr(settings, "image_backend", "rn50-onnx")
    database = AsyncMock()
    database.fetch_one.return_value = {"type_name": "vector(1024)"}
    database.fetch_all.return_value = []

    store_no_rev = ImageVectorStore(database, model_revision=None)
    assert await store_no_rev.search([1.0] * 1024, 0) == []
    database.fetch_all.assert_not_awaited()

    await store_no_rev.search([1.0] * 1024, 20)
    sql_no_rev, params_no_rev = database.fetch_all.call_args.args
    assert "(embedding::halfvec(1024)) <=>" in sql_no_rev
    assert "WHERE" not in sql_no_rev
    assert isinstance(params_no_rev[0], HalfVector)
    assert params_no_rev[1] == 60  # max(20 * 3, 40)
    assert params_no_rev[4] == 20
    assert database.fetch_all.call_args.kwargs == {"local_settings": [("hnsw.ef_search", "60")]}

    store_with_rev = ImageVectorStore(database, model_revision="rev-42")
    await store_with_rev.search([1.0] * 1024, 5)
    sql_with_rev, params_with_rev = database.fetch_all.call_args.args
    assert "WHERE model_revision = %s" in sql_with_rev
    assert "IS NULL OR" not in sql_with_rev
    assert params_with_rev[0] == "rev-42"
    assert isinstance(params_with_rev[1], HalfVector)
    assert params_with_rev[2] == 40
    assert params_with_rev[5] == 5
    assert database.fetch_all.call_args.kwargs == {
        "local_settings": [("hnsw.iterative_scan", "relaxed_order")]
    }

    await store_with_rev.search([1.0] * 1024, 20)
    assert database.fetch_all.call_args.kwargs == {
        "local_settings": [
            ("hnsw.ef_search", "60"),
            ("hnsw.iterative_scan", "relaxed_order"),
        ]
    }


@pytest.mark.integration
async def test_halfvec_hnsw_indexes_exist_and_rerank_ordering_is_exact(monkeypatch):
    url = os.getenv("SHAREO_TEST_AI_DATABASE_URL")
    if not url:
        pytest.skip("set SHAREO_TEST_AI_DATABASE_URL to run PostgreSQL/pgvector integration tests")

    database = PostgresVectorDatabase(url)
    await database.open()
    base_post_id = 10**10 + uuid.uuid4().int % 10**9
    now = datetime.now(timezone.utc)
    try:
        rows = await database.fetch_all(
            """
            SELECT indexname, indexdef
            FROM pg_indexes
            WHERE schemaname = 'ai'
            """
        )
        index_map = {str(r["indexname"]): str(r["indexdef"]) for r in rows}
        expected_halfvec = {
            "idx_ai_image_embeddings_embedding_halfvec",
            "idx_ai_post_chunk_embeddings_embedding_halfvec",
            "idx_ai_image_embeddings_rn50_embedding_halfvec",
            "idx_ai_image_embeddings_vit_int8_embedding_halfvec",
        }
        legacy_vector = {
            "idx_ai_image_embeddings_embedding",
            "idx_ai_post_chunk_embeddings_embedding",
            "idx_ai_image_embeddings_rn50_embedding",
            "idx_ai_image_embeddings_vit_int8_embedding",
        }
        assert expected_halfvec.issubset(index_map.keys())
        assert legacy_vector.isdisjoint(index_map.keys())
        for name in expected_halfvec:
            assert "halfvec_cosine_ops" in index_map[name]

        # Verify TextVectorStore two-stage rerank preserves exact FP32 cosine order.
        text_store = TextVectorStore(database)
        q = np.zeros(512, dtype=np.float32)
        q[0] = 1.0
        v_exact = q.copy()
        v_close = np.zeros(512, dtype=np.float32)
        v_close[0] = 0.9999
        v_close[1] = float(np.sqrt(1.0 - 0.9999**2))
        await text_store.replace_post(
            base_post_id,
            [
                {
                    "vector": v_close.tolist(),
                    "payload": {
                        "chunk_id": f"{base_post_id}:0",
                        "chunk_text": "close",
                        "model_name": "BAAI/bge-small-zh-v1.5",
                        "model_revision": "test-4c",
                        "source_content_hash": "h1",
                        "chunk_version": "v1",
                        "chunk_count": 2,
                        "created_at": now,
                    },
                },
                {
                    "vector": v_exact.tolist(),
                    "payload": {
                        "chunk_id": f"{base_post_id}:1",
                        "chunk_text": "exact",
                        "model_name": "BAAI/bge-small-zh-v1.5",
                        "model_revision": "test-4c",
                        "source_content_hash": "h1",
                        "chunk_version": "v1",
                        "chunk_count": 2,
                        "created_at": now,
                    },
                },
            ],
        )
        text_hits = await text_store.search(q.tolist(), 2)
        assert [h["chunk_id"] for h in text_hits] == [f"{base_post_id}:1", f"{base_post_id}:0"]
        assert text_hits[0]["score"] > text_hits[1]["score"]

        # Verify ImageVectorStore two-stage rerank + clean revision filter.
        monkeypatch.setattr(settings, "image_backend", "vit-int8-onnx")
        img_store = ImageVectorStore(database, model_revision="rev-4c-new")
        await img_store.upsert(
            [
                {
                    "image_id": base_post_id + 1,
                    "vector": v_exact.tolist(),
                    "payload": image_payload(
                        base_post_id, base_post_id + 1, "old.jpg", now, "rev-4c-old"
                    ),
                },
                {
                    "image_id": base_post_id + 2,
                    "vector": v_close.tolist(),
                    "payload": image_payload(
                        base_post_id, base_post_id + 2, "new.jpg", now, "rev-4c-new"
                    ),
                },
            ]
        )
        img_hits = await img_store.search(q.tolist(), 5)
        assert [h["image_id"] for h in img_hits] == [base_post_id + 2]

        # Verify HNSW ef_search + iterative_scan prevent silent truncation at 40 rows
        # when limit > 40 or when filtering by model_revision under forced HNSW scan.
        rng = np.random.default_rng(7)
        bulk_vecs = rng.normal(size=(200, 512)).astype(np.float32)
        bulk_vecs /= np.linalg.norm(bulk_vecs, axis=1, keepdims=True)
        bulk_points = [
            {
                "image_id": base_post_id + 100 + i,
                "vector": bulk_vecs[i].tolist(),
                "payload": image_payload(
                    base_post_id,
                    base_post_id + 100 + i,
                    f"bulk-{i}.jpg",
                    now,
                    "rev-4c-old" if i < 160 else "rev-4c-new",
                ),
            }
            for i in range(200)
        ]
        await img_store.upsert(bulk_points)

        # Unfiltered limit=60 with forced HNSW scan must not truncate to ef_search=40.
        rows_unfiltered = await database.fetch_all(
            """
            WITH candidates AS (
                SELECT image_id, post_id, object_key, created_at, embedding
                FROM ai.image_embeddings_vit_int8
                ORDER BY (embedding::halfvec(512)) <=> %s
                LIMIT %s
            )
            SELECT image_id, post_id, object_key, created_at, 1 - (embedding <=> %s) AS score
            FROM candidates
            ORDER BY embedding <=> %s
            LIMIT %s
            """,
            (HalfVector(q.tolist()), 180, Vector(q.tolist()), Vector(q.tolist()), 60),
            local_settings=[("enable_seqscan", "off"), ("hnsw.ef_search", "180")],
        )
        assert len(rows_unfiltered) == 60

        # Filtered limit=20 (41 matching rows out of 202) with forced HNSW scan + relaxed_order.
        rows_filtered = await database.fetch_all(
            """
            WITH candidates AS (
                SELECT image_id, post_id, object_key, created_at, embedding
                FROM ai.image_embeddings_vit_int8
                WHERE model_revision = %s
                ORDER BY (embedding::halfvec(512)) <=> %s
                LIMIT %s
            )
            SELECT image_id, post_id, object_key, created_at, 1 - (embedding <=> %s) AS score
            FROM candidates
            ORDER BY embedding <=> %s
            LIMIT %s
            """,
            ("rev-4c-new", HalfVector(q.tolist()), 60, Vector(q.tolist()), Vector(q.tolist()), 20),
            local_settings=[
                ("enable_seqscan", "off"),
                ("hnsw.ef_search", "60"),
                ("hnsw.iterative_scan", "relaxed_order"),
            ],
        )
        assert len(rows_filtered) == 20
        # Exercise actual store.search() paths with candidate_limit > 40 on real PG17.
        assert (
            len(await ImageVectorStore(database, model_revision=None).search(q.tolist(), 60)) == 60
        )
        assert len(await img_store.search(q.tolist(), 20)) == 20
    finally:
        await database.execute(
            "DELETE FROM ai.post_chunk_embeddings WHERE post_id = %s", (base_post_id,)
        )
        await database.execute(
            "DELETE FROM ai.image_embeddings_vit_int8 WHERE post_id = %s", (base_post_id,)
        )
        await database.close()
