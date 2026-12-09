"""PostgreSQL/pgvector operations for image embeddings."""

from collections.abc import Sequence
from datetime import datetime
from typing import Any

from pgvector import HalfVector, Vector

from app.config import settings
from app.core.pgvector import PostgresVectorDatabase


COLLECTION_NAME = "images"
VECTOR_SIZE = 512


class ImageVectorStore:
    def __init__(
        self,
        database: PostgresVectorDatabase,
        collection_name: str = COLLECTION_NAME,
        *,
        model_revision: str | None = None,
    ):
        self.database = database
        self.collection_name = collection_name
        self.model_revision = model_revision
        self.table, self.dimension = {
            "torch": ("image_embeddings", VECTOR_SIZE),
            "rn50-onnx": ("image_embeddings_rn50", 1024),
            "vit-int8-onnx": ("image_embeddings_vit_int8", VECTOR_SIZE),
        }[settings.image_backend]
        self._schema_validated = False

    async def ensure_collection(self) -> None:
        if self._schema_validated:
            return
        await self.validate_schema()
        self._schema_validated = True

    async def validate_schema(self) -> None:
        row = await self.database.fetch_one(
            f"""
            SELECT format_type(a.atttypid, a.atttypmod) AS type_name
            FROM pg_attribute AS a
            WHERE a.attrelid = 'ai.{self.table}'::regclass
              AND a.attname = 'embedding'
              AND NOT a.attisdropped
            """
        )
        if row is None or str(row.get("type_name", "")) != f"vector({self.dimension})":
            raise RuntimeError(
                "incompatible images vector column: "
                f"expected vector({self.dimension}), got {row.get('type_name') if row else 'missing'}"
            )

    async def ensure_payload_indexes(self) -> None:
        """Compatibility name retained; indexes are created by migrations."""
        await self.ensure_collection()

    async def upsert(
        self,
        points: Sequence[dict[str, Any]],
        *,
        replace_post: int | None = None,
    ) -> None:
        if not points and replace_post is None:
            return
        await self.ensure_collection()
        async with self.database.transaction() as connection:
            async with connection.cursor() as cursor:
                if replace_post is not None:
                    await cursor.execute(
                        f"DELETE FROM ai.{self.table} WHERE post_id = %s", (replace_post,)
                    )
                if points:
                    image_ids = [int(point["image_id"]) for point in points]
                    post_ids = [int(point["payload"]["post_id"]) for point in points]
                    object_keys = [str(point["payload"]["object_key"]) for point in points]
                    created_ats = [point["payload"]["created_at"] for point in points]
                    revisions = [
                        str(point["payload"].get("model_revision", "")) for point in points
                    ]
                    embeddings = [Vector(list(point["vector"])) for point in points]
                    await cursor.execute(
                        f"""
                        INSERT INTO ai.{self.table}
                            (image_id, post_id, object_key, created_at, model_revision, embedding)
                        SELECT * FROM unnest(
                            %s::bigint[],
                            %s::bigint[],
                            %s::text[],
                            %s::timestamptz[],
                            %s::text[],
                            %s::vector[]
                        )
                        ON CONFLICT (image_id) DO UPDATE SET
                            post_id = EXCLUDED.post_id,
                            object_key = EXCLUDED.object_key,
                            created_at = EXCLUDED.created_at,
                            model_revision = EXCLUDED.model_revision,
                            embedding = EXCLUDED.embedding
                        """,
                        (image_ids, post_ids, object_keys, created_ats, revisions, embeddings),
                    )

    async def delete_post(self, post_id: int) -> None:
        await self.ensure_collection()
        await self.database.execute(
            f"DELETE FROM ai.{self.table} WHERE post_id = %s", (int(post_id),)
        )

    async def search(self, vector: Sequence[float], limit: int) -> list[dict[str, Any]]:
        requested = int(limit)
        if requested <= 0:
            return []
        await self.ensure_collection()
        values = list(vector)
        query_vector = Vector(values)
        query_half = HalfVector(values)
        candidate_limit = max(requested * 3, 40)
        local_settings: list[tuple[str, str]] = []
        if candidate_limit > 40:
            local_settings.append(("hnsw.ef_search", str(min(candidate_limit, 1000))))
        if self.model_revision is None:
            sql = f"""
            WITH candidates AS (
                SELECT image_id, post_id, object_key, created_at, embedding
                FROM ai.{self.table}
                ORDER BY (embedding::halfvec({self.dimension})) <=> %s
                LIMIT %s
            )
            SELECT image_id, post_id, object_key, created_at,
                   1 - (embedding <=> %s) AS score
            FROM candidates
            ORDER BY embedding <=> %s
            LIMIT %s
            """
            params: tuple[Any, ...] = (
                query_half,
                candidate_limit,
                query_vector,
                query_vector,
                requested,
            )
        else:
            local_settings.append(("hnsw.iterative_scan", "relaxed_order"))
            sql = f"""
            WITH candidates AS (
                SELECT image_id, post_id, object_key, created_at, embedding
                FROM ai.{self.table}
                WHERE model_revision = %s
                ORDER BY (embedding::halfvec({self.dimension})) <=> %s
                LIMIT %s
            )
            SELECT image_id, post_id, object_key, created_at,
                   1 - (embedding <=> %s) AS score
            FROM candidates
            ORDER BY embedding <=> %s
            LIMIT %s
            """
            params = (
                self.model_revision,
                query_half,
                candidate_limit,
                query_vector,
                query_vector,
                requested,
            )
        if local_settings:
            rows = await self.database.fetch_all(sql, params, local_settings=local_settings)
        else:
            rows = await self.database.fetch_all(sql, params)
        return [
            {
                "image_id": int(row["image_id"]),
                "post_id": int(row["post_id"]),
                "object_key": str(row["object_key"]),
                "created_at": row["created_at"].isoformat()
                if isinstance(row["created_at"], datetime)
                else str(row["created_at"]),
                "score": float(row["score"]),
            }
            for row in rows
        ]

    async def close(self) -> None:
        """Store instances share the application-owned database pool."""
        return None

    async def metadata(self) -> dict[str, Any]:
        await self.ensure_collection()
        count = await self.database.fetch_one(
            f"SELECT count(*)::bigint AS count FROM ai.{self.table} "
            "WHERE (%s::text IS NULL OR model_revision = %s)",
            (self.model_revision, self.model_revision),
        )
        index = await self.database.fetch_one(
            f"""
            SELECT EXISTS (
                SELECT 1 FROM pg_indexes
                WHERE schemaname = 'ai' AND indexname = 'idx_ai_{self.table}_post'
            ) AS indexed
            """
        )
        return {
            "collection": self.collection_name,
            "dimension": self.dimension,
            "distance": "Cosine",
            "points_count": int((count or {}).get("count", 0)),
            "post_id_indexed": bool((index or {}).get("indexed", False)),
        }

    async def inventory(self) -> list[dict[str, Any]]:
        return await self.inventory_range()

    async def inventory_range(
        self,
        *,
        after_post_id: int = 0,
        max_post_id: int | None = None,
        limit: int | None = None,
    ) -> list[dict[str, Any]]:
        await self.ensure_collection()
        conditions = ["post_id > %s"]
        params: list[Any] = [int(after_post_id)]
        if max_post_id is not None:
            conditions.append("post_id <= %s")
            params.append(int(max_post_id))
        query = (
            f"SELECT image_id, post_id, model_revision FROM ai.{self.table} "
            f"WHERE {' AND '.join(conditions)} "
            "ORDER BY post_id, image_id"
        )
        if limit is not None:
            query += " LIMIT %s"
            params.append(int(limit))
        rows = await self.database.fetch_all(query, tuple(params))
        return [
            {
                "image_id": int(row["image_id"]),
                "post_id": int(row["post_id"]),
                "model_revision": str(row["model_revision"]),
            }
            for row in rows
        ]


def image_payload(
    post_id: int,
    image_id: int,
    object_key: str,
    created_at: datetime | str,
    model_revision: str = "",
) -> dict[str, Any]:
    timestamp = created_at.isoformat() if isinstance(created_at, datetime) else str(created_at)
    return {
        "post_id": int(post_id),
        "image_id": int(image_id),
        "object_key": object_key,
        "created_at": timestamp,
        "model_revision": model_revision,
    }
