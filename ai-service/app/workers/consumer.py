"""Redis Stream consumer with ownership heartbeats, reclaim, and ACK support."""

import asyncio
import logging
import time
from collections.abc import Awaitable, Callable
from typing import Any

from redis.asyncio import Redis
from redis.exceptions import ResponseError

logger = logging.getLogger(__name__)

Handler = Callable[[str, dict[str, Any]], Awaitable[None]]

OWNERSHIP_RENEW_SCRIPT = """
local pending = redis.call('XPENDING', KEYS[1], KEYS[2], ARGV[1], ARGV[1], 1)
if #pending == 0 or pending[1][2] ~= ARGV[2] then
    return 0
end
return #redis.call(
    'XCLAIM', KEYS[1], KEYS[2], ARGV[2], 0, ARGV[1], 'JUSTID'
)
"""

OWNERSHIP_ACK_SCRIPT = """
local pending = redis.call('XPENDING', KEYS[1], KEYS[2], ARGV[1], ARGV[1], 1)
if #pending == 0 or pending[1][2] ~= ARGV[2] then
    return 0
end
return redis.call('XACK', KEYS[1], KEYS[2], ARGV[1])
"""


class StreamConsumer:
    """Generic Redis Stream consumer with consumer group support."""

    def __init__(
        self,
        redis: Redis,
        stream: str,
        group: str,
        consumer: str,
        max_retries: int | None = 3,
        reclaim_interval_ms: int = 10_000,
        min_idle_time_ms: int = 30_000,
        dead_letter_handler: Handler | None = None,
        batch_size: int = 10,
        ownership_heartbeat_ms: int | None = None,
    ):
        if batch_size < 1:
            raise ValueError("batch_size must be positive")
        if ownership_heartbeat_ms is not None and ownership_heartbeat_ms < 1:
            raise ValueError("ownership_heartbeat_ms must be positive")
        if ownership_heartbeat_ms is not None and ownership_heartbeat_ms >= min_idle_time_ms:
            raise ValueError("ownership_heartbeat_ms must be less than min_idle_time_ms")
        self.redis = redis
        self.stream = stream
        self.group = group
        self.consumer = consumer
        self.max_retries = max_retries
        self.reclaim_interval_ms = reclaim_interval_ms
        self.min_idle_time_ms = min_idle_time_ms
        self.dead_letter_handler = dead_letter_handler
        self.batch_size = batch_size
        self.ownership_heartbeat_ms = ownership_heartbeat_ms
        self._running = False

    async def ensure_group(self):
        """Create the consumer group if it does not exist."""
        try:
            await self.redis.xgroup_create(self.stream, self.group, id="0-0", mkstream=True)
        except Exception as e:
            if "BUSYGROUP" not in str(e):
                raise

    async def _delivery_count(self, msg_id: str) -> int:
        pending = await self.redis.xpending_range(
            self.stream, self.group, min=msg_id, max=msg_id, count=1
        )
        if not pending:
            return 1
        value = pending[0].get("times_delivered", pending[0].get(b"times_delivered", 1))
        return int(value)

    async def _renew_ownership(self, msg_id: str) -> bool:
        renewed = await self.redis.eval(
            OWNERSHIP_RENEW_SCRIPT,
            2,
            self.stream,
            self.group,
            msg_id,
            self.consumer,
        )
        return bool(renewed)

    async def _ack_if_owned(self, msg_id: str) -> bool:
        if self.ownership_heartbeat_ms is None:
            await self.redis.xack(self.stream, self.group, msg_id)
            return True
        acknowledged = await self.redis.eval(
            OWNERSHIP_ACK_SCRIPT,
            2,
            self.stream,
            self.group,
            msg_id,
            self.consumer,
        )
        return bool(acknowledged)

    async def _heartbeat_ownership(self, msg_id: str, ownership_lost: asyncio.Event):
        while True:
            await asyncio.sleep(self.ownership_heartbeat_ms / 1000)
            try:
                if not await self._renew_ownership(msg_id):
                    ownership_lost.set()
                    logger.warning(
                        "ownership lost during processing stream=%s id=%s consumer=%s",
                        self.stream,
                        msg_id,
                        self.consumer,
                    )
                    return
            except Exception:
                ownership_lost.set()
                logger.exception(
                    "ownership renewal failed stream=%s id=%s consumer=%s",
                    self.stream,
                    msg_id,
                    self.consumer,
                )
                return

    async def _process_message(self, handler: Handler, msg_id: str, fields: dict[str, Any]):
        ownership_lost = asyncio.Event()
        heartbeat_task: asyncio.Task | None = None
        if self.ownership_heartbeat_ms is not None:
            try:
                if not await self._renew_ownership(msg_id):
                    logger.warning(
                        "ownership lost before processing stream=%s id=%s consumer=%s",
                        self.stream,
                        msg_id,
                        self.consumer,
                    )
                    return
            except Exception:
                logger.exception(
                    "ownership verification failed stream=%s id=%s consumer=%s",
                    self.stream,
                    msg_id,
                    self.consumer,
                )
                return
            heartbeat_task = asyncio.create_task(
                self._heartbeat_ownership(msg_id, ownership_lost),
                name=f"stream-ownership:{self.stream}:{msg_id}",
            )
        try:
            try:
                await handler(msg_id, fields)
            except Exception:
                if ownership_lost.is_set():
                    logger.warning(
                        "discarding failed result after ownership loss stream=%s id=%s",
                        self.stream,
                        msg_id,
                    )
                    return
                attempts = await self._delivery_count(msg_id)
                if self.max_retries is not None and attempts >= self.max_retries + 1:
                    if self.dead_letter_handler is not None:
                        try:
                            await self.dead_letter_handler(msg_id, fields)
                        except Exception:
                            logger.exception(
                                "dead-letter handler failed; message remains pending "
                                "stream=%s id=%s",
                                self.stream,
                                msg_id,
                            )
                            return
                    if ownership_lost.is_set():
                        logger.warning(
                            "skipping ACK after ownership loss stream=%s id=%s",
                            self.stream,
                            msg_id,
                        )
                        return
                    logger.exception(
                        "dropping message after retries stream=%s id=%s attempts=%d fields=%r",
                        self.stream,
                        msg_id,
                        attempts,
                        fields,
                    )
                    if not await self._ack_if_owned(msg_id):
                        logger.warning(
                            "message ownership changed before ACK stream=%s id=%s",
                            self.stream,
                            msg_id,
                        )
                else:
                    logger.exception(
                        "message remains pending stream=%s id=%s attempts=%d",
                        self.stream,
                        msg_id,
                        attempts,
                    )
                return
            if ownership_lost.is_set():
                logger.warning(
                    "skipping ACK after ownership loss stream=%s id=%s",
                    self.stream,
                    msg_id,
                )
                return
            if not await self._ack_if_owned(msg_id):
                logger.warning(
                    "message ownership changed before ACK stream=%s id=%s",
                    self.stream,
                    msg_id,
                )
        finally:
            if heartbeat_task is not None:
                heartbeat_task.cancel()
                await asyncio.gather(heartbeat_task, return_exceptions=True)

    async def reclaim_pending(self, handler: Handler):
        """Claim idle pending messages and process the claimed payloads immediately."""
        claimed = await self.redis.xautoclaim(
            self.stream,
            self.group,
            self.consumer,
            min_idle_time=self.min_idle_time_ms,
            start_id="0-0",
            count=self.batch_size,
        )
        messages = claimed[1]
        if messages:
            logger.info("auto-claimed %d pending messages from %s", len(messages), self.stream)
        for msg_id, fields in messages:
            await self._process_message(handler, msg_id, fields)

    async def run(self, handler: Handler):
        """Main loop: XREADGROUP → handle → XACK."""
        self._running = True
        while self._running:
            try:
                await self.ensure_group()
                await self.reclaim_pending(handler)
                break
            except Exception as exc:
                logger.error("consumer startup error in %s: %s", self.stream, exc)
                await asyncio.sleep(1)
        last_reclaim = time.monotonic()
        while self._running:
            try:
                results = await self.redis.xreadgroup(
                    self.group,
                    self.consumer,
                    {self.stream: ">"},
                    count=self.batch_size,
                    block=5000,
                )
                if not results:
                    results = []
                for _, messages in results:
                    for msg_id, fields in messages:
                        await self._process_message(handler, msg_id, fields)
                now = time.monotonic()
                if (now - last_reclaim) * 1000 >= self.reclaim_interval_ms:
                    await self.reclaim_pending(handler)
                    last_reclaim = now
            except ResponseError as exc:
                if "NOGROUP" in str(exc):
                    try:
                        await self.ensure_group()
                        logger.warning(
                            "consumer group recreated after Redis stream reset stream=%s group=%s",
                            self.stream,
                            self.group,
                        )
                    except Exception as recreate_exc:
                        logger.error(
                            "consumer group recreation failed in %s: %s",
                            self.stream,
                            recreate_exc,
                        )
                else:
                    logger.error("consumer loop error in %s: %s", self.stream, exc)
                await asyncio.sleep(1)
            except Exception as exc:
                logger.error("consumer loop error in %s: %s", self.stream, exc)
                await asyncio.sleep(1)

    def stop(self):
        self._running = False
