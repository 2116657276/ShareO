"""Idempotent post image indexing worker."""

import asyncio
import logging
import time
from io import BytesIO
from collections.abc import Awaitable, Callable
from typing import Any

import httpx
from PIL import Image

from app.config import settings
from app.core.embedding import ImageEmbedder, run_embedding
from app.core.vectorstore import ImageVectorStore, image_payload
from app.rag.indexer import TextIndexer

logger = logging.getLogger(__name__)


class ImageIndexer:
    def __init__(
        self,
        http_client: httpx.AsyncClient,
        embedder: ImageEmbedder,
        vector_store: ImageVectorStore,
        text_indexer: TextIndexer | None = None,
        go_base_url: str | None = None,
        internal_token: str | None = None,
    ):
        self.http = http_client
        self.embedder = embedder
        self.vector_store = vector_store
        self.text_indexer = text_indexer
        self.go_base_url = (go_base_url or settings.go_base_url).rstrip("/")
        self.internal_token = (
            internal_token if internal_token is not None else settings.internal_token
        )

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
            raise RuntimeError(f"{len(errors)} post index operation(s) failed") from errors[0]

    def _encode_batch(self, images: list[Image.Image]) -> list[list[float]]:
        try:
            return run_embedding(self.embedder.encode_images, images)
        finally:
            for image in images:
                image.close()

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

        vectors = []
        batch_size = 1 if settings.low_memory else settings.embedding_batch_size
        for batch_start in range(0, len(images), batch_size):
            loaded: list[Image.Image] = []
            try:
                for image in images[batch_start : batch_start + batch_size]:
                    response = await self.http.get(
                        f"{self.go_base_url}{image['image_url']}", timeout=30.0
                    )
                    response.raise_for_status()
                    with Image.open(BytesIO(response.content)) as source:
                        loaded.append(source.convert("RGB"))
                batch = loaded
                loaded = []
                vectors.extend(await asyncio.to_thread(self._encode_batch, batch))
            finally:
                for image in loaded:
                    image.close()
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
