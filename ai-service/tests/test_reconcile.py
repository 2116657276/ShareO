import httpx
import pytest

from app.commands.reconcile_index import (
    build_text_desired_entry,
    calculate_diff,
    calculate_text_diff,
    reconcile_with_stores,
)
from app.rag.chunking import chunk_version, source_content_hash


def test_reconcile_detects_missing_stale_and_old_revision():
    desired = {1: {11, 12}, 2: {21}, 3: {31}}
    inventory = [
        {"post_id": 1, "image_id": 11, "model_revision": "rev-a"},
        {"post_id": 2, "image_id": 21, "model_revision": "old"},
        {"post_id": 4, "image_id": 41, "model_revision": "rev-a"},
    ]
    repair, stale = calculate_diff(desired, inventory, "rev-a")
    assert repair == [1, 2, 3]
    assert stale == [4]


def test_text_reconcile_detects_chunk_and_model_drift():
    desired = {1: {"1:0", "1:1"}, 2: {"2:0"}}
    inventory = [
        {"post_id": 1, "chunk_id": "1:0", "model_name": "bge"},
        {"post_id": 2, "chunk_id": "2:0", "model_name": "old"},
        {"post_id": 3, "chunk_id": "3:0", "model_name": "bge"},
    ]
    repair, stale = calculate_text_diff(desired, inventory, "bge")
    assert repair == [1, 2]
    assert stale == [3]


def test_text_reconcile_detects_same_chunk_count_content_edit():
    old_content = "西湖夜景拍摄攻略。"
    new_content = "外滩日落构图心得。"
    desired_entry = build_text_desired_entry(10, new_content, target_size=400, overlap=80)
    assert desired_entry is not None
    inventory = [
        {
            "post_id": 10,
            "chunk_id": "10:0",
            "model_name": "bge",
            "model_revision": "bge",
            "source_content_hash": source_content_hash(old_content),
            "chunk_version": chunk_version(400, 80),
            "chunk_count": 1,
        }
    ]
    repair, stale = calculate_text_diff({10: desired_entry}, inventory, "bge")
    assert repair == [10]
    assert stale == []

    # After re-indexing with updated hash, second reconcile reports zero drift.
    inventory[0]["source_content_hash"] = source_content_hash(new_content)
    repair_after, stale_after = calculate_text_diff({10: desired_entry}, inventory, "bge")
    assert repair_after == []
    assert stale_after == []


class FakePagedStore:
    def __init__(self, rows: list[dict]):
        self.rows = rows
        self.deleted: list[int] = []
        self.range_calls: list[tuple[int, int | None, int | None]] = []

    async def inventory_range(
        self,
        *,
        after_post_id: int = 0,
        max_post_id: int | None = None,
        limit: int | None = None,
    ) -> list[dict]:
        self.range_calls.append((after_post_id, max_post_id, limit))
        result = [
            row
            for row in self.rows
            if row["post_id"] > after_post_id
            and (max_post_id is None or row["post_id"] <= max_post_id)
        ]
        result.sort(key=lambda r: (r["post_id"], r.get("image_id", r.get("chunk_id", ""))))
        if limit is not None:
            result = result[:limit]
        return result

    async def delete_post(self, post_id: int) -> None:
        self.deleted.append(post_id)


@pytest.mark.asyncio
async def test_reconcile_paginates_by_post_id_and_drains_tail_stale(monkeypatch):
    monkeypatch.setattr("app.commands.reconcile_index.settings.internal_token", "secret")
    monkeypatch.setattr("app.commands.reconcile_index.settings.go_base_url", "http://go.test")
    monkeypatch.setattr("app.commands.reconcile_index.settings.chunk_size", 400)
    monkeypatch.setattr("app.commands.reconcile_index.settings.chunk_overlap", 80)

    pages = {
        0: {
            "items": [
                {"post_id": 1, "content": "第一篇帖子。", "images": [{"image_id": 101}]},
                {"post_id": 3, "content": "第三篇已改写。", "images": []},
            ],
            "next_after_id": 3,
        },
        3: {
            "items": [
                {"post_id": 5, "content": "第五篇帖子。", "images": []},
            ],
            "next_after_id": 5,
        },
    }

    def handler(request: httpx.Request) -> httpx.Response:
        after_id = int(request.url.params["after_id"])
        return httpx.Response(
            200, json={"data": pages.get(after_id, {"items": [], "next_after_id": after_id})}
        )

    img_store = FakePagedStore(
        [
            {"post_id": 1, "image_id": 101, "model_revision": "rev-1"},
            {"post_id": 2, "image_id": 201, "model_revision": "rev-1"},  # mid-range stale
            {"post_id": 9, "image_id": 901, "model_revision": "rev-1"},  # tail stale
        ]
    )
    txt_store = FakePagedStore(
        [
            {
                "post_id": 1,
                "chunk_id": "1:0",
                "model_name": "bge",
                "model_revision": "bge",
                "source_content_hash": source_content_hash("第一篇帖子。"),
                "chunk_version": chunk_version(400, 80),
                "chunk_count": 1,
            },
            {
                "post_id": 3,
                "chunk_id": "3:0",
                "model_name": "bge",
                "model_revision": "bge",
                "source_content_hash": source_content_hash("第三篇旧内容。"),
                "chunk_version": chunk_version(400, 80),
                "chunk_count": 1,
            },
            {
                "post_id": 5,
                "chunk_id": "5:0",
                "model_name": "bge",
                "model_revision": "bge",
                "source_content_hash": source_content_hash("第五篇帖子。"),
                "chunk_version": chunk_version(400, 80),
                "chunk_count": 1,
            },
            {
                "post_id": 8,
                "chunk_id": "8:0",
                "model_name": "bge",
                "model_revision": "bge",
                "source_content_hash": "x",
                "chunk_version": chunk_version(400, 80),
                "chunk_count": 1,
            },
        ]
    )

    async with httpx.AsyncClient(transport=httpx.MockTransport(handler)) as client:
        result = await reconcile_with_stores(
            client,
            img_store,
            txt_store,
            None,
            apply=False,
            image_revision="rev-1",
            text_model_name="bge",
            page_size=2,
        )

    assert result["images"]["repair_posts"] == []
    assert result["images"]["stale_posts"] == [2, 9]
    assert result["post_chunks"]["repair_posts"] == [3]
    assert result["post_chunks"]["stale_posts"] == [8]
    # Confirmed paginated calls rather than full scan.
    assert img_store.range_calls[:2] == [(0, 3, None), (3, 5, None)]


@pytest.mark.asyncio
async def test_drain_tail_stale_counts_posts_spanning_batch_boundary():
    from app.commands.reconcile_index import _drain_tail_stale

    rows = [
        {"post_id": 10, "chunk_id": "10:0"},
        {"post_id": 10, "chunk_id": "10:1"},
        {"post_id": 11, "chunk_id": "11:0"},
        {"post_id": 11, "chunk_id": "11:1"},
        {"post_id": 11, "chunk_id": "11:2"},
        {"post_id": 11, "chunk_id": "11:3"},
        {"post_id": 12, "chunk_id": "12:0"},
    ]
    store = FakePagedStore(rows)
    stale, indexed_points = await _drain_tail_stale(store, after_post_id=5, batch_size=3)
    assert stale == [10, 11, 12]
    assert indexed_points == len(rows)
