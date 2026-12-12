"""Redis Stream consumer with bounded concurrency, per-partition fairness, heartbeats, and drain."""

from __future__ import annotations

import asyncio
import logging
import time
from collections.abc import Awaitable, Callable
from typing import Any

from redis.asyncio import Redis
from redis.exceptions import ResponseError

logger = logging.getLogger(__name__)

Handler = Callable[[str, dict[str, Any]], Awaitable[None]]


class DeferTaskError(Exception):
    """Raised when a message must remain pending without counting as a failure."""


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
    """Generic Redis Stream consumer with consumer group support.

    When `max_concurrency > 1`, implements acquire-slot-before-pull:
    1. Acquires a global concurrency slot BEFORE calling XREADGROUP (count=1)
       so messages are never hoarded without active ownership heartbeats.
    2. Immediately starts an independent ownership heartbeat task per message.
    3. Enforces per-partition (e.g. per-conversation) bounded concurrency so
       same-conversation messages stay ordered while other conversations run
       concurrently.
    4. On stop(), ceases pulling new messages and drains in-flight tasks up to
       `drain_timeout_seconds`; unfinished tasks are cancelled and NOT ACKed.
    """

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
        max_concurrency: int = 1,
        partition_key: str | None = None,
        max_inflight_per_partition: int = 1,
        drain_timeout_seconds: float = 10.0,
        max_queued_per_partition: int | None = None,
    ):
        if batch_size < 1:
            raise ValueError("batch_size must be positive")
        if max_concurrency < 1:
            raise ValueError("max_concurrency must be positive")
        if max_inflight_per_partition < 1:
            raise ValueError("max_inflight_per_partition must be positive")
        if max_queued_per_partition is not None and max_queued_per_partition < 1:
            raise ValueError("max_queued_per_partition must be positive")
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
        self.max_concurrency = max_concurrency
        self.partition_key = partition_key
        self.max_inflight_per_partition = max_inflight_per_partition
        self.max_queued_per_partition = (
            max_queued_per_partition
            if max_queued_per_partition is not None
            else max(16, max_concurrency * 4)
        )
        self.drain_timeout_seconds = max(0.0, float(drain_timeout_seconds))
        self._running = False
        self._stop_event: asyncio.Event | None = None
        self._slots: asyncio.Semaphore | None = None
        self._in_flight: set[asyncio.Task[Any]] = set()
        self._partition_sems: dict[str, asyncio.Semaphore] = {}
        self._partition_refs: dict[str, int] = {}
        self._partition_tails: dict[str, asyncio.Event] = {}
        self._partition_queued: dict[str, int] = {}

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

    def _acquire_partition_sem(self, key: str) -> asyncio.Semaphore:
        sem = self._partition_sems.get(key)
        if sem is None:
            sem = asyncio.Semaphore(self.max_inflight_per_partition)
            self._partition_sems[key] = sem
        self._partition_refs[key] = self._partition_refs.get(key, 0) + 1
        return sem

    def _release_partition_ref(self, key: str) -> None:
        refs = self._partition_refs.get(key, 0) - 1
        if refs <= 0:
            self._partition_refs.pop(key, None)
            self._partition_sems.pop(key, None)
        else:
            self._partition_refs[key] = refs

    def _decrement_partition_queued(self, key: str) -> None:
        remaining = self._partition_queued.get(key, 0) - 1
        if remaining <= 0:
            self._partition_queued.pop(key, None)
        else:
            self._partition_queued[key] = remaining

    async def _wait_event_or_stop(self, event: asyncio.Event) -> bool:
        """Wait for an event, returning False immediately if stop() is signalled."""
        if self._stop_event is None:
            await event.wait()
            return True
        if not self._running or self._stop_event.is_set():
            return False
        if event.is_set():
            return True
        wait_task = asyncio.create_task(event.wait())
        stop_task = asyncio.create_task(self._stop_event.wait())
        try:
            done, pending = await asyncio.wait(
                {wait_task, stop_task},
                return_when=asyncio.FIRST_COMPLETED,
            )
            for task in pending:
                task.cancel()
            await asyncio.gather(*pending, return_exceptions=True)
            return wait_task in done and self._running
        except BaseException:
            for task in (wait_task, stop_task):
                if not task.done():
                    task.cancel()
            await asyncio.gather(wait_task, stop_task, return_exceptions=True)
            raise

    async def _process_message(
        self,
        handler: Handler,
        msg_id: str,
        fields: dict[str, Any],
        *,
        prev_partition_done: asyncio.Event | None = None,
        my_partition_done: asyncio.Event | None = None,
        slots: asyncio.Semaphore | None = None,
        has_exec_slot: bool = True,
        track_partition_queue: bool = False,
    ):
        ownership_lost = asyncio.Event()
        heartbeat_task: asyncio.Task | None = None
        acquired_slot = slots is not None and has_exec_slot
        acquired_partition_sem = False
        partition_val = (
            str(fields.get(self.partition_key))
            if self.partition_key and fields.get(self.partition_key) is not None
            else None
        )
        partition_sem = (
            self._acquire_partition_sem(partition_val)
            if partition_val is not None and my_partition_done is None
            else None
        )
        try:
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

            if prev_partition_done is not None:
                if not await self._wait_event_or_stop(prev_partition_done):
                    return
            if partition_sem is not None:
                if acquired_slot and slots is not None and partition_sem.locked():
                    # Release the global slot before blocking on partition_sem to enforce
                    # a single lock order (partition_sem -> slots) and avoid AB-BA deadlock.
                    slots.release()
                    acquired_slot = False
                if not await self._acquire_slot_or_stop(partition_sem):
                    return
                acquired_partition_sem = True
            if slots is not None and not acquired_slot:
                if not await self._acquire_slot_or_stop(slots):
                    return
                acquired_slot = True

            if ownership_lost.is_set():
                logger.warning(
                    "skipping execution after ownership loss stream=%s id=%s",
                    self.stream,
                    msg_id,
                )
                return
            try:
                await handler(msg_id, fields)
            except asyncio.CancelledError:
                # Unfinished task on shutdown: DO NOT ACK so it can be reclaimed.
                raise
            except DeferTaskError as exc:
                # Deferred (e.g. predecessor task still pending): keep pending
                # without counting toward failure retries or dead-lettering.
                logger.info(
                    "message deferred; remains pending without retry penalty "
                    "stream=%s id=%s reason=%s",
                    self.stream,
                    msg_id,
                    exc,
                )
                return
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
            if acquired_slot and slots is not None:
                slots.release()
            if acquired_partition_sem and partition_sem is not None:
                partition_sem.release()
            if partition_sem is not None and partition_val is not None:
                self._release_partition_ref(partition_val)
            if track_partition_queue and partition_val is not None:
                self._decrement_partition_queued(partition_val)
            if my_partition_done is not None:
                my_partition_done.set()
                if (
                    partition_val is not None
                    and self._partition_tails.get(partition_val) is my_partition_done
                ):
                    self._partition_tails.pop(partition_val, None)
            if heartbeat_task is not None:
                heartbeat_task.cancel()
                await asyncio.gather(heartbeat_task, return_exceptions=True)

    def _spawn_with_slot(
        self,
        handler: Handler,
        msg_id: str,
        fields: dict[str, Any],
        slots: asyncio.Semaphore,
    ) -> None:
        prev_done: asyncio.Event | None = None
        my_done: asyncio.Event | None = None
        has_exec_slot = True
        track_partition_queue = False
        partition_val = (
            str(fields[self.partition_key])
            if self.partition_key and fields.get(self.partition_key) is not None
            else None
        )
        if partition_val is not None:
            queued = self._partition_queued.get(partition_val, 0)
            if self.max_inflight_per_partition == 1:
                prev_done = self._partition_tails.get(partition_val)
                if prev_done is not None:
                    # Same-partition queued message must NOT hold a global execution
                    # slot while waiting behind its predecessor.
                    slots.release()
                    has_exec_slot = False
                    if queued >= self.max_queued_per_partition:
                        logger.warning(
                            "partition queue full; deferring message to PEL "
                            "stream=%s id=%s partition=%s queued=%d",
                            self.stream,
                            msg_id,
                            partition_val,
                            queued,
                        )
                        return
                my_done = asyncio.Event()
                self._partition_tails[partition_val] = my_done
                self._partition_queued[partition_val] = queued + 1
                track_partition_queue = True
            else:
                if queued >= self.max_inflight_per_partition:
                    slots.release()
                    has_exec_slot = False
                    if queued >= self.max_queued_per_partition:
                        logger.warning(
                            "partition queue full; deferring message to PEL "
                            "stream=%s id=%s partition=%s queued=%d",
                            self.stream,
                            msg_id,
                            partition_val,
                            queued,
                        )
                        return
                self._partition_queued[partition_val] = queued + 1
                track_partition_queue = True

        task = asyncio.create_task(
            self._process_message(
                handler,
                msg_id,
                fields,
                prev_partition_done=prev_done,
                my_partition_done=my_done,
                slots=slots,
                has_exec_slot=has_exec_slot,
                track_partition_queue=track_partition_queue,
            ),
            name=f"stream-worker:{self.stream}:{msg_id}",
        )
        self._in_flight.add(task)
        task.add_done_callback(self._in_flight.discard)

    @staticmethod
    def _decode_stream_id(raw_id: Any) -> str:
        if isinstance(raw_id, bytes):
            return raw_id.decode("utf-8")
        return str(raw_id or "")

    async def reclaim_pending(self, handler: Handler):
        """Claim idle pending messages using xautoclaim cursor advancement."""
        seen_cursors: set[str] = set()
        start_id = "0-0"
        if self.max_concurrency == 1:
            while self._running or self._stop_event is None:
                claimed = await self.redis.xautoclaim(
                    self.stream,
                    self.group,
                    self.consumer,
                    min_idle_time=self.min_idle_time_ms,
                    start_id=start_id,
                    count=self.batch_size,
                )
                next_start_id = self._decode_stream_id(claimed[0])
                messages = claimed[1]
                if messages:
                    logger.info(
                        "auto-claimed %d pending messages from %s", len(messages), self.stream
                    )
                for msg_id, fields in messages:
                    await self._process_message(handler, msg_id, fields)
                if (
                    not next_start_id
                    or next_start_id == "0-0"
                    or next_start_id == start_id
                    or next_start_id in seen_cursors
                ):
                    break
                seen_cursors.add(start_id)
                start_id = next_start_id
            return

        # Concurrent mode: acquire a slot BEFORE claiming each pending message
        # and advance start_id via next_start_id so a deferred head never blocks
        # subsequent idle pending entries.
        slots = self._slots
        if slots is None:
            slots = asyncio.Semaphore(self.max_concurrency)
            self._slots = slots
        while self._running or self._stop_event is None:
            if slots.locked():
                break
            await slots.acquire()
            try:
                claimed = await self.redis.xautoclaim(
                    self.stream,
                    self.group,
                    self.consumer,
                    min_idle_time=self.min_idle_time_ms,
                    start_id=start_id,
                    count=1,
                )
            except BaseException:
                slots.release()
                raise
            next_start_id = self._decode_stream_id(claimed[0])
            messages = claimed[1]
            if messages:
                msg_id, fields = messages[0]
                logger.info("auto-claimed pending message id=%s from %s", msg_id, self.stream)
                self._spawn_with_slot(handler, msg_id, fields, slots)
            else:
                slots.release()
            if (
                not next_start_id
                or next_start_id == "0-0"
                or next_start_id == start_id
                or next_start_id in seen_cursors
            ):
                break
            seen_cursors.add(start_id)
            start_id = next_start_id

    async def _drain_in_flight(self) -> None:
        if not self._in_flight:
            return
        pending = list(self._in_flight)
        if self.drain_timeout_seconds > 0:
            done, still_running = await asyncio.wait(pending, timeout=self.drain_timeout_seconds)
            _ = done
        else:
            still_running = set(pending)
        if still_running:
            logger.warning(
                "cancelling %d unfinished tasks after drain timeout stream=%s (will not ACK)",
                len(still_running),
                self.stream,
            )
            for task in still_running:
                task.cancel()
            await asyncio.gather(*still_running, return_exceptions=True)

    async def _acquire_slot_or_stop(self, slots: asyncio.Semaphore) -> bool:
        """Acquire a concurrency slot, returning False immediately if stop() is signalled."""
        stop_event = self._stop_event
        if stop_event is None:
            await slots.acquire()
            return True
        if not self._running:
            return False
        if not slots.locked():
            await slots.acquire()
            if not self._running:
                slots.release()
                return False
            return True
        acquire_task = asyncio.create_task(slots.acquire())
        stop_task = asyncio.create_task(stop_event.wait())
        try:
            done, pending = await asyncio.wait(
                {acquire_task, stop_task},
                return_when=asyncio.FIRST_COMPLETED,
            )
            for task in pending:
                task.cancel()
            await asyncio.gather(*pending, return_exceptions=True)
            if acquire_task in done and not acquire_task.cancelled():
                acquire_task.result()
                if not self._running:
                    slots.release()
                    return False
                return True
            return False
        except BaseException:
            for task in (acquire_task, stop_task):
                if not task.done():
                    task.cancel()
            await asyncio.gather(acquire_task, stop_task, return_exceptions=True)
            if (
                acquire_task.done()
                and not acquire_task.cancelled()
                and acquire_task.exception() is None
            ):
                slots.release()
            raise

    async def run(self, handler: Handler):
        """Main loop: acquire slot -> XREADGROUP -> handle -> XACK."""
        self._running = True
        self._stop_event = asyncio.Event()
        self._slots = asyncio.Semaphore(self.max_concurrency)
        try:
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
                    if self.max_concurrency == 1:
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
                    else:
                        # Acquire a concurrency slot BEFORE pulling from Redis;
                        # wake immediately if stop() is called while all slots are busy.
                        if not await self._acquire_slot_or_stop(self._slots):
                            break
                        try:
                            results = await self.redis.xreadgroup(
                                self.group,
                                self.consumer,
                                {self.stream: ">"},
                                count=1,
                                block=1000,
                            )
                        except BaseException:
                            self._slots.release()
                            raise
                        dispatched = False
                        if results:
                            for _, messages in results:
                                if messages:
                                    msg_id, fields = messages[0]
                                    self._spawn_with_slot(handler, msg_id, fields, self._slots)
                                    dispatched = True
                                    break
                        if not dispatched:
                            self._slots.release()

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
                                "failed to recreate consumer group stream=%s group=%s: %s",
                                self.stream,
                                self.group,
                                recreate_exc,
                            )
                    else:
                        logger.error("consumer error in %s: %s", self.stream, exc)
                    await asyncio.sleep(1)
                except asyncio.CancelledError:
                    break
                except Exception as exc:
                    logger.error("consumer error in %s: %s", self.stream, exc)
                    await asyncio.sleep(1)
        finally:
            await self._drain_in_flight()

    def stop(self):
        self._running = False
        if self._stop_event is not None:
            self._stop_event.set()
