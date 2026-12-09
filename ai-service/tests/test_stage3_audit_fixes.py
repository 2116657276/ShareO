"""Regression tests for the 5 Stage 3 audit bug fixes."""

from __future__ import annotations

import asyncio
import hashlib
import json
import threading
from io import BytesIO
from types import SimpleNamespace
from unittest.mock import AsyncMock

import httpx
import numpy as np
import pytest
from PIL import Image

from app.agent.tools import AgentToolRuntime
from app.commands.reconcile_index import build_text_desired_entry, calculate_text_diff
from app.core.query_cache import QueryEmbeddingCache
from app.core.scheduler import FairInferenceScheduler, SchedulerOverloadedError
from app.rag.embedding import TextEmbedder
from app.rag.pipeline import RAGPipeline
from app.workers.bot import BotTaskHandler
from app.workers.consumer import (
    OWNERSHIP_ACK_SCRIPT,
    OWNERSHIP_RENEW_SCRIPT,
    DeferTaskError,
    StreamConsumer,
)
from app.workers.indexer import ImageIndexer


class _InMemoryStreamRedis:
    """Deterministic Redis Stream double with optional ownership heartbeat tracking."""

    def __init__(self, messages: list[tuple[str, dict[str, str]]]) -> None:
        self.queue = list(messages)
        self.acked: list[str] = []
        self.pending: dict[str, str] = {}
        self.renewals: dict[str, int] = {}

    async def xgroup_create(self, *_args, **_kwargs):
        return True

    async def xautoclaim(self, *_args, **_kwargs):
        return ("0-0", [], [])

    async def xreadgroup(self, _group, consumer, _streams, count=1, block=1000):
        if not self.queue:
            await asyncio.sleep(0.01)
            return []
        batch = []
        for _ in range(min(count, len(self.queue))):
            msg_id, fields = self.queue.pop(0)
            self.pending[msg_id] = consumer
            batch.append((msg_id, fields))
        return [("shareo:stream:bot_tasks", batch)]

    async def xack(self, _stream, _group, msg_id):
        self.pending.pop(msg_id, None)
        self.acked.append(msg_id)
        return 1

    async def eval(self, script, _numkeys, _stream, _group, msg_id, _consumer):
        if script == OWNERSHIP_RENEW_SCRIPT:
            self.renewals[msg_id] = self.renewals.get(msg_id, 0) + 1
            return 1
        if script == OWNERSHIP_ACK_SCRIPT:
            self.pending.pop(msg_id, None)
            self.acked.append(msg_id)
            return 1
        return 0

    async def xpending_range(self, *_args, **_kwargs):
        return [{"times_delivered": 1}]


async def test_single_conversation_burst_does_not_starve_other_conversations() -> None:
    """4 queued messages in conv 1 (with msg 1 blocked) must not starve conv 2/3."""
    messages = [
        ("1-0", {"conversation_id": "1", "message_id": "101"}),
        ("2-0", {"conversation_id": "1", "message_id": "102"}),
        ("3-0", {"conversation_id": "1", "message_id": "103"}),
        ("4-0", {"conversation_id": "1", "message_id": "104"}),
        ("5-0", {"conversation_id": "2", "message_id": "201"}),
        ("6-0", {"conversation_id": "3", "message_id": "301"}),
    ]
    redis = _InMemoryStreamRedis(messages)
    consumer = StreamConsumer(
        redis,
        "shareo:stream:bot_tasks",
        "ai-workers",
        "worker-fair",
        max_concurrency=4,
        partition_key="conversation_id",
        max_inflight_per_partition=1,
        ownership_heartbeat_ms=20,
        min_idle_time_ms=500,
        reclaim_interval_ms=60_000,
        drain_timeout_seconds=2.0,
    )

    conv1_release = asyncio.Event()
    other_convs_done = asyncio.Event()
    all_done = asyncio.Event()
    completed_by_conv: dict[str, list[str]] = {}
    inflight_conv1 = 0
    max_inflight_conv1 = 0

    async def handler(_msg_id: str, fields: dict[str, str]) -> None:
        nonlocal inflight_conv1, max_inflight_conv1
        cid = fields["conversation_id"]
        mid = fields["message_id"]
        if cid == "1":
            inflight_conv1 += 1
            max_inflight_conv1 = max(max_inflight_conv1, inflight_conv1)
            try:
                if mid == "101":
                    await conv1_release.wait()
                else:
                    await asyncio.sleep(0.005)
                completed_by_conv.setdefault(cid, []).append(mid)
            finally:
                inflight_conv1 -= 1
        else:
            completed_by_conv.setdefault(cid, []).append(mid)
            if "2" in completed_by_conv and "3" in completed_by_conv:
                other_convs_done.set()
        if sum(len(v) for v in completed_by_conv.values()) >= len(messages):
            all_done.set()

    run_task = asyncio.create_task(consumer.run(handler))
    try:
        # Conv 2 and Conv 3 MUST finish while Conv 1 msg 101 is still blocked!
        await asyncio.wait_for(other_convs_done.wait(), timeout=1.5)
        assert completed_by_conv.get("2") == ["201"]
        assert completed_by_conv.get("3") == ["301"]
        assert completed_by_conv.get("1") is None

        # Wait briefly so queued conv 1 messages also emit ownership heartbeats.
        await asyncio.sleep(0.04)
        assert redis.renewals.get("2-0", 0) >= 1
        assert redis.renewals.get("3-0", 0) >= 1

        # Release conv 1 msg 101 and verify strict serial order for conv 1.
        conv1_release.set()
        await asyncio.wait_for(all_done.wait(), timeout=2.0)
    finally:
        consumer.stop()
        await asyncio.wait_for(run_task, timeout=2.0)

    assert completed_by_conv["1"] == ["101", "102", "103", "104"]
    assert max_inflight_conv1 == 1
    assert len(redis.acked) == len(messages)


async def test_reclaim_pending_advances_xautoclaim_cursor_past_deferred_head() -> None:
    """reclaim_pending must follow next_start_id so a deferred head never blocks later entries."""
    redis = AsyncMock()
    seen_start_ids: list[str] = []

    async def fake_xautoclaim(_stream, _group, _consumer, *, min_idle_time, start_id, count):
        _ = (min_idle_time, count)
        seen_start_ids.append(start_id)
        if start_id == "0-0":
            return ("2-0", [("1-0", {"conversation_id": "1", "message_id": "10"})], [])
        if start_id == "2-0":
            return ("0-0", [("2-0", {"conversation_id": "2", "message_id": "20"})], [])
        return ("0-0", [], [])

    redis.xautoclaim.side_effect = fake_xautoclaim
    consumer = StreamConsumer(
        redis,
        "shareo:stream:bot_tasks",
        "ai-workers",
        "worker-cursor",
        max_concurrency=4,
        partition_key="conversation_id",
        max_inflight_per_partition=1,
    )

    handled: list[str] = []

    async def handler(msg_id: str, _fields: dict[str, str]) -> None:
        handled.append(msg_id)
        if msg_id == "1-0":
            raise DeferTaskError("predecessor still pending")

    await consumer.reclaim_pending(handler)
    if consumer._in_flight:
        await asyncio.gather(*list(consumer._in_flight))

    assert seen_start_ids == ["0-0", "2-0"]
    assert set(handled) == {"1-0", "2-0"}
    # 1-0 was deferred (not ACKed); 2-0 succeeded (ACKed).
    redis.xack.assert_awaited_once_with("shareo:stream:bot_tasks", "ai-workers", "2-0")


async def test_order_pending_reclaims_never_trigger_fallback_or_dead_letter() -> None:
    """409 + X-ShareO-Retry-Reason: order_pending must raise DeferTaskError and never fallback."""

    def go_transport(request: httpx.Request) -> httpx.Response:
        if request.url.path == "/internal/bot/tasks/202":
            return httpx.Response(
                409,
                headers={"X-ShareO-Retry-Reason": "order_pending"},
                json={"code": 1007, "message": "前序 Bot 消息仍在处理中"},
            )
        if request.url.path == "/internal/bot/reply":
            return httpx.Response(
                409,
                headers={"X-ShareO-Retry-Reason": "order_pending"},
                json={"code": 1007, "message": "前序 Bot 消息仍在处理中"},
            )
        return httpx.Response(404)

    async with httpx.AsyncClient(transport=httpx.MockTransport(go_transport)) as client:
        bot = BotTaskHandler(
            client,
            pipeline=None,
            go_base_url="http://go.test",
            internal_token="tok",
        )
        # Direct call raises DeferTaskError on _fetch_task.
        with pytest.raises(DeferTaskError):
            await bot("2-0", {"message_id": "202", "conversation_id": "11"})
        # Direct _reply also raises DeferTaskError.
        with pytest.raises(DeferTaskError):
            await bot._reply(202, 11, "answer", [])

        # StreamConsumer repeated reclaims (even with times_delivered=10 > max_retries+1)
        # MUST NOT invoke dead_letter_handler and MUST NOT ACK.
        redis = AsyncMock()
        redis.xpending_range.return_value = [{"times_delivered": 10}]
        dead_letter = AsyncMock()
        consumer = StreamConsumer(
            redis,
            "shareo:stream:bot_tasks",
            "ai-workers",
            "worker-bot",
            max_retries=3,
            dead_letter_handler=dead_letter,
        )
        for _ in range(6):
            await consumer._process_message(
                bot, "2-0", {"message_id": "202", "conversation_id": "11"}
            )

        dead_letter.assert_not_awaited()
        redis.xack.assert_not_awaited()


async def test_rag_and_agent_use_online_scheduler_and_drain_waits_for_detached_threads() -> None:
    """RAGPipeline & AgentToolRuntime must use online priority; scheduler.drain() waits for threads."""
    from app import main as app_main

    assert app_main.rag_pipeline.scheduler is app_main.inference_scheduler
    assert app_main.agent_tool_runtime.scheduler is app_main.inference_scheduler

    scheduler = FairInferenceScheduler(
        max_exec=1, max_queue=16, max_pending_bytes=1024 * 1024, aging_interval_seconds=10.0
    )
    order: list[str] = []
    gate = threading.Event()

    def blocker() -> None:
        gate.wait(timeout=2.0)
        order.append("blocker")

    class FakeTextEmbedder:
        def embed_query(self, query: str) -> list[float]:
            order.append(f"text:{query}")
            return [0.1] * 512

    class FakeImageEmbedder:
        def encode_text(self, query: str) -> list[float]:
            order.append(f"image:{query}")
            return [0.2] * 512

    text_store = SimpleNamespace(search=AsyncMock(return_value=[]))
    image_store = SimpleNamespace(search=AsyncMock(return_value=[]))
    provider = SimpleNamespace(configured=True, complete=AsyncMock())

    rag = RAGPipeline(FakeTextEmbedder(), text_store, provider, scheduler=scheduler)
    async with httpx.AsyncClient(
        transport=httpx.MockTransport(lambda _req: httpx.Response(200, json={"data": {"items": []}}))
    ) as client:
        agent_tools = AgentToolRuntime(
            client,
            FakeTextEmbedder(),
            text_store,
            FakeImageEmbedder(),
            image_store,
            go_base_url="http://go.test",
            internal_token="tok",
            scheduler=scheduler,
        )

        t_block = asyncio.create_task(scheduler.run(blocker, priority="online"))
        await asyncio.sleep(0.02)
        t_bg = asyncio.create_task(
            scheduler.run(lambda: order.append("bg"), priority="background")
        )
        await asyncio.sleep(0.01)
        t_rag = asyncio.create_task(rag.answer("rag-q"))
        t_agent_txt = asyncio.create_task(
            agent_tools.execute("semantic_search_posts", {"query": "agent-txt", "limit": 3})
        )
        t_agent_img = asyncio.create_task(
            agent_tools.execute("search_images", {"query": "agent-img", "limit": 3})
        )
        await asyncio.sleep(0.01)
        gate.set()
        await asyncio.gather(t_block, t_bg, t_rag, t_agent_txt, t_agent_img)

    # All online calls (RAG + Agent text + Agent image) MUST run before background!
    bg_idx = order.index("bg")
    assert order.index("text:rag-q") < bg_idx
    assert order.index("text:agent-txt") < bg_idx
    assert order.index("image:agent-img") < bg_idx

    # Verify drain() waits for a caller-cancelled detached inference thread.
    started = threading.Event()
    finish = threading.Event()

    def detached_job() -> None:
        started.set()
        finish.wait(timeout=2.0)

    t_cancel = asyncio.create_task(scheduler.run(detached_job, priority="online"))
    await asyncio.to_thread(started.wait, 2.0)
    t_cancel.cancel()
    with pytest.raises(asyncio.CancelledError):
        await t_cancel

    drain_task = asyncio.create_task(scheduler.drain())
    await asyncio.sleep(0.02)
    assert not drain_task.done()
    finish.set()
    await asyncio.wait_for(drain_task, timeout=2.0)
    assert scheduler.active_exec == 0


def test_text_embedder_revision_deterministic_at_init_and_reconcile_no_false_rebuild(
    tmp_path, monkeypatch
) -> None:
    """TextEmbedder.revision must be identical before and after _load(), avoiding reconcile false positives."""
    bundle = tmp_path / "bge-bundle"
    bundle.mkdir()
    (bundle / "model_optimized.onnx").write_bytes(b"fake-onnx")
    (bundle / "tokenizer.json").write_text("{}", encoding="utf-8")
    manifest_bytes = json.dumps(
        {
            "files": {
                "model_optimized.onnx": hashlib.sha256(b"fake-onnx").hexdigest(),
                "tokenizer.json": hashlib.sha256(b"{}").hexdigest(),
            }
        }
    ).encode("utf-8")
    (bundle / "manifest.json").write_bytes(manifest_bytes)
    expected_rev = hashlib.sha256(manifest_bytes).hexdigest()

    cache = QueryEmbeddingCache(max_entries=16, max_bytes=1024 * 1024)
    embedder = TextEmbedder(
        model_name="BAAI/bge-small-zh-v1.5",
        artifact_dir=str(bundle),
        query_cache=cache,
    )
    # Deterministic BEFORE _load()!
    assert not embedder.loaded
    assert embedder.revision == expected_rev

    # Reconcile using cold-started TextEmbedder.revision reports 0 false rebuilds.
    desired_entry = build_text_desired_entry(1, "测试内容", target_size=200, overlap=20)
    assert desired_entry is not None
    inventory = [
        {
            "post_id": 1,
            "chunk_id": "1:0",
            "model_name": embedder.model_name,
            "model_revision": expected_rev,
            "source_content_hash": desired_entry["source_content_hash"],
            "chunk_version": desired_entry["chunk_version"],
            "chunk_count": desired_entry["chunk_count"],
        }
    ]
    repair, stale = calculate_text_diff(
        {1: desired_entry},
        inventory,
        embedder.model_name,
        model_revision=embedder.revision,
    )
    assert repair == []
    assert stale == []

    # Mock OnnxTextModel so _load() runs without needing real weights; verify revision stays constant
    # and query cache hits on second embed_query call.
    calls = 0

    class FakeOnnxTextModel:
        def __init__(self, **_kwargs):
            self.manifest_revision = expected_rev

        def query_embed(self, queries):
            nonlocal calls
            calls += 1
            return iter([np.ones(512, dtype=np.float32) for _ in queries])

    monkeypatch.setattr("app.rag.embedding.OnnxTextModel", FakeOnnxTextModel)
    v1 = embedder.embed_query("海边日落")
    assert embedder.revision == expected_rev
    v2 = embedder.embed_query("  海边日落  ")
    assert calls == 1
    assert np.allclose(v1, v2)

    # Without manifest.json, falls back stably to model_name.
    no_manifest = tmp_path / "no-manifest"
    no_manifest.mkdir()
    embedder_fallback = TextEmbedder(
        model_name="BAAI/bge-small-zh-v1.5",
        artifact_dir=str(no_manifest),
        cache_dir=str(no_manifest),
    )
    assert embedder_fallback.revision == "BAAI/bge-small-zh-v1.5"


async def test_image_indexer_splits_over_budget_microbatch_and_admits_single_large_image_when_idle() -> (
    None
):
    """Multi-image batch exceeding budget shrinks to batch=1; single large image passes when idle."""
    buf = BytesIO()
    Image.new("RGB", (64, 64), color=(80, 90, 100)).save(buf, format="JPEG")
    base_jpeg = buf.getvalue()
    # Pad JPEG trailing bytes (valid JPEG decoders ignore bytes after EOI) to control exact byte size.
    medium_img = base_jpeg + b"\x00" * (7000 - len(base_jpeg))  # 7 KB
    large_img = base_jpeg + b"\x00" * (12000 - len(base_jpeg))  # 12 KB (> 10 KB budget!)

    def go_transport(request: httpx.Request) -> httpx.Response:
        if request.url.path == "/internal/posts/55/index-payload":
            return httpx.Response(
                200,
                json={
                    "data": {
                        "post_id": 55,
                        "content": "大图测试",
                        "created_at": "2026-12-09T00:00:00Z",
                        "images": [
                            {
                                "image_id": 1,
                                "object_key": "posts/original/2026/12/09/a.jpg",
                                "image_url": "/api/v1/images/posts/original/2026/12/09/a.jpg",
                                "created_at": "2026-12-09T00:00:00Z",
                            },
                            {
                                "image_id": 2,
                                "object_key": "posts/original/2026/12/09/b.jpg",
                                "image_url": "/api/v1/images/posts/original/2026/12/09/b.jpg",
                                "created_at": "2026-12-09T00:00:00Z",
                            },
                        ],
                    }
                },
            )
        if request.url.path == "/internal/posts/56/index-payload":
            return httpx.Response(
                200,
                json={
                    "data": {
                        "post_id": 56,
                        "content": "单张超预算大图",
                        "created_at": "2026-12-09T00:00:00Z",
                        "images": [
                            {
                                "image_id": 3,
                                "object_key": "posts/original/2026/12/09/huge.jpg",
                                "image_url": "/api/v1/images/posts/original/2026/12/09/huge.jpg",
                                "created_at": "2026-12-09T00:00:00Z",
                            }
                        ],
                    }
                },
            )
        if request.url.path.endswith("/a.jpg") or request.url.path.endswith("/b.jpg"):
            return httpx.Response(200, content=medium_img)
        if request.url.path.endswith("/huge.jpg"):
            return httpx.Response(200, content=large_img)
        return httpx.Response(404)

    encoded_batch_sizes: list[int] = []

    class FakeEmbedder:
        revision = "rev-test"

        def encode_images(self, images):
            encoded_batch_sizes.append(len(images))
            return [[0.5] * 1024 for _ in images]

    store = SimpleNamespace(upsert=AsyncMock(), delete_post=AsyncMock())
    # Set max_pending_bytes to 10 KB:
    # - Post 55 has 2x 7 KB = 14 KB > 10 KB -> must auto-split into [1, 1]!
    # - Post 56 has 1x 12 KB > 10 KB -> must pass when scheduler is idle!
    scheduler = FairInferenceScheduler(max_exec=1, max_queue=4, max_pending_bytes=10_000)

    async with httpx.AsyncClient(transport=httpx.MockTransport(go_transport)) as client:
        indexer = ImageIndexer(
            client,
            FakeEmbedder(),
            store,
            go_base_url="http://go.test",
            internal_token="tok",
            scheduler=scheduler,
        )
        await indexer.handle("1-0", {"action": "upsert", "post_id": "55"})
        await indexer.handle("2-0", {"action": "upsert", "post_id": "56"})

    assert encoded_batch_sizes == [1, 1, 1]
    assert store.upsert.await_count == 2

    # When scheduler is BUSY, an oversized payload must still be rejected with SchedulerOverloadedError.
    gate = threading.Event()
    t_busy = asyncio.create_task(
        scheduler.run(lambda: gate.wait(timeout=2.0), priority="online", payload_bytes=100)
    )
    await asyncio.sleep(0.02)
    with pytest.raises(SchedulerOverloadedError):
        await scheduler.run(
            lambda: None,
            priority="background",
            payload_bytes=12_000,
            allow_oversize_when_idle=True,
        )

    # ImageIndexer translates SchedulerOverloadedError -> DeferTaskError so StreamConsumer
    # keeps the post pending without retry penalty or dead-lettering even after repeated collisions.
    async with httpx.AsyncClient(transport=httpx.MockTransport(go_transport)) as client:
        indexer = ImageIndexer(
            client,
            FakeEmbedder(),
            store,
            go_base_url="http://go.test",
            internal_token="tok",
            scheduler=scheduler,
        )
        redis = AsyncMock()
        redis.xpending_range.return_value = [{"times_delivered": 10}]
        dead_letter = AsyncMock()
        consumer = StreamConsumer(
            redis,
            "shareo:stream:index_post",
            "ai-workers",
            "worker-index",
            max_retries=3,
            dead_letter_handler=dead_letter,
        )
        for _ in range(5):
            await consumer._process_message(
                indexer.handle, "3-0", {"action": "upsert", "post_id": "56"}
            )
        dead_letter.assert_not_awaited()
        redis.xack.assert_not_awaited()
    gate.set()
    await t_busy

    # While an idle-admitted oversize image is executing, online queries must queue cleanly
    # (not fail with 429), while another background payload is still rejected by byte budget.
    oversize_started = threading.Event()
    oversize_release = threading.Event()

    def slow_oversize() -> str:
        oversize_started.set()
        oversize_release.wait(timeout=2.0)
        return "oversize-done"

    t_oversize = asyncio.create_task(
        scheduler.run(
            slow_oversize,
            priority="background",
            payload_bytes=12_000,
            allow_oversize_when_idle=True,
        )
    )
    await asyncio.to_thread(oversize_started.wait, 2.0)

    t_online = asyncio.create_task(
        scheduler.run(lambda: "online-ok", priority="online", payload_bytes=200)
    )
    await asyncio.sleep(0.02)
    assert not t_online.done()

    with pytest.raises(SchedulerOverloadedError):
        await scheduler.run(lambda: None, priority="background", payload_bytes=200)

    oversize_release.set()
    assert await t_oversize == "oversize-done"
    assert await t_online == "online-ok"
    assert scheduler.pending_bytes == 0


async def test_stream_consumer_multi_inflight_per_partition_avoids_lock_order_deadlock() -> None:
    """max_inflight_per_partition > 1 must never deadlock when partition_sem and slots contend."""
    messages = [
        ("1-0", {"conversation_id": "1", "message_id": "101"}),
        ("2-0", {"conversation_id": "1", "message_id": "102"}),
        ("3-0", {"conversation_id": "1", "message_id": "103"}),
        ("4-0", {"conversation_id": "1", "message_id": "104"}),
        ("5-0", {"conversation_id": "2", "message_id": "201"}),
    ]
    redis = _InMemoryStreamRedis(messages)
    # Delay ownership renewal for 1-0 and 2-0 so 3-0/4-0 race ahead to partition_sem.
    orig_eval = redis.eval

    async def skewed_eval(script, numkeys, stream, group, msg_id, consumer_name):
        if script == OWNERSHIP_RENEW_SCRIPT and msg_id in {"1-0", "2-0"}:
            await asyncio.sleep(0.03)
        return await orig_eval(script, numkeys, stream, group, msg_id, consumer_name)

    redis.eval = skewed_eval
    consumer = StreamConsumer(
        redis,
        "shareo:stream:bot_tasks",
        "ai-workers",
        "worker-multi",
        max_concurrency=3,
        partition_key="conversation_id",
        max_inflight_per_partition=2,
        ownership_heartbeat_ms=50,
        min_idle_time_ms=500,
        reclaim_interval_ms=60_000,
        drain_timeout_seconds=2.0,
    )

    completed: list[str] = []
    all_done = asyncio.Event()

    async def handler(msg_id: str, _fields: dict[str, str]) -> None:
        await asyncio.sleep(0.01)
        completed.append(msg_id)
        if len(completed) >= len(messages):
            all_done.set()

    run_task = asyncio.create_task(consumer.run(handler))
    try:
        await asyncio.wait_for(all_done.wait(), timeout=2.0)
    finally:
        consumer.stop()
        await asyncio.wait_for(run_task, timeout=2.0)

    assert set(completed) == {msg_id for msg_id, _ in messages}
    assert len(redis.acked) == len(messages)
