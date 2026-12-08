import asyncio
import contextlib
import os
import uuid

import pytest
from redis.asyncio import Redis

from app.core.pgvector import PostgresVectorDatabase
from app.core.vectorstore import ImageVectorStore, image_payload
from app.rag.vectorstore import TextVectorStore
from app.workers.consumer import StreamConsumer


@pytest.mark.integration
async def test_redis_stream_round_trip():
    redis_url = os.getenv("SHAREO_TEST_REDIS_URL")
    if not redis_url:
        pytest.skip("set SHAREO_TEST_REDIS_URL to run Redis integration tests")

    redis = Redis.from_url(redis_url, decode_responses=True)
    stream = "shareo:test:integration"
    try:
        message_id = await redis.xadd(stream, {"kind": "probe"})
        messages = await redis.xrange(stream, min=message_id, max=message_id)
        assert messages == [(message_id, {"kind": "probe"})]
    finally:
        await redis.delete(stream)
        await redis.aclose()


@pytest.mark.integration
async def test_pending_message_is_reclaimed_then_acked_after_retry_budget():
    redis_url = os.getenv("SHAREO_TEST_REDIS_URL")
    if not redis_url:
        pytest.skip("set SHAREO_TEST_REDIS_URL to run Redis integration tests")

    redis = Redis.from_url(redis_url, decode_responses=True)
    suffix = uuid.uuid4().hex
    stream = f"shareo:test:retry:{suffix}"
    group = f"workers:{suffix}"
    message_id = await redis.xadd(stream, {"kind": "failure"})
    await redis.xgroup_create(stream, group, id="0-0")
    delivered = await redis.xreadgroup(group, "old-worker", {stream: ">"}, count=1)
    fields = delivered[0][1][0][1]
    attempts = 0

    async def fail_handler(_message_id, _fields):
        nonlocal attempts
        attempts += 1
        raise RuntimeError("expected integration failure")

    old = StreamConsumer(redis, stream, group, "old-worker", min_idle_time_ms=0)
    replacement = StreamConsumer(redis, stream, group, "replacement", min_idle_time_ms=0)
    try:
        await old._process_message(fail_handler, message_id, fields)
        for _ in range(3):
            await replacement.reclaim_pending(fail_handler)
        assert attempts == 4
        assert await redis.xpending_range(stream, group, "-", "+", 10) == []
    finally:
        await redis.delete(stream)
        await redis.aclose()


@pytest.mark.integration
async def test_ownership_heartbeat_prevents_long_task_reclaim_without_changing_attempts():
    redis_url = os.getenv("SHAREO_TEST_REDIS_URL")
    if not redis_url:
        pytest.skip("set SHAREO_TEST_REDIS_URL to run Redis integration tests")

    redis = Redis.from_url(redis_url, decode_responses=True)
    suffix = uuid.uuid4().hex
    stream = f"shareo:test:heartbeat:{suffix}"
    group = f"workers:{suffix}"
    message_id = await redis.xadd(stream, {"kind": "long-running"})
    await redis.xgroup_create(stream, group, id="0-0")
    delivered = await redis.xreadgroup(group, "old-worker", {stream: ">"}, count=1)
    fields = delivered[0][1][0][1]
    handler_started = asyncio.Event()
    finish_handler = asyncio.Event()
    reclaimed: list[str] = []

    async def slow_handler(stream_id, _fields):
        handler_started.set()
        await finish_handler.wait()
        reclaimed.append(f"old:{stream_id}")

    async def replacement_handler(stream_id, _fields):
        reclaimed.append(f"replacement:{stream_id}")

    old = StreamConsumer(
        redis,
        stream,
        group,
        "old-worker",
        min_idle_time_ms=100,
        batch_size=1,
        ownership_heartbeat_ms=10,
    )
    replacement = StreamConsumer(
        redis,
        stream,
        group,
        "replacement",
        min_idle_time_ms=100,
        batch_size=1,
    )
    try:
        processing = asyncio.create_task(old._process_message(slow_handler, message_id, fields))
        await handler_started.wait()
        await asyncio.sleep(0.18)

        await replacement.reclaim_pending(replacement_handler)
        pending = await redis.xpending_range(stream, group, message_id, message_id, 1)
        assert reclaimed == []
        assert pending[0]["consumer"] == "old-worker"
        assert pending[0]["times_delivered"] == 1

        finish_handler.set()
        await processing

        assert reclaimed == [f"old:{message_id}"]
        assert await redis.xpending_range(stream, group, "-", "+", 10) == []
    finally:
        finish_handler.set()
        processing.cancel()
        with contextlib.suppress(asyncio.CancelledError):
            await processing
        await redis.delete(stream)
        await redis.aclose()


@pytest.mark.integration
async def test_stopped_heartbeat_leaves_message_available_for_natural_reclaim():
    redis_url = os.getenv("SHAREO_TEST_REDIS_URL")
    if not redis_url:
        pytest.skip("set SHAREO_TEST_REDIS_URL to run Redis integration tests")

    redis = Redis.from_url(redis_url, decode_responses=True)
    suffix = uuid.uuid4().hex
    stream = f"shareo:test:stop:{suffix}"
    group = f"workers:{suffix}"
    message_id = await redis.xadd(stream, {"kind": "interrupted"})
    await redis.xgroup_create(stream, group, id="0-0")
    delivered = await redis.xreadgroup(group, "old-worker", {stream: ">"}, count=1)
    fields = delivered[0][1][0][1]
    handler_started = asyncio.Event()
    never_finish = asyncio.Event()
    replacement_calls: list[str] = []

    async def interrupted_handler(_stream_id, _fields):
        handler_started.set()
        await never_finish.wait()

    async def replacement_handler(stream_id, _fields):
        replacement_calls.append(stream_id)

    old = StreamConsumer(
        redis,
        stream,
        group,
        "old-worker",
        min_idle_time_ms=100,
        batch_size=1,
        ownership_heartbeat_ms=10,
    )
    replacement = StreamConsumer(
        redis,
        stream,
        group,
        "replacement",
        min_idle_time_ms=100,
        batch_size=1,
    )
    try:
        processing = asyncio.create_task(
            old._process_message(interrupted_handler, message_id, fields)
        )
        await handler_started.wait()
        processing.cancel()
        with pytest.raises(asyncio.CancelledError):
            await processing

        pending = await redis.xpending_range(stream, group, message_id, message_id, 1)
        assert pending[0]["consumer"] == "old-worker"
        await asyncio.sleep(0.12)
        await replacement.reclaim_pending(replacement_handler)

        assert replacement_calls == [message_id]
        assert await redis.xpending_range(stream, group, "-", "+", 10) == []
    finally:
        never_finish.set()
        processing.cancel()
        with contextlib.suppress(asyncio.CancelledError):
            await processing
        await redis.delete(stream)
        await redis.aclose()


@pytest.mark.integration
async def test_text_pgvector_round_trip():
    database_url = os.getenv("SHAREO_TEST_AI_DATABASE_URL")
    if not database_url:
        pytest.skip("set SHAREO_TEST_AI_DATABASE_URL to run PostgreSQL/pgvector integration tests")
    database = PostgresVectorDatabase(database_url)
    store = TextVectorStore(database)
    vector = [1.0 / (512**0.5)] * 512
    opened = False
    try:
        await database.open()
        opened = True
        await store.ensure_collection()
        await store.replace_post(
            7,
            [
                {
                    "chunk_id": "7:0",
                    "vector": vector,
                    "payload": {
                        "post_id": 7,
                        "chunk_id": "7:0",
                        "chunk_text": "夜景使用三脚架。",
                        "model_name": "BAAI/bge-small-zh-v1.5",
                        "created_at": "2026-01-01",
                    },
                }
            ],
        )
        results = await store.search(vector, 5)
        assert results[0]["chunk_id"] == "7:0"
        await store.delete_post(7)
        assert await store.search(vector, 5) == []
    finally:
        if opened:
            await database.execute("DELETE FROM ai.post_chunk_embeddings WHERE post_id = %s", (7,))
        await database.close()


@pytest.mark.integration
async def test_image_pgvector_upsert_search_replace_and_delete():
    database_url = os.getenv("SHAREO_TEST_AI_DATABASE_URL")
    if not database_url:
        pytest.skip("set SHAREO_TEST_AI_DATABASE_URL to run PostgreSQL/pgvector integration tests")
    database = PostgresVectorDatabase(database_url)
    store = ImageVectorStore(database)
    vector = [1.0 / (512**0.5)] * 512
    opened = False
    try:
        await database.open()
        opened = True
        await store.ensure_collection()
        await store.upsert(
            [
                {
                    "image_id": 7001,
                    "vector": vector,
                    "payload": image_payload(
                        70,
                        7001,
                        "posts/original/2026/08/11/7001.jpg",
                        "2026-01-01",
                        "integration",
                    ),
                }
            ]
        )
        first = await store.search(vector, 5)
        assert first and first[0]["image_id"] == 7001
        await store.upsert(
            [
                {
                    "image_id": 7001,
                    "vector": vector,
                    "payload": image_payload(
                        71,
                        7001,
                        "posts/original/2026/08/11/7001-replaced.jpg",
                        "2026-01-02",
                        "integration-v2",
                    ),
                }
            ]
        )
        metadata = await store.metadata()
        assert metadata["dimension"] == 512 and metadata["points_count"] == 1
        assert (await store.inventory())[0]["post_id"] == 71
        await store.delete_post(71)
        assert await store.search(vector, 5) == []
    finally:
        if opened:
            await database.execute("DELETE FROM ai.image_embeddings WHERE image_id = %s", (7001,))
        await database.close()


@pytest.mark.integration
async def test_image_backends_keep_vectors_separate_and_replace_atomically(monkeypatch):
    from datetime import datetime, timezone

    from psycopg.errors import DataException

    from app.config import settings

    url = os.getenv("SHAREO_TEST_AI_DATABASE_URL")
    if not url:
        pytest.skip("set SHAREO_TEST_AI_DATABASE_URL to run PostgreSQL/pgvector integration tests")
    database = PostgresVectorDatabase(url)
    baseline = ImageVectorStore(database)
    monkeypatch.setattr(settings, "image_backend", "rn50-onnx")
    candidate = ImageVectorStore(database, model_revision="rn50-current")
    different_revision = ImageVectorStore(database, model_revision="rn50-other")
    post_id = 10**10 + uuid.uuid4().int % 10**9
    now = datetime.now(timezone.utc)

    def point(image_id, dimension, revision):
        return {
            "image_id": image_id,
            "vector": [1.0] + [0.0] * (dimension - 1),
            "payload": image_payload(post_id, image_id, str(image_id), now, revision),
        }

    old = point(post_id, 512, "vit-current")
    new = point(post_id, 1024, "rn50-current")
    await database.open()
    try:
        await baseline.upsert([old])
        await candidate.upsert([new], replace_post=post_id)
        assert (await baseline.search(old["vector"], 1))[0]["image_id"] == post_id
        assert (await candidate.search(new["vector"], 1))[0]["image_id"] == post_id
        assert await different_revision.search(new["vector"], 1) == []

        with pytest.raises(DataException):
            await candidate.upsert([point(post_id + 1, 512, "rn50-current")], replace_post=post_id)
        assert (await candidate.search(new["vector"], 1))[0]["image_id"] == post_id
    finally:
        await candidate.delete_post(post_id)
        await baseline.delete_post(post_id)
        await database.close()
