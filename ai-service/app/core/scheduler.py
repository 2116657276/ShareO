"""Async bounded fair inference scheduler with online priority and wait aging.

Separates:
- execution slots (`max_exec`)
- queued waiters (`max_queue`)
- pending byte budget (`max_pending_bytes`)

Online queries are prioritized over background indexing, while aging ensures
background tasks cannot starve under sustained online traffic. When a running
request is cancelled, its execution slot and byte budget are NOT released until
the underlying worker thread actually completes.
"""

from __future__ import annotations

import asyncio
import time
from collections.abc import Callable
from dataclasses import dataclass, field
from typing import Any, Literal, TypeVar

T = TypeVar("T")

PriorityClass = Literal["online", "background"]

_BASE_PRIORITY: dict[PriorityClass, float] = {
    "online": 0.0,
    "background": 10.0,
}


class SchedulerOverloadedError(RuntimeError):
    """Raised when the inference queue depth or byte budget is exhausted."""


@dataclass
class _Waiter:
    priority: PriorityClass
    enqueued_at: float
    seq: int
    payload_bytes: int
    future: asyncio.Future[None]
    cancelled: bool = False
    granted: bool = False
    meta: dict[str, Any] = field(default_factory=dict)

    def effective_score(self, now: float, aging_interval: float) -> tuple[float, int]:
        base = _BASE_PRIORITY[self.priority]
        if self.priority == "background" and aging_interval > 0:
            waited = max(0.0, now - self.enqueued_at)
            # Every aging_interval seconds improves priority by 1, allowing
            # long-waiting background tasks to eventually outrank new online tasks.
            base -= waited / aging_interval
        return (base, self.seq)


class FairInferenceScheduler:
    """Bounded async admission controller for CPU-bound inference threads."""

    def __init__(
        self,
        *,
        max_exec: int = 1,
        max_queue: int = 32,
        max_pending_bytes: int = 32 * 1024 * 1024,
        aging_interval_seconds: float = 2.0,
    ) -> None:
        self.max_exec = max(1, int(max_exec))
        self.max_queue = max(1, int(max_queue))
        self.max_pending_bytes = max(1024, int(max_pending_bytes))
        self.aging_interval_seconds = max(0.001, float(aging_interval_seconds))

        self._active_exec = 0
        self._pending_bytes = 0
        self._oversize_bytes = 0
        self._seq = 0
        self._waiters: list[_Waiter] = []
        self._running_tasks: set[asyncio.Task[Any]] = set()

    @property
    def active_exec(self) -> int:
        return self._active_exec

    @property
    def queued_count(self) -> int:
        return sum(1 for w in self._waiters if not w.cancelled and not w.granted)

    @property
    def pending_bytes(self) -> int:
        return self._pending_bytes

    def _wake_next(self) -> None:
        now = time.monotonic()
        # Drop cancelled waiters first.
        self._waiters = [w for w in self._waiters if not w.cancelled and not w.granted]
        while self._active_exec < self.max_exec and self._waiters:
            best_idx = min(
                range(len(self._waiters)),
                key=lambda i: self._waiters[i].effective_score(now, self.aging_interval_seconds),
            )
            waiter = self._waiters.pop(best_idx)
            if waiter.future.done():
                continue
            waiter.granted = True
            self._active_exec += 1
            waiter.future.set_result(None)

    def _release_exec(self, payload_bytes: int, oversize_bytes: int = 0) -> None:
        self._active_exec = max(0, self._active_exec - 1)
        self._pending_bytes = max(0, self._pending_bytes - payload_bytes)
        if oversize_bytes > 0:
            self._oversize_bytes = max(0, self._oversize_bytes - oversize_bytes)
        self._wake_next()

    async def drain(self, timeout: float | None = None) -> None:
        """Wait for active (including caller-cancelled) inference threads to exit."""
        deadline = None if timeout is None else time.monotonic() + max(0.0, float(timeout))
        while True:
            pending = [t for t in self._running_tasks if not t.done()]
            if not pending:
                return
            if deadline is None:
                await asyncio.gather(*pending, return_exceptions=True)
            else:
                remaining = deadline - time.monotonic()
                if remaining <= 0:
                    return
                _, still_running = await asyncio.wait(pending, timeout=remaining)
                if still_running:
                    return

    async def run(
        self,
        fn: Callable[..., T],
        *args: Any,
        priority: PriorityClass = "online",
        payload_bytes: int = 0,
        allow_oversize_when_idle: bool = False,
    ) -> T:
        size = max(0, int(payload_bytes))
        oversize_bytes = 0
        is_idle = self._active_exec == 0 and self._pending_bytes == 0 and not self._waiters
        if size > self.max_pending_bytes:
            if not (allow_oversize_when_idle and is_idle):
                raise SchedulerOverloadedError(
                    f"payload_bytes={size} exceeds max_pending_bytes={self.max_pending_bytes}"
                )
            oversize_bytes = size
        elif self._pending_bytes + size > self.max_pending_bytes:
            # While a single idle-admitted oversize background payload is active,
            # allow normal-sized online queries to wait in the queue (still bounded
            # by max_queue and regular byte budget) instead of returning 429.
            regular_pending = max(0, self._pending_bytes - self._oversize_bytes)
            if not (
                priority == "online"
                and self._oversize_bytes > 0
                and regular_pending + size <= self.max_pending_bytes
            ):
                raise SchedulerOverloadedError("inference pending byte budget exhausted")

        # Fast path: execution slot immediately available and no one waiting.
        if self._active_exec < self.max_exec and not self._waiters:
            self._active_exec += 1
            self._pending_bytes += size
            self._oversize_bytes += oversize_bytes
        else:
            if self.queued_count >= self.max_queue:
                raise SchedulerOverloadedError("inference queue capacity exceeded")
            loop = asyncio.get_running_loop()
            self._seq += 1
            waiter = _Waiter(
                priority=priority,
                enqueued_at=time.monotonic(),
                seq=self._seq,
                payload_bytes=size,
                future=loop.create_future(),
            )
            self._pending_bytes += size
            self._waiters.append(waiter)
            try:
                await waiter.future
            except asyncio.CancelledError:
                if waiter.granted:
                    # Slot was already handed to us right as cancellation arrived.
                    self._release_exec(size)
                else:
                    waiter.cancelled = True
                    self._pending_bytes = max(0, self._pending_bytes - size)
                    try:
                        self._waiters.remove(waiter)
                    except ValueError:
                        pass
                raise

        # Execute in worker thread. Crucially, if THIS coroutine is cancelled
        # while the thread is still running, we keep a strong reference to
        # thread_task and attach a done callback so the execution slot + byte
        # budget are released ONLY AFTER the underlying thread finishes, and any
        # background exception is retrieved if the caller already left.
        thread_task = asyncio.create_task(asyncio.to_thread(fn, *args))
        self._running_tasks.add(thread_task)
        released = False
        caller_cancelled = False

        def _release_once(done: asyncio.Task[Any]) -> None:
            nonlocal released
            self._running_tasks.discard(done)
            if caller_cancelled and not done.cancelled():
                # Consume exception to prevent "Task exception was never retrieved".
                _ = done.exception()
            if not released:
                released = True
                self._release_exec(size, oversize_bytes)

        thread_task.add_done_callback(_release_once)
        try:
            return await asyncio.shield(thread_task)
        except asyncio.CancelledError:
            caller_cancelled = True
            # Caller is cancelled, but thread_task continues in background and
            # _release_once will release the slot only when the thread exits.
            raise
