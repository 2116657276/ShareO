"""Idempotent post image indexing worker with medium-first fetch, JPEG draft, and pipelining."""

from __future__ import annotations

import asyncio
import logging
import posixpath
import time
from collections.abc import Awaitable, Callable
from io import BytesIO
from typing import Any

import httpx
from PIL import Image

from app.config import settings
from app.core.embedding import ImageEmbedder, run_embedding
from app.core.scheduler import FairInferenceScheduler, SchedulerOverloadedError
from app.core.vectorstore import ImageVectorStore, image_payload
from app.rag.indexer import TextIndexer
from app.workers.consumer import DeferTaskError

logger = logging.getLogger(__name__)

_DRAFT_TARGET_SIZE = (224, 224)


def preferred_medium_image_url(image_url: str) -> str | None:
    """Derive the medium JPEG URL when the payload references original/thumb.

    Go pre-warms the immutable hot image cache with `posts/medium/<date>/<uuid>.jpg`
    on upload, so fetching `medium` first incurs 0 R2 reads while preserving aspect ratio.
    """
    for variant in ("/posts/original/", "/posts/thumb/"):
        if variant in image_url:
            replaced = image_url.replace(variant, "/posts/medium/", 1)
            stem, _ = posixpath.splitext(replaced)
            return f"{stem}.jpg"
    return None


def _split_raw_batch_by_budget(raw_batch: list[bytes], max_bytes: int) -> list[list[bytes]]:
    """Split a micro-batch so multi-image batches stay within max_bytes.

    If an individual image exceeds max_bytes, isolate it as a single-item batch
    so the scheduler can admit it when the queue is idle.
    """
    if len(raw_batch) <= 1 or sum(len(item) for item in raw_batch) <= max_bytes:
        return [raw_batch]
    sub_batches: list[list[bytes]] = []
    current: list[bytes] = []
    current_bytes = 0
    for item in raw_batch:
        item_len = len(item)
        if current and current_bytes + item_len > max_bytes:
            sub_batches.append(current)
            current = []
            current_bytes = 0
        current.append(item)
        current_bytes += item_len
        if current_bytes >= max_bytes:
            sub_batches.append(current)
            current = []
            current_bytes = 0
    if current:
        sub_batches.append(current)
    return sub_batches


def decode_image_for_indexing(raw: bytes) -> Image.Image:
    """Decode raw image bytes to RGB, using libjpeg DCT draft scaling for JPEGs."""
    with Image.open(BytesIO(raw)) as source:
        if source.format == "JPEG":
            source.draft("RGB", _DRAFT_TARGET_SIZE)
        return source.convert("RGB")


class ImageIndexer:
    def __init__(
        self,
        http_client: httpx.AsyncClient,
        embedder: ImageEmbedder,
        vector_store: ImageVectorStore,
        text_indexer: TextIndexer | None = None,
        go_base_url: str | None = None,
        internal_token: str | None = None,
        scheduler: FairInferenceScheduler | None = None,
    ):
        self.http = http_client
        self.embedder = embedder
        self.vector_store = vector_store
        self.text_indexer = text_indexer
        self.go_base_url = (go_base_url or settings.go_base_url).rstrip("/")
        self.internal_token = (
            internal_token if internal_token is not None else settings.internal_token
        )
        self.scheduler = scheduler

    async def _delete_post(self, post_id: int) -> None:
        operations = [lambda: self.vector_store.delete_post(post_id)]
        if self.text_indexer is not None:
            operations.append(lambda: self.text_indexer.delete_post(post_id))
        await self._run_operations(operations)

    @staticmethod
    async def _run_operations(operations: list[Callable[[], Awaitable[None]]]) -> None:
        """Attempt every module so one failed index cannot starve the other."""
        errors: list[Exception] = []
        for operation in operations:
            try:
                await operation()
            except Exception as exc:
                errors.append(exc)
        if errors:
            if all(isinstance(exc, DeferTaskError) for exc in errors):
                raise errors[0]
            raise RuntimeError(f"{len(errors)} post index operation(s) failed") from errors[0]

    def _encode_batch(self, images: list[Image.Image]) -> list[list[float]]:
        try:
            return run_embedding(self.embedder.encode_images, images)
        finally:
            for image in images:
                image.close()

    async def _download_image_bytes(self, image_url: str) -> bytes:
        medium_url = preferred_medium_image_url(image_url)
        if medium_url and medium_url != image_url:
            try:
                med_resp = await self.http.get(f"{self.go_base_url}{medium_url}", timeout=30.0)
                if med_resp.status_code == 200:
                    return med_resp.content
            except httpx.HTTPError:
                pass
        response = await self.http.get(f"{self.go_base_url}{image_url}", timeout=30.0)
        response.raise_for_status()
        return response.content

    async def _fetch_batch_bytes(self, batch_meta: list[dict[str, Any]]) -> list[bytes]:
        return list(
            await asyncio.gather(
                *(self._download_image_bytes(img["image_url"]) for img in batch_meta)
            )
        )

    def _decode_and_encode_raw_batch(self, raw_items: list[bytes]) -> list[list[float]]:
        decoded: list[Image.Image] = []
        try:
            for raw in raw_items:
                decoded.append(decode_image_for_indexing(raw))
            batch = decoded
            decoded = []
            return self._encode_batch(batch)
        finally:
            for img in decoded:
                img.close()

    def _micro_batch_size(self) -> int:
        if settings.low_memory:
            return min(2, max(1, settings.embedding_batch_size))
        return max(1, min(4, settings.embedding_batch_size))

    async def _replace_images(self, post_id: int, payload: dict[str, Any], started: float) -> None:
        images = payload.get("images", [])
        if not images:
            delete_started = time.perf_counter()
            await self.vector_store.delete_post(post_id)
            logger.info(
                "image pgvector delete complete post_id=%d reason=no_images duration_ms=%.1f",
                post_id,
                (time.perf_counter() - delete_started) * 1000,
            )
            return

        batch_size = self._micro_batch_size()
        batches = [images[i : i + batch_size] for i in range(0, len(images), batch_size)]

        # Download/inference pipeline: prefetch next micro-batch while current batch encodes.
        vectors: list[list[float]] = []
        prefetch_task: asyncio.Task[list[bytes]] | None = asyncio.create_task(
            self._fetch_batch_bytes(batches[0])
        )
        try:
            for idx in range(len(batches)):
                raw_batch = await prefetch_task
                if idx + 1 < len(batches):
                    prefetch_task = asyncio.create_task(self._fetch_batch_bytes(batches[idx + 1]))
                else:
                    prefetch_task = None

                if self.scheduler is not None:
                    sub_batches = _split_raw_batch_by_budget(
                        raw_batch, self.scheduler.max_pending_bytes
                    )
                    for sub_batch in sub_batches:
                        sub_bytes = sum(len(item) for item in sub_batch)
                        try:
                            batch_vectors = await self.scheduler.run(
                                self._decode_and_encode_raw_batch,
                                sub_batch,
                                priority="background",
                                payload_bytes=sub_bytes,
                                allow_oversize_when_idle=(len(sub_batch) == 1),
                            )
                        except SchedulerOverloadedError as exc:
                            raise DeferTaskError(str(exc)) from exc
                        vectors.extend(batch_vectors)
                else:
                    batch_vectors = await asyncio.to_thread(
                        self._decode_and_encode_raw_batch, raw_batch
                    )
                    vectors.extend(batch_vectors)
        finally:
            if prefetch_task is not None:
                if not prefetch_task.done():
                    prefetch_task.cancel()
                await asyncio.gather(prefetch_task, return_exceptions=True)

        if len(vectors) != len(images):
            raise RuntimeError("embedding count does not match image count")
        points = [
            {
                "image_id": image["image_id"],
                "vector": vector,
                "payload": image_payload(
                    post_id,
                    image["image_id"],
                    image["object_key"],
                    image["created_at"],
                    (
                        self.embedder.revision
                        if settings.image_backend != "torch"
                        else settings.embedding_revision
                    ),
                ),
            }
            for image, vector in zip(images, vectors, strict=True)
        ]
        upsert_started = time.perf_counter()
        if settings.low_memory:
            await self.vector_store.upsert(points, replace_post=post_id)
        else:
            await self.vector_store.delete_post(post_id)
            await self.vector_store.upsert(points)
        logger.info(
            "image pgvector upsert complete post_id=%d images=%d duration_ms=%.1f total_ms=%.1f",
            post_id,
            len(points),
            (time.perf_counter() - upsert_started) * 1000,
            (time.perf_counter() - started) * 1000,
        )

    async def handle(self, _msg_id: str, fields: dict[str, Any]) -> None:
        started = time.perf_counter()
        action = str(fields.get("action", "upsert"))
        post_id = int(fields["post_id"])
        if action == "delete":
            delete_started = time.perf_counter()
            await self._delete_post(post_id)
            logger.info(
                "image pgvector delete complete post_id=%d duration_ms=%.1f total_ms=%.1f",
                post_id,
                (time.perf_counter() - delete_started) * 1000,
                (time.perf_counter() - started) * 1000,
            )
            return
        if action != "upsert":
            raise ValueError(f"unsupported index action: {action}")
        if not self.internal_token:
            raise RuntimeError("SHAREO_AI_INTERNAL_TOKEN is not configured")

        headers = {"X-Internal-Token": self.internal_token}
        fetch_started = time.perf_counter()
        response = await self.http.get(
            f"{self.go_base_url}/internal/posts/{post_id}/index-payload",
            headers=headers,
        )
        logger.info(
            "image index payload fetch complete post_id=%d status=%d duration_ms=%.1f",
            post_id,
            response.status_code,
            (time.perf_counter() - fetch_started) * 1000,
        )
        if response.status_code == 404:
            delete_started = time.perf_counter()
            await self._delete_post(post_id)
            logger.info(
                "image pgvector delete complete post_id=%d reason=payload_not_visible duration_ms=%.1f",
                post_id,
                (time.perf_counter() - delete_started) * 1000,
            )
            return
        response.raise_for_status()
        body = response.json()
        payload = body.get("data", body)
        operations = [lambda: self._replace_images(post_id, payload, started)]
        if self.text_indexer is not None:
            operations.append(lambda: self.text_indexer.replace_post(payload))
        await self._run_operations(operations)
