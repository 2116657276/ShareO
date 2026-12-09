"""Unit tests for Stage 3.2: query embedding cache, fair scheduler, dynamic ONNX, and indexer."""

from __future__ import annotations

import asyncio
import hashlib
import json
import threading
from io import BytesIO
from types import SimpleNamespace
from unittest.mock import AsyncMock, MagicMock

import httpx
import numpy as np
import pytest
from PIL import Image

from app.core.onnx_image import OnnxImageEncoder
from app.core.query_cache import QueryEmbeddingCache
from app.core.scheduler import FairInferenceScheduler, SchedulerOverloadedError
from app.workers.indexer import (
    ImageIndexer,
    decode_image_for_indexing,
    preferred_medium_image_url,
)


def test_query_embedding_cache_keys_normalization_and_byte_bounds():
    cache = QueryEmbeddingCache(max_entries=10, max_bytes=1200)
    vec = [1.0] * 64
    cache.put(
        backend="rn50-onnx", revision="rev1", preprocess_ver="v2", query="  黑猫  ", vector=vec
    )

    # Normalized query hits.
    hit = cache.get(backend="rn50-onnx", revision="rev1", preprocess_ver="v2", query="黑猫")
    assert hit is not None
    assert len(hit) == 64
    # Mutating returned copy must not corrupt cache.
    hit[0] = 999.0
    hit2 = cache.get(backend="rn50-onnx", revision="rev1", preprocess_ver="v2", query="黑猫")
    assert hit2 is not None and hit2[0] == pytest.approx(1.0)

    # Different backend / revision / preprocess_ver must miss.
    assert (
        cache.get(backend="vit-int8-onnx", revision="rev1", preprocess_ver="v2", query="黑猫")
        is None
    )
    assert (
        cache.get(backend="rn50-onnx", revision="rev2", preprocess_ver="v2", query="黑猫") is None
    )
    assert (
        cache.get(backend="rn50-onnx", revision="rev1", preprocess_ver="v1", query="黑猫") is None
    )

    # Byte-bounded eviction keeps current_bytes <= max_bytes.
    for i in range(10):
        cache.put(
            backend="rn50-onnx",
            revision="rev1",
            preprocess_ver="v2",
            query=f"q_{i}",
            vector=[float(i + 1)] * 64,
        )
    assert cache.current_bytes <= 1200
    assert len(cache) < 10


async def test_fair_scheduler_prioritizes_online_and_ages_background():
    scheduler = FairInferenceScheduler(
        max_exec=1,
        max_queue=16,
        max_pending_bytes=1024 * 1024,
        aging_interval_seconds=0.01,
    )
    order: list[str] = []
    gate = threading.Event()

    def blocker() -> str:
        gate.wait(timeout=2.0)
        order.append("blocker")
        return "blocker"

    def record(name: str) -> str:
        order.append(name)
        return name

    t_block = asyncio.create_task(scheduler.run(blocker, priority="online"))
    await asyncio.sleep(0.02)
    assert scheduler.active_exec == 1

    # Queue background first, then online: online should jump ahead when fresh.
    t_bg = asyncio.create_task(scheduler.run(record, "bg", priority="background"))
    await asyncio.sleep(0.005)
    t_online = asyncio.create_task(scheduler.run(record, "online", priority="online"))
    await asyncio.sleep(0.005)
    gate.set()

    await asyncio.gather(t_block, t_bg, t_online)
    assert order == ["blocker", "online", "bg"]


async def test_fair_scheduler_aging_prevents_background_starvation():
    scheduler = FairInferenceScheduler(
        max_exec=1,
        max_queue=16,
        max_pending_bytes=1024 * 1024,
        aging_interval_seconds=0.005,
    )
    order: list[str] = []
    gate = threading.Event()

    def blocker() -> None:
        gate.wait(timeout=2.0)

    def record(name: str) -> None:
        order.append(name)

    t_block = asyncio.create_task(scheduler.run(blocker, priority="online"))
    await asyncio.sleep(0.01)

    t_bg = asyncio.create_task(scheduler.run(record, "aged-bg", priority="background"))
    # Wait > 10 * aging_interval (0.05s) so background's effective priority beats fresh online (0.0).
    await asyncio.sleep(0.08)
    t_online = asyncio.create_task(scheduler.run(record, "fresh-online", priority="online"))
    await asyncio.sleep(0.01)
    gate.set()

    await asyncio.gather(t_block, t_bg, t_online)
    assert order == ["aged-bg", "fresh-online"]


async def test_fair_scheduler_cancellation_waits_for_thread_before_releasing_slot():
    scheduler = FairInferenceScheduler(max_exec=1, max_queue=4, max_pending_bytes=1024)
    started = threading.Event()
    finish = threading.Event()

    def slow_job() -> str:
        started.set()
        finish.wait(timeout=2.0)
        return "done"

    task = asyncio.create_task(scheduler.run(slow_job, priority="online", payload_bytes=256))
    await asyncio.to_thread(started.wait, 2.0)
    assert scheduler.active_exec == 1
    assert scheduler.pending_bytes == 256

    task.cancel()
    with pytest.raises(asyncio.CancelledError):
        await task

    # Slot and byte budget MUST remain held while underlying thread is still running!
    assert scheduler.active_exec == 1
    assert scheduler.pending_bytes == 256

    finish.set()
    # Wait briefly for thread completion callback to fire on event loop.
    for _ in range(50):
        if scheduler.active_exec == 0:
            break
        await asyncio.sleep(0.01)
    assert scheduler.active_exec == 0
    assert scheduler.pending_bytes == 0


async def test_fair_scheduler_enforces_byte_budget_and_queue_limit():
    scheduler = FairInferenceScheduler(max_exec=1, max_queue=1, max_pending_bytes=1024)
    with pytest.raises(SchedulerOverloadedError):
        await scheduler.run(lambda: None, payload_bytes=2048)

    gate = threading.Event()
    t1 = asyncio.create_task(
        scheduler.run(lambda: gate.wait(timeout=2.0), priority="online", payload_bytes=600)
    )
    await asyncio.sleep(0.02)
    # 600 + 600 > 1024 -> rejected by byte budget.
    with pytest.raises(SchedulerOverloadedError):
        await scheduler.run(lambda: None, priority="online", payload_bytes=600)
    gate.set()
    await t1


def test_onnx_image_encoder_dynamic_batch_and_dynamic_seq_len_with_cache(tmp_path):
    # Create a minimal valid manifest bundle.
    for name in ("image.onnx", "text.onnx", "processor.json", "tokenizer.json"):
        (tmp_path / name).write_bytes(b"{}")
    (tmp_path / "processor.json").write_text(
        json.dumps(
            {
                "width": 16,
                "height": 16,
                "resample": 3,
                "rescale": 1 / 255,
                "mean": [0.5, 0.5, 0.5],
                "std": [0.5, 0.5, 0.5],
                "max_text_length": 52,
            }
        )
    )
    files = {
        name: hashlib.sha256((tmp_path / name).read_bytes()).hexdigest()
        for name in ("image.onnx", "text.onnx", "processor.json", "tokenizer.json")
    }
    (tmp_path / "manifest.json").write_text(
        json.dumps({"backend": "rn50-onnx", "preprocess_ver": "v2", "files": files})
    )

    cache = QueryEmbeddingCache(max_entries=16, max_bytes=1024 * 1024)
    encoder = OnnxImageEncoder("rn50-onnx", str(tmp_path), query_cache=cache)
    encoder._processor = json.loads((tmp_path / "processor.json").read_text())

    class FakeDynamicSession:
        def __init__(self, shape):
            self.shape = shape
            self.calls = []

        def get_inputs(self):
            name = "pixels" if len(self.shape) == 4 else "tokens"
            return [SimpleNamespace(name=name, shape=self.shape)]

        def run(self, _out, feed):
            arr = next(iter(feed.values()))
            self.calls.append(arr.shape)
            batch = arr.shape[0]
            return [np.ones((batch, 1024), dtype=np.float32)]

    class FakeTokenizer:
        def __init__(self):
            self.padded_to = None
            self.truncated_to = None

        def enable_truncation(self, max_length):
            self.truncated_to = max_length

        def no_padding(self):
            self.padded_to = None

        def enable_padding(self, length, pad_id=0):
            self.padded_to = length

        def encode(self, text):
            ids = [101] + [100 + i for i in range(len(text))] + [102]
            if self.padded_to is not None and len(ids) < self.padded_to:
                ids = ids + [0] * (self.padded_to - len(ids))
            return SimpleNamespace(ids=ids, attention_mask=[1 if x else 0 for x in ids])

    img_sess = FakeDynamicSession(["batch", 3, 16, 16])
    txt_sess = FakeDynamicSession(["batch", "seq_len"])
    encoder._sessions = {"image": img_sess, "text": txt_sess}
    encoder._tokenizer = FakeTokenizer()
    encoder._verified = True

    # 3 images encoded in 1 batched ONNX call!
    imgs = [Image.new("RGB", (20, 20), color=(i * 50, 10, 20)) for i in range(3)]
    vecs = encoder.encode_images(imgs)
    assert len(vecs) == 3
    assert img_sess.calls == [(3, 3, 16, 16)]

    # Dynamic text query does NOT pad to 52!
    v1 = encoder.encode_text("黑猫")
    assert len(v1) == 1024
    assert txt_sess.calls == [(1, 4)]  # [CLS], 黑, 猫, [SEP]

    # Repeat query hits QueryEmbeddingCache with 0 extra ONNX calls!
    v2 = encoder.encode_text("  黑猫  ")
    assert len(txt_sess.calls) == 1
    assert np.allclose(v1, v2)


def test_onnx_image_preprocess_converts_rgba_to_rgb_before_resize(tmp_path):
    """RGBA images with alpha=0 must convert to RGB before bicubic resize (no alpha premultiply)."""
    (tmp_path / "manifest.json").write_text(
        json.dumps({"backend": "vit-int8-onnx", "preprocess_ver": "v2", "files": {}})
    )
    encoder = OnnxImageEncoder("vit-int8-onnx", str(tmp_path), query_cache=QueryEmbeddingCache(0))
    encoder._processor = {
        "width": 16,
        "height": 16,
        "resample": 3,
        "rescale": 1 / 255.0,
        "mean": [0.5, 0.5, 0.5],
        "std": [0.5, 0.5, 0.5],
    }
    rgba = np.zeros((32, 32, 4), dtype=np.uint8)
    rgba[..., 0] = 200
    rgba[..., 1] = 100
    rgba[..., 2] = 50
    rgba[..., 3] = (
        0  # fully transparent; resize-before-convert would zero RGB via premultiplication
    )
    img = Image.fromarray(rgba)

    actual = encoder._preprocess_image(img)
    expected_rgb = np.asarray(img.convert("RGB").resize((16, 16), 3), dtype=np.float32) / 255.0
    expected = ((expected_rgb - 0.5) / 0.5).transpose(2, 0, 1)
    assert np.allclose(actual, expected, atol=1e-6)


def test_preferred_medium_url_and_jpeg_draft_decode():
    assert (
        preferred_medium_image_url("/api/v1/images/posts/original/2026/12/09/abc.png")
        == "/api/v1/images/posts/medium/2026/12/09/abc.jpg"
    )
    assert preferred_medium_image_url("/api/v1/images/posts/medium/2026/12/09/abc.jpg") is None

    # JPEG draft decode
    buf = BytesIO()
    Image.new("RGB", (800, 600), color=(12, 34, 56)).save(buf, format="JPEG")
    decoded = decode_image_for_indexing(buf.getvalue())
    assert decoded.mode == "RGB"
    decoded.close()

    # Transparent RGBA PNG decode
    buf2 = BytesIO()
    Image.new("RGBA", (64, 64), color=(12, 34, 56, 128)).save(buf2, format="PNG")
    decoded2 = decode_image_for_indexing(buf2.getvalue())
    assert decoded2.mode == "RGB"
    decoded2.close()


async def test_indexer_prefers_medium_and_falls_back_to_original():
    requested_paths: list[str] = []
    jpeg_buf = BytesIO()
    Image.new("RGB", (300, 300), color=(100, 120, 140)).save(jpeg_buf, format="JPEG")
    jpeg_bytes = jpeg_buf.getvalue()

    def handler(request: httpx.Request) -> httpx.Response:
        requested_paths.append(request.url.path)
        if request.url.path == "/internal/posts/9/index-payload":
            return httpx.Response(
                200,
                json={
                    "data": {
                        "post_id": 9,
                        "content": "测试",
                        "created_at": "2026-12-09T00:00:00Z",
                        "images": [
                            {
                                "image_id": 1,
                                "object_key": "posts/original/2026/12/09/hit.png",
                                "image_url": "/api/v1/images/posts/original/2026/12/09/hit.png",
                                "created_at": "2026-12-09T00:00:00Z",
                            },
                            {
                                "image_id": 2,
                                "object_key": "posts/original/2026/12/09/miss.png",
                                "image_url": "/api/v1/images/posts/original/2026/12/09/miss.png",
                                "created_at": "2026-12-09T00:00:00Z",
                            },
                        ],
                    }
                },
            )
        if request.url.path == "/api/v1/images/posts/medium/2026/12/09/hit.jpg":
            return httpx.Response(200, content=jpeg_bytes)
        if request.url.path == "/api/v1/images/posts/medium/2026/12/09/miss.jpg":
            return httpx.Response(404)
        if request.url.path == "/api/v1/images/posts/original/2026/12/09/miss.png":
            return httpx.Response(200, content=jpeg_bytes)
        return httpx.Response(404)

    class FakeEmbedder:
        revision = "rev-test"

        def encode_images(self, images):
            return [[0.5] * 1024 for _ in images]

    store = SimpleNamespace(upsert=AsyncMock(), delete_post=AsyncMock())
    scheduler = FairInferenceScheduler(max_exec=1)
    async with httpx.AsyncClient(transport=httpx.MockTransport(handler)) as client:
        indexer = ImageIndexer(
            client,
            FakeEmbedder(),
            store,
            go_base_url="http://go.test",
            internal_token="tok",
            scheduler=scheduler,
        )
        await indexer.handle("1-0", {"action": "upsert", "post_id": "9"})

    assert "/api/v1/images/posts/medium/2026/12/09/hit.jpg" in requested_paths
    assert "/api/v1/images/posts/original/2026/12/09/hit.png" not in requested_paths
    assert "/api/v1/images/posts/medium/2026/12/09/miss.jpg" in requested_paths
    assert "/api/v1/images/posts/original/2026/12/09/miss.png" in requested_paths
    store.upsert.assert_awaited_once()


async def test_scheduler_cancellation_with_thread_exception_cleans_up_without_leak() -> None:
    scheduler = FairInferenceScheduler(max_exec=1, max_queue=4, max_pending_bytes=1024)
    started = threading.Event()
    release = threading.Event()
    unhandled: list[dict] = []
    loop = asyncio.get_running_loop()
    prev_handler = loop.get_exception_handler()

    def capture_exception(_loop, context):
        unhandled.append(context)

    loop.set_exception_handler(capture_exception)
    try:

        def failing_job() -> None:
            started.set()
            release.wait(timeout=2.0)
            raise RuntimeError("boom after cancel")

        task = asyncio.create_task(scheduler.run(failing_job, priority="online", payload_bytes=256))
        await asyncio.to_thread(started.wait, 2.0)
        task.cancel()
        with pytest.raises(asyncio.CancelledError):
            await task

        assert scheduler.active_exec == 1
        assert scheduler.pending_bytes == 256
        release.set()
        for _ in range(50):
            if scheduler.active_exec == 0:
                break
            await asyncio.sleep(0.01)

        assert scheduler.active_exec == 0
        assert scheduler.pending_bytes == 0
        assert not scheduler._running_tasks
        assert not unhandled
    finally:
        loop.set_exception_handler(prev_handler)


def test_worker_runtime_wires_inference_scheduler_to_indexers() -> None:
    from app.workers.runtime import WorkerRuntime

    scheduler = FairInferenceScheduler(max_exec=1)
    fake_redis = MagicMock()
    fake_http = MagicMock()
    runtime = WorkerRuntime(
        embedder=MagicMock(),
        vector_store=MagicMock(),
        text_embedder=MagicMock(),
        text_vector_store=MagicMock(),
        redis=fake_redis,
        http_client=fake_http,
        inference_scheduler=scheduler,
    )
    assert runtime.indexer.scheduler is scheduler
    assert runtime.indexer.text_indexer is not None
    assert runtime.indexer.text_indexer.scheduler is scheduler
