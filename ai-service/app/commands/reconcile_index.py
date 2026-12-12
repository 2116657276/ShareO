"""Audit and optionally repair the PostgreSQL/pgvector indexes."""

import argparse
import asyncio
import json
from collections import defaultdict
from collections.abc import AsyncIterator
from typing import Any

import httpx
from redis.asyncio import Redis

from app.config import settings
from app.core.embedding import ImageEmbedder
from app.core.pgvector import PostgresVectorDatabase
from app.core.vectorstore import ImageVectorStore
from app.rag.chunking import chunk_text, chunk_version, source_content_hash
from app.rag.embedding import TextEmbedder
from app.rag.vectorstore import TextVectorStore

STREAM_INDEX_POST = "shareo:stream:index_post"
DEFAULT_PAGE_SIZE = 200
TAIL_STALE_BATCH_SIZE = 500


def calculate_diff(
    desired: dict[int, set[int]], inventory: list[dict], revision: str
) -> tuple[list[int], list[int]]:
    current: dict[int, set[int]] = defaultdict(set)
    revisions: dict[int, set[str]] = defaultdict(set)
    for point in inventory:
        post_id = int(point["post_id"])
        current[post_id].add(int(point["image_id"]))
        revisions[post_id].add(str(point["model_revision"]))
    repair_posts = sorted(
        post_id
        for post_id, image_ids in desired.items()
        if current.get(post_id, set()) != image_ids or revisions.get(post_id, set()) != {revision}
    )
    stale_posts = sorted(post_id for post_id in current if post_id not in desired)
    return repair_posts, stale_posts


def build_text_desired_entry(
    post_id: int,
    content: str,
    *,
    target_size: int | None = None,
    overlap: int | None = None,
) -> dict[str, Any] | None:
    size = settings.chunk_size if target_size is None else target_size
    ov = settings.chunk_overlap if overlap is None else overlap
    chunks = chunk_text(content, target_size=size, overlap=ov)
    if not chunks:
        return None
    return {
        "chunk_ids": {f"{post_id}:{chunk_no}" for chunk_no in range(len(chunks))},
        "source_content_hash": source_content_hash(content),
        "chunk_version": chunk_version(size, ov),
        "chunk_count": len(chunks),
    }


def calculate_text_diff(
    desired: dict[int, set[str] | dict[str, Any]],
    inventory: list[dict],
    model_name: str,
    *,
    model_revision: str | None = None,
) -> tuple[list[int], list[int]]:
    expected_revision = model_revision or model_name
    current: dict[int, set[str]] = defaultdict(set)
    models: dict[int, set[str]] = defaultdict(set)
    revisions: dict[int, set[str]] = defaultdict(set)
    hashes: dict[int, set[str]] = defaultdict(set)
    versions: dict[int, set[str]] = defaultdict(set)
    counts: dict[int, set[int]] = defaultdict(set)
    for point in inventory:
        post_id = int(point["post_id"])
        current[post_id].add(str(point["chunk_id"]))
        models[post_id].add(str(point["model_name"]))
        revisions[post_id].add(str(point.get("model_revision") or point["model_name"]))
        hashes[post_id].add(str(point.get("source_content_hash", "")))
        versions[post_id].add(str(point.get("chunk_version", "")))
        counts[post_id].add(int(point.get("chunk_count", 0)))

    repair_posts: list[int] = []
    for post_id, expected in desired.items():
        if isinstance(expected, dict):
            expected_chunks = set(expected["chunk_ids"])
            expected_hash = str(expected.get("source_content_hash", ""))
            expected_version = str(expected.get("chunk_version", ""))
            expected_count = int(expected.get("chunk_count", len(expected_chunks)))
            if (
                current.get(post_id, set()) != expected_chunks
                or models.get(post_id, set()) != {model_name}
                or revisions.get(post_id, set()) != {expected_revision}
                or hashes.get(post_id, set()) != {expected_hash}
                or versions.get(post_id, set()) != {expected_version}
                or counts.get(post_id, set()) != {expected_count}
            ):
                repair_posts.append(post_id)
        else:
            if current.get(post_id, set()) != expected or models.get(post_id, set()) != {
                model_name
            }:
                repair_posts.append(post_id)

    repair_posts.sort()
    stale_posts = sorted(post_id for post_id in current if post_id not in desired)
    return repair_posts, stale_posts


async def iter_desired_pages(
    client: httpx.AsyncClient,
    *,
    page_size: int = DEFAULT_PAGE_SIZE,
) -> AsyncIterator[tuple[int, int, dict[int, set[int]], dict[int, dict[str, Any]]]]:
    if not settings.internal_token:
        raise RuntimeError("SHAREO_AI_INTERNAL_TOKEN is not configured")
    after_id = 0
    while True:
        response = await client.get(
            f"{settings.go_base_url.rstrip('/')}/internal/posts/index-payloads",
            params={"after_id": after_id, "limit": page_size},
            headers={"X-Internal-Token": settings.internal_token},
        )
        response.raise_for_status()
        page = response.json()["data"]
        items = page["items"]
        if not items:
            break
        desired_images: dict[int, set[int]] = {}
        desired_chunks: dict[int, dict[str, Any]] = {}
        max_post_id = after_id
        for item in items:
            post_id = int(item["post_id"])
            if post_id > max_post_id:
                max_post_id = post_id
            image_ids = {int(image["image_id"]) for image in item.get("images", [])}
            if image_ids:
                desired_images[post_id] = image_ids
            entry = build_text_desired_entry(post_id, str(item.get("content", "")))
            if entry is not None:
                desired_chunks[post_id] = entry
        yield after_id, max_post_id, desired_images, desired_chunks
        if len(items) < page_size:
            break
        after_id = int(page["next_after_id"])


async def _drain_tail_stale(
    store: ImageVectorStore | TextVectorStore,
    after_post_id: int,
    *,
    batch_size: int = TAIL_STALE_BATCH_SIZE,
) -> tuple[list[int], int]:
    stale: list[int] = []
    indexed_points = 0
    cursor = after_post_id
    while True:
        rows = await store.inventory_range(after_post_id=cursor, limit=batch_size)
        if not rows:
            break
        post_ids = [int(row["post_id"]) for row in rows]
        max_post_id = max(post_ids)
        if max_post_id <= cursor:
            break
        if len(rows) < batch_size:
            indexed_points += len(rows)
            seen: set[int] = set()
            for post_id in post_ids:
                if post_id not in seen:
                    seen.add(post_id)
                    stale.append(post_id)
            break

        # Full batch: avoid splitting a post's rows across pages so indexed_points stays exact.
        min_post_id = min(post_ids)
        if min_post_id < max_post_id:
            complete_rows = [post_id for post_id in post_ids if post_id < max_post_id]
            indexed_points += len(complete_rows)
            seen = set()
            for post_id in complete_rows:
                if post_id not in seen:
                    seen.add(post_id)
                    stale.append(post_id)
            cursor = max_post_id - 1
            continue

        # Single post has >= batch_size rows: fetch its full range once to count accurately.
        single_post_rows = await store.inventory_range(
            after_post_id=max_post_id - 1,
            max_post_id=max_post_id,
        )
        indexed_points += len(single_post_rows)
        stale.append(max_post_id)
        cursor = max_post_id
    return stale, indexed_points


async def reconcile_with_stores(
    client: httpx.AsyncClient,
    vector_store: ImageVectorStore,
    text_vector_store: TextVectorStore,
    redis: Redis | None,
    *,
    apply: bool,
    image_revision: str,
    text_model_name: str,
    text_model_revision: str | None = None,
    page_size: int = DEFAULT_PAGE_SIZE,
) -> dict[str, Any]:
    image_desired_posts = 0
    image_desired_points = 0
    image_indexed_points = 0
    image_repair: list[int] = []
    image_stale: list[int] = []

    text_desired_posts = 0
    text_desired_points = 0
    text_indexed_points = 0
    text_repair: list[int] = []
    text_stale: list[int] = []

    last_post_id = 0
    async for after_id, max_post_id, desired_images, desired_chunks in iter_desired_pages(
        client, page_size=page_size
    ):
        image_desired_posts += len(desired_images)
        image_desired_points += sum(len(ids) for ids in desired_images.values())
        text_desired_posts += len(desired_chunks)
        text_desired_points += sum(len(entry["chunk_ids"]) for entry in desired_chunks.values())

        img_inv = await vector_store.inventory_range(
            after_post_id=after_id, max_post_id=max_post_id
        )
        txt_inv = await text_vector_store.inventory_range(
            after_post_id=after_id, max_post_id=max_post_id
        )
        image_indexed_points += len(img_inv)
        text_indexed_points += len(txt_inv)

        page_img_repair, page_img_stale = calculate_diff(desired_images, img_inv, image_revision)
        page_txt_repair, page_txt_stale = calculate_text_diff(
            desired_chunks,
            txt_inv,
            text_model_name,
            model_revision=text_model_revision,
        )
        image_repair.extend(page_img_repair)
        image_stale.extend(page_img_stale)
        text_repair.extend(page_txt_repair)
        text_stale.extend(page_txt_stale)
        last_post_id = max_post_id

    tail_img_stale, tail_img_points = await _drain_tail_stale(vector_store, last_post_id)
    tail_txt_stale, tail_txt_points = await _drain_tail_stale(text_vector_store, last_post_id)
    image_stale.extend(tail_img_stale)
    image_indexed_points += tail_img_points
    text_stale.extend(tail_txt_stale)
    text_indexed_points += tail_txt_points

    image_repair = sorted(set(image_repair))
    image_stale = sorted(set(image_stale))
    text_repair = sorted(set(text_repair))
    text_stale = sorted(set(text_stale))

    result = {
        "mode": "apply" if apply else "dry-run",
        "images": {
            "desired_posts": image_desired_posts,
            "desired_points": image_desired_points,
            "indexed_points": image_indexed_points,
            "repair_posts": image_repair,
            "stale_posts": image_stale,
        },
        "post_chunks": {
            "desired_posts": text_desired_posts,
            "desired_points": text_desired_points,
            "indexed_points": text_indexed_points,
            "repair_posts": text_repair,
            "stale_posts": text_stale,
        },
    }
    if apply:
        for post_id in image_stale:
            await vector_store.delete_post(post_id)
        for post_id in text_stale:
            await text_vector_store.delete_post(post_id)
        if redis is not None:
            for post_id in sorted(set(image_repair) | set(text_repair)):
                await redis.xadd(
                    STREAM_INDEX_POST,
                    {"action": "upsert", "post_id": str(post_id)},
                )
    return result


async def reconcile(apply: bool) -> dict:
    database = PostgresVectorDatabase(settings.database_url)
    vector_store = ImageVectorStore(database, settings.image_collection)
    text_vector_store = TextVectorStore(database, settings.text_collection)
    redis = Redis.from_url(settings.redis_url, decode_responses=True)
    text_embedder = TextEmbedder()
    async with httpx.AsyncClient(timeout=10.0) as client:
        try:
            await database.open()
            return await reconcile_with_stores(
                client,
                vector_store,
                text_vector_store,
                redis,
                apply=apply,
                image_revision=ImageEmbedder().revision,
                text_model_name=text_embedder.model_name,
                text_model_revision=text_embedder.revision,
            )
        finally:
            await redis.aclose()
            await database.close()


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--apply", action="store_true", help="repair differences")
    args = parser.parse_args()
    print(json.dumps(asyncio.run(reconcile(args.apply)), ensure_ascii=False, indent=2))


if __name__ == "__main__":
    main()
