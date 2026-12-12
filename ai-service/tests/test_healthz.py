from types import SimpleNamespace
from unittest.mock import AsyncMock, Mock

import pytest
from fastapi import FastAPI
from httpx import ASGITransport, AsyncClient

from app import main
from app.rag.pipeline import Citation, RAGAnswer

app = main.app


@pytest.mark.asyncio
async def test_healthz():
    transport = ASGITransport(app=app)
    async with AsyncClient(transport=transport, base_url="http://test") as client:
        resp = await client.get("/healthz")
        assert resp.status_code == 200
        data = resp.json()
        assert data["status"] == "ok"
        assert data["service"] == "shareo-ai"


@pytest.mark.asyncio
@pytest.mark.parametrize("text_artifact_dir", ["", "/text-artifacts"])
async def test_lifespan_stops_work_before_closing_dependencies(monkeypatch, text_artifact_dir):
    shutdown = []

    def record_step(name):
        return AsyncMock(side_effect=lambda: shutdown.append(name))

    runtime = SimpleNamespace(start=AsyncMock(), stop=record_step("runtime.stop"))
    scheduler = SimpleNamespace(drain=record_step("scheduler.drain"))
    database = SimpleNamespace(open=AsyncMock(), close=record_step("database.close"))
    llm = SimpleNamespace(close=record_step("llm.close"))
    agent = SimpleNamespace(http=SimpleNamespace(aclose=record_step("agent.http.aclose")))

    verify_text_artifacts = Mock()
    monkeypatch.setattr(main.text_embedder, "verify_artifacts", verify_text_artifacts)
    monkeypatch.setattr(main.settings, "text_artifact_dir", text_artifact_dir)
    monkeypatch.setattr(main.settings, "image_backend", "torch")
    monkeypatch.setattr(main.settings, "embedding_warmup", False)
    monkeypatch.setattr(main, "WorkerRuntime", lambda *args, **kwargs: runtime)
    monkeypatch.setattr(main, "inference_scheduler", scheduler)
    monkeypatch.setattr(main, "vector_database", database)
    monkeypatch.setattr(main.vector_store, "ensure_collection", AsyncMock())
    monkeypatch.setattr(main.text_vector_store, "ensure_collection", AsyncMock())
    monkeypatch.setattr(main, "llm_provider", llm)
    monkeypatch.setattr(main, "agent_tool_runtime", agent)
    monkeypatch.setattr(main, "rag_pipeline", SimpleNamespace())

    async with main.lifespan(FastAPI()):
        if text_artifact_dir:
            verify_text_artifacts.assert_called_once_with()
        else:
            verify_text_artifacts.assert_not_called()
        runtime.start.assert_awaited_once()
        assert shutdown == []

    assert shutdown == [
        "runtime.stop",
        "scheduler.drain",
        "llm.close",
        "agent.http.aclose",
        "database.close",
    ]


@pytest.mark.asyncio
async def test_lifespan_refuses_invalid_text_artifacts(monkeypatch, tmp_path):
    monkeypatch.setattr(main.settings, "image_backend", "torch")
    monkeypatch.setattr(main.settings, "text_artifact_dir", str(tmp_path))
    monkeypatch.setattr(
        main, "text_embedder", main.TextEmbedder(artifact_dir=str(tmp_path), cache_dir="")
    )
    open_database = AsyncMock()
    monkeypatch.setattr(main.vector_database, "open", open_database)

    with pytest.raises(FileNotFoundError, match="ONNX bundle not found"):
        async with main.lifespan(FastAPI()):
            pytest.fail("startup succeeded with a missing text model")

    open_database.assert_not_awaited()


@pytest.mark.asyncio
async def test_readyz_ready(monkeypatch):
    monkeypatch.setattr(main, "check_redis", AsyncMock())
    monkeypatch.setattr(main, "check_postgres_vector", AsyncMock())
    transport = ASGITransport(app=app)
    async with AsyncClient(transport=transport, base_url="http://test") as client:
        resp = await client.get("/readyz")
    assert resp.status_code == 200
    assert resp.json()["status"] == "ready"


@pytest.mark.asyncio
async def test_readyz_degraded(monkeypatch):
    monkeypatch.setattr(main, "check_redis", AsyncMock(side_effect=RuntimeError("offline")))
    monkeypatch.setattr(main, "check_postgres_vector", AsyncMock())
    transport = ASGITransport(app=app)
    async with AsyncClient(transport=transport, base_url="http://test") as client:
        resp = await client.get("/readyz")
    assert resp.status_code == 503
    assert resp.json()["dependencies"]["redis"] == "unavailable"


@pytest.mark.asyncio
async def test_postgres_vector_readiness_opens_shared_pool(monkeypatch):
    database = AsyncMock()
    monkeypatch.setattr(main, "vector_database", database)
    await main.check_postgres_vector()
    database.open.assert_awaited_once()
    database.ping.assert_awaited_once()


@pytest.mark.asyncio
async def test_search_readyz_reports_warming(monkeypatch):
    monkeypatch.setattr(main.settings, "internal_token", "secret")
    monkeypatch.setattr(main.embedder, "_model", None)
    monkeypatch.setattr(main.embedder, "_state", "loading")
    monkeypatch.setattr(
        main.app.state,
        "worker_runtime",
        SimpleNamespace(status=lambda: {main.STREAM_INDEX_POST: "running"}),
        raising=False,
    )
    transport = ASGITransport(app=app)
    async with AsyncClient(transport=transport, base_url="http://test") as client:
        resp = await client.get("/readyz/image-search", headers={"X-Internal-Token": "secret"})
    assert resp.status_code == 503
    assert resp.json()["status"] == "warming"


@pytest.mark.asyncio
@pytest.mark.parametrize("unsafe", ["shareo-local-internal", "replace-with-a-random-value"])
async def test_internal_endpoints_reject_known_placeholder_tokens(monkeypatch, unsafe):
    monkeypatch.setattr(main.settings, "internal_token", unsafe)
    transport = ASGITransport(app=app)
    async with AsyncClient(transport=transport, base_url="http://test") as client:
        resp = await client.get("/readyz/image-search", headers={"X-Internal-Token": unsafe})
    assert resp.status_code == 503


@pytest.mark.asyncio
async def test_search_readyz_reports_model_and_collection(monkeypatch):
    monkeypatch.setattr(main.settings, "internal_token", "secret")
    monkeypatch.setattr(main.embedder, "_model", object())
    monkeypatch.setattr(main.embedder, "_state", "ready")
    monkeypatch.setattr(
        main.app.state,
        "worker_runtime",
        SimpleNamespace(status=lambda: {main.STREAM_INDEX_POST: "running"}),
        raising=False,
    )
    store = AsyncMock()
    store.metadata.return_value = {"collection": "images", "dimension": 512}
    monkeypatch.setattr(main, "vector_store", store)
    transport = ASGITransport(app=app)
    async with AsyncClient(transport=transport, base_url="http://test") as client:
        resp = await client.get("/readyz/image-search", headers={"X-Internal-Token": "secret"})
    assert resp.status_code == 200
    assert resp.json()["vector_store"]["dimension"] == 512
    assert resp.json()["consumer"] == "running"


@pytest.mark.asyncio
async def test_image_search_readyz_reports_stopped_consumer(monkeypatch):
    monkeypatch.setattr(main.settings, "internal_token", "secret")
    monkeypatch.setattr(main.embedder, "_model", object())
    monkeypatch.setattr(main.embedder, "_state", "ready")
    monkeypatch.setattr(
        main.app.state,
        "worker_runtime",
        SimpleNamespace(status=lambda: {main.STREAM_INDEX_POST: "stopped"}),
        raising=False,
    )
    transport = ASGITransport(app=app)
    async with AsyncClient(transport=transport, base_url="http://test") as client:
        resp = await client.get("/readyz/image-search", headers={"X-Internal-Token": "secret"})
    assert resp.status_code == 503
    assert resp.json()["consumer"] == "stopped"


@pytest.mark.asyncio
async def test_image_search_rejects_blank_query_before_model_load(monkeypatch):
    monkeypatch.setattr(main.settings, "internal_token", "secret")
    transport = ASGITransport(app=app)
    async with AsyncClient(transport=transport, base_url="http://test") as client:
        resp = await client.post(
            "/v1/search/images",
            headers={"X-Internal-Token": "secret"},
            json={"query": "   ", "limit": 10},
        )
    assert resp.status_code == 422


@pytest.mark.asyncio
async def test_rag_readyz_requires_llm_configuration(monkeypatch):
    monkeypatch.setattr(main.settings, "internal_token", "secret")
    monkeypatch.setattr(main.text_embedder, "_model", object())
    monkeypatch.setattr(main.text_embedder, "_state", "ready")
    monkeypatch.setattr(main.llm_provider, "base_url", "")
    monkeypatch.setattr(main.llm_provider, "api_key", "")
    monkeypatch.setattr(
        main.app.state,
        "worker_runtime",
        SimpleNamespace(
            status=lambda: {
                main.STREAM_INDEX_POST: "running",
                main.STREAM_BOT_TASKS: "running",
            }
        ),
        raising=False,
    )
    transport = ASGITransport(app=app)
    async with AsyncClient(transport=transport, base_url="http://test") as client:
        resp = await client.get("/readyz/rag", headers={"X-Internal-Token": "secret"})
    assert resp.status_code == 503
    assert resp.json()["llm"] == "missing_configuration"


@pytest.mark.asyncio
async def test_rag_readyz_reports_model_collection_and_provider(monkeypatch):
    monkeypatch.setattr(main.settings, "internal_token", "secret")
    monkeypatch.setattr(main.text_embedder, "_model", object())
    monkeypatch.setattr(main.text_embedder, "_state", "ready")
    monkeypatch.setattr(main.llm_provider, "base_url", "http://llm/v1")
    monkeypatch.setattr(main.llm_provider, "api_key", "secret")
    monkeypatch.setattr(
        main.app.state,
        "worker_runtime",
        SimpleNamespace(
            status=lambda: {
                main.STREAM_INDEX_POST: "running",
                main.STREAM_BOT_TASKS: "running",
            }
        ),
        raising=False,
    )
    store = AsyncMock()
    store.metadata.return_value = {"collection": "post_chunks", "dimension": 512}
    monkeypatch.setattr(main, "text_vector_store", store)
    transport = ASGITransport(app=app)
    async with AsyncClient(transport=transport, base_url="http://test") as client:
        resp = await client.get("/readyz/rag", headers={"X-Internal-Token": "secret"})
    assert resp.status_code == 200
    assert resp.json()["vector_store"]["collection"] == "post_chunks"
    assert resp.json()["bot_consumer"] == "running"


@pytest.mark.asyncio
async def test_rag_readyz_degrades_when_bot_consumer_stopped(monkeypatch):
    monkeypatch.setattr(main.settings, "internal_token", "secret")
    monkeypatch.setattr(main.text_embedder, "_model", object())
    monkeypatch.setattr(main.text_embedder, "_state", "ready")
    monkeypatch.setattr(main.llm_provider, "base_url", "http://llm/v1")
    monkeypatch.setattr(main.llm_provider, "api_key", "secret")
    monkeypatch.setattr(
        main.app.state,
        "worker_runtime",
        SimpleNamespace(
            status=lambda: {
                main.STREAM_INDEX_POST: "running",
                main.STREAM_BOT_TASKS: "stopped",
            }
        ),
        raising=False,
    )
    transport = ASGITransport(app=app)
    async with AsyncClient(transport=transport, base_url="http://test") as client:
        resp = await client.get("/readyz/rag", headers={"X-Internal-Token": "secret"})
    assert resp.status_code == 503
    assert resp.json()["status"] == "degraded"
    assert resp.json()["bot_consumer"] == "stopped"


@pytest.mark.asyncio
async def test_rag_answer_returns_only_pipeline_citations(monkeypatch):
    monkeypatch.setattr(main.settings, "internal_token", "secret")
    monkeypatch.setattr(main.llm_provider, "base_url", "http://llm/v1")
    monkeypatch.setattr(main.llm_provider, "api_key", "secret")
    pipeline = AsyncMock()
    pipeline.answer.return_value = RAGAnswer(
        "使用三脚架。",
        [Citation(post_id=7, chunk_id="7:0", excerpt="夜景使用三脚架。", score=0.9)],
    )
    monkeypatch.setattr(main, "rag_pipeline", pipeline)
    transport = ASGITransport(app=app)
    async with AsyncClient(transport=transport, base_url="http://test") as client:
        resp = await client.post(
            "/v1/rag/answer",
            headers={"X-Internal-Token": "secret"},
            json={"question": "夜景怎么拍？", "history": [], "top_k": 8},
        )
    assert resp.status_code == 200
    assert resp.json()["citations"][0]["chunk_id"] == "7:0"


@pytest.mark.asyncio
async def test_rag_answer_rejects_missing_provider_before_retrieval(monkeypatch):
    monkeypatch.setattr(main.settings, "internal_token", "secret")
    monkeypatch.setattr(main.llm_provider, "base_url", "")
    monkeypatch.setattr(main.llm_provider, "api_key", "")
    pipeline = AsyncMock()
    monkeypatch.setattr(main, "rag_pipeline", pipeline)
    transport = ASGITransport(app=app)
    async with AsyncClient(transport=transport, base_url="http://test") as client:
        resp = await client.post(
            "/v1/rag/answer",
            headers={"X-Internal-Token": "secret"},
            json={"question": "问题", "history": [], "top_k": 8},
        )
    assert resp.status_code == 503
    pipeline.answer.assert_not_awaited()


@pytest.mark.asyncio
async def test_agent_readyz_reports_versions_and_requires_provider(monkeypatch):
    monkeypatch.setattr(main.settings, "internal_token", "secret")
    monkeypatch.setattr(main.settings, "agent_enabled", True)
    monkeypatch.setattr(main.llm_provider, "base_url", "http://llm/v1")
    monkeypatch.setattr(main.llm_provider, "api_key", "secret")
    monkeypatch.setattr(
        main.app.state,
        "worker_runtime",
        SimpleNamespace(
            status=lambda: {
                main.STREAM_INDEX_POST: "running",
                main.STREAM_BOT_TASKS: "running",
            }
        ),
        raising=False,
    )
    store = AsyncMock()
    store.metadata.return_value = {"collection": "post_chunks"}
    monkeypatch.setattr(main, "text_vector_store", store)
    transport = ASGITransport(app=app)
    async with AsyncClient(transport=transport, base_url="http://test") as client:
        resp = await client.get("/readyz/agent", headers={"X-Internal-Token": "secret"})
    assert resp.status_code == 200
    assert resp.json()["status"] == "ready"
    assert resp.json()["rag_consumer"] == "running"
    assert resp.json()["bot_consumer"] == "running"
    assert resp.json()["trace_version"] == main.settings.agent_trace_version
    assert resp.json()["image_model"]["model"] == main.embedder.model_name
    assert len(resp.json()["source_fingerprint"]) == 64
    assert resp.json()["process_started_at"].endswith("+00:00")


@pytest.mark.asyncio
@pytest.mark.parametrize(
    ("rag_state", "bot_state"),
    [("stopped", "running"), ("running", "stopped")],
)
async def test_agent_readyz_degrades_when_consumer_stopped(monkeypatch, rag_state, bot_state):
    monkeypatch.setattr(main.settings, "internal_token", "secret")
    monkeypatch.setattr(main.settings, "agent_enabled", True)
    monkeypatch.setattr(main.llm_provider, "base_url", "http://llm/v1")
    monkeypatch.setattr(main.llm_provider, "api_key", "secret")
    monkeypatch.setattr(
        main.app.state,
        "worker_runtime",
        SimpleNamespace(
            status=lambda: {
                main.STREAM_INDEX_POST: rag_state,
                main.STREAM_BOT_TASKS: bot_state,
            }
        ),
        raising=False,
    )
    transport = ASGITransport(app=app)
    async with AsyncClient(transport=transport, base_url="http://test") as client:
        resp = await client.get("/readyz/agent", headers={"X-Internal-Token": "secret"})
    assert resp.status_code == 503
    assert resp.json()["status"] == "degraded"
    assert resp.json()["rag_consumer"] == rag_state
    assert resp.json()["bot_consumer"] == bot_state


@pytest.mark.asyncio
async def test_agent_readyz_degrades_when_disabled(monkeypatch):
    monkeypatch.setattr(main.settings, "internal_token", "secret")
    monkeypatch.setattr(main.settings, "agent_enabled", False)
    transport = ASGITransport(app=app)
    async with AsyncClient(transport=transport, base_url="http://test") as client:
        resp = await client.get("/readyz/agent", headers={"X-Internal-Token": "secret"})
    assert resp.status_code == 503
    assert resp.json()["status"] == "degraded"
