"""Tests for Stage 3.3 bounded cross-conversation Bot concurrency & recovery."""

from __future__ import annotations

import asyncio
import os
import time
import uuid
from typing import Any

import pytest
from redis.asyncio import Redis

from app.workers.consumer import StreamConsumer


class FakeStreamRedis:
    """In-memory Redis Stream double for deterministic concurrency & drain tests."""

    def __init__(self, messages: list[tuple[str, dict[str, Any]]]) -> None:
        self.queue = list(messages)
        self.acked: list[str] = []
        self.pending: dict[str, str] = {}

    async def xgroup_create(self, *_args, **_kwargs):
        return True

    async def xautoclaim(self, *_args, **_kwargs):
        return ("0-0", [], [])

    async def xreadgroup(self, _group, consumer, _streams, count=1, block=1000):
        if not self.queue:
            await asyncio.sleep(0.02)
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

    async def xpending_range(self, *_args, **_kwargs):
        return [{"times_delivered": 1}]


async def _run_fixture_workload(num_conversations: int, total_messages: int, latency_s: float):
    messages = [
        (
            f"{i + 1}-0",
            {"conversation_id": str((i % num_conversations) + 1), "message_id": str(i + 1)},
        )
        for i in range(total_messages)
    ]
    fake_redis = FakeStreamRedis(messages)
    consumer = StreamConsumer(
        fake_redis,
        "shareo:stream:bot_tasks",
        "ai-workers",
        "worker-1",
        max_concurrency=4,
        partition_key="conversation_id",
        max_inflight_per_partition=1,
        reclaim_interval_ms=60_000,
        drain_timeout_seconds=2.0,
    )
    per_conv_order: dict[str, list[int]] = {}
    per_conv_inflight: dict[str, int] = {}
    max_per_conv_inflight: dict[str, int] = {}
    done_event = asyncio.Event()

    async def handler(_msg_id: str, fields: dict[str, Any]) -> None:
        cid = fields["conversation_id"]
        mid = int(fields["message_id"])
        per_conv_inflight[cid] = per_conv_inflight.get(cid, 0) + 1
        max_per_conv_inflight[cid] = max(max_per_conv_inflight.get(cid, 0), per_conv_inflight[cid])
        try:
            await asyncio.sleep(latency_s)
            per_conv_order.setdefault(cid, []).append(mid)
        finally:
            per_conv_inflight[cid] -= 1
            if sum(len(v) for v in per_conv_order.values()) >= total_messages:
                done_event.set()

    started = time.perf_counter()
    task = asyncio.create_task(consumer.run(handler))
    await asyncio.wait_for(done_event.wait(), timeout=5.0)
    elapsed = time.perf_counter() - started
    consumer.stop()
    await asyncio.wait_for(task, timeout=3.0)
    return elapsed, per_conv_order, max_per_conv_inflight, fake_redis.acked


async def test_multi_conversation_bot_concurrency_speedup_and_per_conv_order():
    # Fixed Provider fixture latency = 60ms, 4 messages total.
    t_1conv, order_1, inflight_1, acked_1 = await _run_fixture_workload(1, 4, 0.06)
    t_2conv, order_2, inflight_2, acked_2 = await _run_fixture_workload(2, 4, 0.06)
    t_4conv, order_4, inflight_4, acked_4 = await _run_fixture_workload(4, 4, 0.06)

    assert len(acked_1) == 4 and len(acked_2) == 4 and len(acked_4) == 4
    # Same-conversation messages MUST stay strictly ordered and serial (max inflight == 1).
    assert order_1["1"] == [1, 2, 3, 4]
    assert max(inflight_1.values()) == 1
    assert max(inflight_2.values()) == 1
    assert max(inflight_4.values()) == 1
    # 2 active conversations must be significantly faster than 1; 4 faster than 2.
    assert t_2conv < t_1conv * 0.75, f"expected 2-conv speedup: t1={t_1conv:.3f}s t2={t_2conv:.3f}s"
    assert t_4conv < t_2conv * 0.80, f"expected 4-conv speedup: t2={t_2conv:.3f}s t4={t_4conv:.3f}s"


async def test_shutdown_finite_drain_cancels_unfinished_without_ack():
    fake_redis = FakeStreamRedis([("1-0", {"conversation_id": "10", "message_id": "100"})])
    consumer = StreamConsumer(
        fake_redis,
        "shareo:stream:bot_tasks",
        "ai-workers",
        "worker-drain",
        max_concurrency=4,
        partition_key="conversation_id",
        max_inflight_per_partition=1,
        drain_timeout_seconds=0.05,
    )
    started = asyncio.Event()

    async def slow_handler(_msg_id: str, _fields: dict[str, Any]) -> None:
        started.set()
        await asyncio.sleep(2.0)

    task = asyncio.create_task(consumer.run(slow_handler))
    await asyncio.wait_for(started.wait(), timeout=2.0)
    consumer.stop()
    await asyncio.wait_for(task, timeout=2.0)
    # Unfinished message MUST NOT be ACKed!
    assert fake_redis.acked == []
    assert "1-0" in fake_redis.pending


@pytest.mark.integration
async def test_dual_consumer_crash_reclaim_and_out_of_order_recovery():
    redis_url = os.environ.get("SHAREO_TEST_REDIS_URL")
    if not redis_url:
        pytest.skip("SHAREO_TEST_REDIS_URL not set")

    redis = Redis.from_url(redis_url, decode_responses=True)
    stream = f"shareo:test:stage33:{uuid.uuid4().hex}"
    group = "ai-workers"
    try:
        consumer_a = StreamConsumer(
            redis,
            stream,
            group,
            "consumer-a",
            max_retries=3,
            reclaim_interval_ms=100,
            min_idle_time_ms=150,
            ownership_heartbeat_ms=50,
            max_concurrency=4,
            partition_key="conversation_id",
            max_inflight_per_partition=1,
            drain_timeout_seconds=0.05,
        )
        consumer_b = StreamConsumer(
            redis,
            stream,
            group,
            "consumer-b",
            max_retries=3,
            reclaim_interval_ms=100,
            min_idle_time_ms=150,
            ownership_heartbeat_ms=50,
            max_concurrency=4,
            partition_key="conversation_id",
            max_inflight_per_partition=1,
            drain_timeout_seconds=1.0,
        )
        await consumer_a.ensure_group()

        # Enqueue 2 messages in the same conversation (conv=7: msg 1 then msg 2).
        id1 = await redis.xadd(stream, {"conversation_id": "7", "message_id": "1"})
        id2 = await redis.xadd(stream, {"conversation_id": "7", "message_id": "2"})

        # Consumer A pulls msg 1 and "crashes" (abruptly cancelled without ACK).
        pulled_by_a = asyncio.Event()

        async def crashing_handler(_msg_id: str, fields: dict[str, Any]) -> None:
            if fields["message_id"] == "1":
                pulled_by_a.set()
                await asyncio.sleep(10.0)

        task_a = asyncio.create_task(consumer_a.run(crashing_handler))
        await asyncio.wait_for(pulled_by_a.wait(), timeout=2.0)
        consumer_a.stop()
        await asyncio.wait_for(task_a, timeout=2.0)

        # Wait past min_idle_time_ms so Consumer B can reclaim id1.
        await asyncio.sleep(0.22)

        # Simulate Go persistent ordering gate: msg 2 fails transiently with RuntimeError
        # if msg 1 has not yet completed!
        completed: list[str] = []
        both_done = asyncio.Event()

        async def ordered_handler(_msg_id: str, fields: dict[str, Any]) -> None:
            mid = fields["message_id"]
            if mid == "2" and "1" not in completed:
                raise RuntimeError("predecessor bot task still pending")
            completed.append(mid)
            if len(completed) >= 2:
                both_done.set()

        task_b = asyncio.create_task(consumer_b.run(ordered_handler))
        await asyncio.wait_for(both_done.wait(), timeout=5.0)
        consumer_b.stop()
        await asyncio.wait_for(task_b, timeout=2.0)

        assert completed == ["1", "2"]
        pending = await redis.xpending(stream, group)
        assert int(pending["pending"]) == 0
        _ = (id1, id2)
    finally:
        await redis.delete(stream)
        await redis.aclose()


async def test_consumer_stop_wakes_immediately_when_all_slots_are_busy() -> None:
    """Calling stop() while all concurrency slots are occupied must not hang in slots.acquire()."""
    redis = FakeStreamRedis(
        [
            ("1-0", {"conversation_id": "1", "message_id": "101"}),
            ("2-0", {"conversation_id": "2", "message_id": "102"}),
            ("3-0", {"conversation_id": "3", "message_id": "103"}),
        ]
    )
    consumer = StreamConsumer(
        redis,
        "shareo:stream:bot_tasks",
        "ai-workers",
        "c-full",
        max_concurrency=2,
        partition_key="conversation_id",
        max_inflight_per_partition=1,
        drain_timeout_seconds=0.05,
    )

    started_count = 0
    all_slots_full = asyncio.Event()

    async def very_slow_handler(_msg_id: str, _fields: dict[str, Any]) -> None:
        nonlocal started_count
        started_count += 1
        if started_count >= 2:
            all_slots_full.set()
        await asyncio.sleep(10.0)

    run_task = asyncio.create_task(consumer.run(very_slow_handler))
    await asyncio.wait_for(all_slots_full.wait(), timeout=2.0)
    # Give the main loop a tick to block on _acquire_slot_or_stop(self._slots).
    await asyncio.sleep(0.02)

    started_stop = time.perf_counter()
    consumer.stop()
    await asyncio.wait_for(run_task, timeout=1.0)
    elapsed = time.perf_counter() - started_stop

    assert elapsed < 0.5, f"stop() hung while slots were full: elapsed={elapsed:.3f}s"
    assert redis.acked == []
