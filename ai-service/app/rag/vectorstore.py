"""PostgreSQL/pgvector operations for approved post text chunks."""

import uuid
from collections.abc import Sequence
from typing import Any

from pgvector import HalfVector, Vector

from app.core.pgvector import PostgresVectorDatabase

COLLECTION_NAME = "post_chunks"
VECTOR_SIZE = 512
POINT_NAMESPACE = uuid.UUID("e59602e9-cc92-58c3-88e1-2078dd174a3d")


def point_id(chunk_id: str) -> str:
    return str(uuid.uuid5(POINT_NAMESPACE, chunk_id))


class TextVectorStore:
    def __init__(
        self, database: PostgresVectorDatabase, collection_name: str = COLLECTION_NAME
    ) -> None:
        self.database = database
        self.collection_name = collection_name
        self._schema_validated = False

    async def ensure_collection(self) -> None:
        if self._schema_validated:
            return
        await self.validate_schema()
        self._schema_validated = True

    async def validate_schema(self) -> None:
        row = await self.database.fetch_one(
            """
            SELECT format_type(a.atttypid, a.atttypmod) AS type_name
            FROM pg_attribute AS a
            WHERE a.attrelid = 'ai.post_chunk_embeddings'::regclass
              AND a.attname = 'embedding'
              AND NOT a.attisdropped
            """
        )
        if row is None or str(row.get("type_name", "")) != f"vector({VECTOR_SIZE})":
            raise RuntimeError(
                "incompatible post_chunks vector column: "
                f"expected vector({VECTOR_SIZE}), got {row.get('type_name') if row else 'missing'}"
            )

    async def ensure_payload_indexes(self) -> None:
        await self.ensure_collection()

    async def replace_post(self, post_id: int, points: Sequence[dict[str, Any]]) -> None:
        await self.ensure_collection()
        async with self.database.transaction() as connection:
            async with connection.cursor() as cursor:
                await cursor.execute(
                    "DELETE FROM ai.post_chunk_embeddings WHERE post_id = %s", (int(post_id),)
                )
                if points:
                    ids = [point_id(str(item["payload"]["chunk_id"])) for item in points]
                    post_ids = [int(post_id) for _ in points]
                    chunk_ids = [str(item["payload"]["chunk_id"]) for item in points]
                    chunk_texts = [str(item["payload"]["chunk_text"]) for item in points]
                    model_names = [str(item["payload"].get("model_name", "")) for item in points]
                    model_revisions = [
                        str(
                            item["payload"].get(
                                "model_revision", item["payload"].get("model_name", "")
                            )
                        )
                        for item in points
                    ]
                    content_hashes = [
                        str(item["payload"].get("source_content_hash", "")) for item in points
                    ]
                    chunk_versions = [
                        str(item["payload"].get("chunk_version", "")) for item in points
                    ]
                    chunk_counts = [
                        int(item["payload"].get("chunk_count", len(points))) for item in points
                    ]
                    created_ats = [item["payload"].get("created_at") for item in points]
                    embeddings = [Vector(list(item["vector"])) for item in points]
                    await cursor.execute(
                        """
                        INSERT INTO ai.post_chunk_embeddings
                            (id, post_id, chunk_id, chunk_text, model_name, model_revision,
                             source_content_hash, chunk_version, chunk_count, created_at, embedding)
                        SELECT * FROM unnest(
                            %s::uuid[],
                            %s::bigint[],
                            %s::text[],
                            %s::text[],
                            %s::text[],
                            %s::text[],
                            %s::text[],
                            %s::text[],
                            %s::integer[],
                            %s::timestamptz[],
                            %s::vector[]
                        )
                        ON CONFLICT (chunk_id) DO UPDATE SET
                            post_id = EXCLUDED.post_id,
                            chunk_text = EXCLUDED.chunk_text,
                            model_name = EXCLUDED.model_name,
                            model_revision = EXCLUDED.model_revision,
                            source_content_hash = EXCLUDED.source_content_hash,
                            chunk_version = EXCLUDED.chunk_version,
                            chunk_count = EXCLUDED.chunk_count,
                            created_at = EXCLUDED.created_at,
                            embedding = EXCLUDED.embedding
                        """,
                        (
                            ids,
                            post_ids,
                            chunk_ids,
                            chunk_texts,
                            model_names,
                            model_revisions,
                            content_hashes,
                            chunk_versions,
                            chunk_counts,
                            created_ats,
                            embeddings,
                        ),
                    )

    async def delete_post(self, post_id: int) -> None:
        await self.ensure_collection()
        await self.database.execute(
            "DELETE FROM ai.post_chunk_embeddings WHERE post_id = %s", (int(post_id),)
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
        sql = f"""
            WITH candidates AS (
                SELECT post_id, chunk_id, chunk_text, embedding
                FROM ai.post_chunk_embeddings
                ORDER BY (embedding::halfvec({VECTOR_SIZE})) <=> %s
                LIMIT %s
            )
            SELECT post_id, chunk_id, chunk_text,
                   1 - (embedding <=> %s) AS score
            FROM candidates
            ORDER BY embedding <=> %s
            LIMIT %s
            """
        params = (query_half, candidate_limit, query_vector, query_vector, requested)
        if candidate_limit > 40:
            rows = await self.database.fetch_all(
                sql,
                params,
                local_settings=[("hnsw.ef_search", str(min(candidate_limit, 1000)))],
            )
        else:
            rows = await self.database.fetch_all(sql, params)
        return [
            {
                "post_id": int(row["post_id"]),
                "chunk_id": str(row["chunk_id"]),
                "chunk_text": str(row["chunk_text"]),
                "score": float(row["score"]),
            }
            for row in rows
        ]

    async def metadata(self) -> dict[str, Any]:
        await self.ensure_collection()
        count = await self.database.fetch_one(
            "SELECT count(*)::bigint AS count FROM ai.post_chunk_embeddings"
        )
        return {
            "collection": self.collection_name,
            "dimension": VECTOR_SIZE,
            "distance": "Cosine",
            "points_count": int((count or {}).get("count", 0)),
            "payload_indexes": ["chunk_id", "post_id"],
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
            "SELECT post_id, chunk_id, model_name, model_revision, "
            "source_content_hash, chunk_version, chunk_count "
            "FROM ai.post_chunk_embeddings "
            f"WHERE {' AND '.join(conditions)} "
            "ORDER BY post_id, chunk_id"
        )
        if limit is not None:
            query += " LIMIT %s"
            params.append(int(limit))
        rows = await self.database.fetch_all(query, tuple(params))
        return [
            {
                "post_id": int(row["post_id"]),
                "chunk_id": str(row["chunk_id"]),
                "model_name": str(row["model_name"]),
                "model_revision": str(row.get("model_revision") or row["model_name"]),
                "source_content_hash": str(row.get("source_content_hash", "")),
                "chunk_version": str(row.get("chunk_version", "")),
                "chunk_count": int(row.get("chunk_count", 0)),
            }
            for row in rows
        ]

    async def close(self) -> None:
        return None
