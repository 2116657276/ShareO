import asyncio
from unittest.mock import AsyncMock

import pytest
from redis.exceptions import ResponseError

from app.workers.consumer import (
    OWNERSHIP_ACK_SCRIPT,
    OWNERSHIP_RENEW_SCRIPT,
    StreamConsumer,
)


def make_consumer(redis: AsyncMock, **kwargs) -> StreamConsumer:
    return StreamConsumer(redis, "events", "workers", "worker-1", **kwargs)


@pytest.mark.asyncio
async def test_successful_message_is_acked():
    redis = AsyncMock()
    handler = AsyncMock()
    consumer = make_consumer(redis)

    await consumer._process_message(handler, "1-0", {"value": "ok"})

    handler.assert_awaited_once()
    redis.xack.assert_awaited_once_with("events", "workers", "1-0")


@pytest.mark.asyncio
async def test_failed_message_remains_pending_before_retry_limit():
    redis = AsyncMock()
    redis.xpending_range.return_value = [{"times_delivered": 1}]
    handler = AsyncMock(side_effect=RuntimeError("boom"))
    consumer = make_consumer(redis, max_retries=3)

    await consumer._process_message(handler, "2-0", {"value": "bad"})

    redis.xack.assert_not_awaited()


@pytest.mark.asyncio
async def test_failed_message_is_acked_after_three_retries():
    redis = AsyncMock()
    redis.xpending_range.return_value = [{"times_delivered": 4}]
    handler = AsyncMock(side_effect=RuntimeError("boom"))
    consumer = make_consumer(redis, max_retries=3)

    await consumer._process_message(handler, "3-0", {"value": "bad"})

    redis.xack.assert_awaited_once_with("events", "workers", "3-0")


@pytest.mark.asyncio
async def test_final_failure_runs_dead_letter_handler_before_ack():
    redis = AsyncMock()
    redis.xpending_range.return_value = [{"times_delivered": 4}]
    handler = AsyncMock(side_effect=RuntimeError("boom"))
    dead_letter = AsyncMock()
    consumer = make_consumer(redis, max_retries=3, dead_letter_handler=dead_letter)

    await consumer._process_message(handler, "3-dead", {"message_id": "9"})

    dead_letter.assert_awaited_once_with("3-dead", {"message_id": "9"})
    redis.xack.assert_awaited_once_with("events", "workers", "3-dead")


@pytest.mark.asyncio
async def test_failed_dead_letter_handler_keeps_message_pending():
    redis = AsyncMock()
    redis.xpending_range.return_value = [{"times_delivered": 4}]
    handler = AsyncMock(side_effect=RuntimeError("boom"))
    dead_letter = AsyncMock(side_effect=RuntimeError("callback unavailable"))
    consumer = make_consumer(redis, max_retries=3, dead_letter_handler=dead_letter)

    await consumer._process_message(handler, "3-dead-failed", {"message_id": "9"})

    dead_letter.assert_awaited_once()
    redis.xack.assert_not_awaited()


@pytest.mark.asyncio
async def test_failed_message_with_unlimited_retries_is_never_acked():
    redis = AsyncMock()
    redis.xpending_range.return_value = [{"times_delivered": 999}]
    handler = AsyncMock(side_effect=RuntimeError("not ready"))
    consumer = make_consumer(redis, max_retries=None)

    await consumer._process_message(handler, "3-unlimited", {"value": "pending"})

    redis.xack.assert_not_awaited()


@pytest.mark.asyncio
async def test_message_gets_four_total_attempts():
    redis = AsyncMock()
    redis.xpending_range.side_effect = [
        [{"times_delivered": 1}],
        [{"times_delivered": 2}],
        [{"times_delivered": 3}],
        [{"times_delivered": 4}],
    ]
    handler = AsyncMock(side_effect=RuntimeError("boom"))
    consumer = make_consumer(redis, max_retries=3)

    for _ in range(4):
        await consumer._process_message(handler, "3-1", {"value": "bad"})

    assert handler.await_count == 4
    redis.xack.assert_awaited_once_with("events", "workers", "3-1")


@pytest.mark.asyncio
async def test_reclaimed_messages_are_processed_immediately():
    redis = AsyncMock()
    redis.xautoclaim.return_value = ("0-0", [("4-0", {"value": "claimed"})], [])
    handler = AsyncMock()
    consumer = make_consumer(redis, min_idle_time_ms=0)

    await consumer.reclaim_pending(handler)

    handler.assert_awaited_once_with("4-0", {"value": "claimed"})
    redis.xack.assert_awaited_once_with("events", "workers", "4-0")


@pytest.mark.asyncio
async def test_consumer_group_creation_is_idempotent():
    redis = AsyncMock()
    redis.xgroup_create.side_effect = RuntimeError("BUSYGROUP Consumer Group name already exists")
    consumer = make_consumer(redis)

    await consumer.ensure_group()

    redis.xgroup_create.assert_awaited_once_with("events", "workers", id="0-0", mkstream=True)


@pytest.mark.asyncio
async def test_restart_reclaims_pending_before_reading_new_messages():
    redis = AsyncMock()
    redis.xautoclaim.return_value = ("0-0", [("5-0", {"value": "from-old-worker"})], [])
    consumer = make_consumer(redis, min_idle_time_ms=0)

    async def handle_and_stop(*_args):
        consumer.stop()

    await consumer.run(handle_and_stop)

    redis.xack.assert_awaited_once_with("events", "workers", "5-0")
    redis.xreadgroup.assert_not_awaited()


@pytest.mark.asyncio
async def test_single_message_batch_limits_read_and_reclaim_prefetch():
    redis = AsyncMock()
    redis.xautoclaim.return_value = ("0-0", [], [])
    consumer = make_consumer(redis, batch_size=1)

    async def read_group(*_args, **_kwargs):
        consumer.stop()
        return []

    redis.xreadgroup.side_effect = read_group

    await consumer.run(AsyncMock())

    redis.xautoclaim.assert_awaited_once_with(
        "events",
        "workers",
        "worker-1",
        min_idle_time=30_000,
        start_id="0-0",
        count=1,
    )
    assert redis.xreadgroup.await_args.kwargs["count"] == 1


@pytest.mark.asyncio
async def test_nogroup_recreates_consumer_group_after_redis_reset(monkeypatch):
    redis = AsyncMock()
    redis.xautoclaim.return_value = ("0-0", [], [])
    consumer = make_consumer(redis)
    sleep = AsyncMock()
    monkeypatch.setattr("app.workers.consumer.asyncio.sleep", sleep)
    reads = 0

    async def read_group(*_args, **_kwargs):
        nonlocal reads
        reads += 1
        if reads == 1:
            raise ResponseError("NOGROUP No such key 'events' or consumer group 'workers'")
        consumer.stop()
        return []

    redis.xreadgroup.side_effect = read_group

    await consumer.run(AsyncMock())

    assert redis.xgroup_create.await_count == 2
    sleep.assert_awaited_once_with(1)


@pytest.mark.asyncio
async def test_ownership_heartbeat_covers_handler_and_atomic_ack():
    redis = AsyncMock()
    handler_started = asyncio.Event()
    release_handler = asyncio.Event()
    renewal_during_handler = asyncio.Event()
    events: list[str] = []
    renewals = 0

    async def handler(*_args):
        events.append("handler-start")
        handler_started.set()
        await release_handler.wait()
        events.append("handler-end")

    async def evaluate(script, _numkeys, _stream, _group, _msg_id, _consumer):
        nonlocal renewals
        if script == OWNERSHIP_RENEW_SCRIPT:
            renewals += 1
            events.append("renew")
            if renewals == 2:
                renewal_during_handler.set()
            return 1
        assert script == OWNERSHIP_ACK_SCRIPT
        events.append("ack")
        return 1

    redis.eval.side_effect = evaluate
    consumer = make_consumer(redis, ownership_heartbeat_ms=10)
    processing = asyncio.create_task(
        consumer._process_message(handler, "6-0", {"value": "long-running"})
    )

    await handler_started.wait()
    await renewal_during_handler.wait()
    assert "ack" not in events
    release_handler.set()
    await processing

    assert events.index("handler-end") < events.index("ack")
    assert "XPENDING" in OWNERSHIP_RENEW_SCRIPT
    assert "XCLAIM" in OWNERSHIP_RENEW_SCRIPT
    assert "JUSTID" in OWNERSHIP_RENEW_SCRIPT
    redis.xack.assert_not_awaited()


@pytest.mark.asyncio
async def test_ownership_loss_prevents_ack():
    redis = AsyncMock()
    redis.eval.return_value = 0
    handler = AsyncMock()
    consumer = make_consumer(redis, ownership_heartbeat_ms=10)

    await consumer._process_message(handler, "7-0", {"value": "stolen"})

    handler.assert_not_awaited()
    redis.eval.assert_awaited_once_with(
        OWNERSHIP_RENEW_SCRIPT,
        2,
        "events",
        "workers",
        "7-0",
        "worker-1",
    )
    redis.xack.assert_not_awaited()
