"""Idempotent text chunk indexing for approved posts."""

import asyncio
import logging
import time
from typing import Any

from app.core.embedding import run_embedding
from app.core.scheduler import FairInferenceScheduler, SchedulerOverloadedError
from app.config import settings
from app.rag.chunking import chunk_text, chunk_version, source_content_hash
from app.rag.embedding import TextEmbedder
from app.rag.vectorstore import TextVectorStore
from app.workers.consumer import DeferTaskError

logger = logging.getLogger(__name__)


class TextIndexer:
    def __init__(
        self,
        embedder: TextEmbedder,
        vector_store: TextVectorStore,
        *,
        scheduler: FairInferenceScheduler | None = None,
    ) -> None:
        self.embedder = embedder
        self.vector_store = vector_store
        self.scheduler = scheduler

    async def delete_post(self, post_id: int) -> None:
        started = time.perf_counter()
        await self.vector_store.delete_post(post_id)
        logger.info(
            "text pgvector delete complete post_id=%d duration_ms=%.1f",
            post_id,
            (time.perf_counter() - started) * 1000,
        )

    async def replace_post(self, payload: dict[str, Any]) -> None:
        post_id = int(payload["post_id"])
        content = str(payload.get("content", ""))
        chunks = chunk_text(
            content,
            target_size=settings.chunk_size,
            overlap=settings.chunk_overlap,
        )
        if not chunks:
            await self.delete_post(post_id)
            return

        encode_started = time.perf_counter()
        if self.scheduler is not None:
            chunk_bytes = sum(len(chunk.encode("utf-8")) for chunk in chunks)
            try:
                vectors = await self.scheduler.run(
                    run_embedding,
                    self.embedder.embed_documents,
                    chunks,
                    priority="background",
                    payload_bytes=chunk_bytes,
                )
            except SchedulerOverloadedError as exc:
                raise DeferTaskError(str(exc)) from exc
        else:
            vectors = await asyncio.to_thread(run_embedding, self.embedder.embed_documents, chunks)
        logger.info(
            "text embedding complete post_id=%d chunks=%d duration_ms=%.1f",
            post_id,
            len(chunks),
            (time.perf_counter() - encode_started) * 1000,
        )
        if len(vectors) != len(chunks):
            raise RuntimeError("text embedding count does not match chunk count")
        content_hash = source_content_hash(content)
        version = chunk_version(settings.chunk_size, settings.chunk_overlap)
        model_revision = getattr(self.embedder, "revision", self.embedder.model_name)
        chunk_count = len(chunks)
        points = []
        for chunk_no, (chunk, vector) in enumerate(zip(chunks, vectors, strict=True)):
            chunk_id = f"{post_id}:{chunk_no}"
            points.append(
                {
                    "chunk_id": chunk_id,
                    "vector": vector,
                    "payload": {
                        "post_id": post_id,
                        "chunk_id": chunk_id,
                        "chunk_text": chunk,
                        "model_name": self.embedder.model_name,
                        "model_revision": model_revision,
                        "source_content_hash": content_hash,
                        "chunk_version": version,
                        "chunk_count": chunk_count,
                        "created_at": str(payload.get("created_at", "")),
                    },
                }
            )
        upsert_started = time.perf_counter()
        await self.vector_store.replace_post(post_id, points)
        logger.info(
            "text pgvector replace complete post_id=%d chunks=%d duration_ms=%.1f",
            post_id,
            len(points),
            (time.perf_counter() - upsert_started) * 1000,
        )
