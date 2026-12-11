"""Stage 4B unit tests: quantized text bundle loading, revision invariance, and reconcile diff."""

from __future__ import annotations

import hashlib
import json
from pathlib import Path

import numpy as np
import pytest

from app.commands.reconcile_index import build_text_desired_entry, calculate_text_diff
from app.core.query_cache import QueryEmbeddingCache
from app.rag.embedding import TextEmbedder


def _write_fake_bundle(
    root: Path,
    *,
    model_filename: str = "model.onnx",
    model_bytes: bytes = b"int8-onnx-payload",
    with_manifest: bool = True,
) -> Path:
    root.mkdir(parents=True, exist_ok=True)
    model_path = root / model_filename
    tok_path = root / "tokenizer.json"
    model_path.write_bytes(model_bytes)
    tok_path.write_text("{}", encoding="utf-8")
    if with_manifest:
        manifest = {
            "model_name": "BAAI/bge-small-zh-v1.5",
            "quantization": "dynamic-int8",
            "weight_type": "qint8",
            "files": {
                model_filename: hashlib.sha256(model_bytes).hexdigest(),
                "tokenizer.json": hashlib.sha256(b"{}").hexdigest(),
            },
        }
        (root / "manifest.json").write_text(
            json.dumps(manifest, indent=2, sort_keys=True) + "\n", encoding="utf-8"
        )
    return root


def test_text_embedder_reads_artifact_dir_env_and_keeps_revision_invariant(tmp_path, monkeypatch):
    bundle = _write_fake_bundle(tmp_path / "bge-int8")
    expected_rev = hashlib.sha256((bundle / "manifest.json").read_bytes()).hexdigest()

    monkeypatch.setattr("app.rag.embedding.settings.text_artifact_dir", str(bundle))
    monkeypatch.setattr("app.rag.embedding.settings.text_model_cache_dir", "")

    loaded_args: list[dict] = []

    class FakeOnnxTextModel:
        def __init__(self, *, model_name, artifact_dir=None, cache_dir=None, threads=None):
            loaded_args.append(
                {
                    "model_name": model_name,
                    "artifact_dir": artifact_dir,
                    "cache_dir": cache_dir,
                    "threads": threads,
                }
            )
            self.manifest_revision = expected_rev

        def query_embed(self, queries, batch_size=8):
            return iter([np.ones(512, dtype=np.float32) for _ in queries])

        def passage_embed(self, documents, batch_size=8):
            return iter([np.ones(512, dtype=np.float32) for _ in documents])

    monkeypatch.setattr("app.rag.embedding.OnnxTextModel", FakeOnnxTextModel)

    embedder = TextEmbedder(query_cache=QueryEmbeddingCache(max_entries=16, max_bytes=1024 * 1024))
    assert embedder.revision == expected_rev
    assert not embedder.loaded

    vec = embedder.embed_query("量化文本模型测试")
    assert embedder.loaded
    assert embedder.revision == expected_rev
    assert len(vec) == 512
    assert loaded_args == [
        {
            "model_name": "BAAI/bge-small-zh-v1.5",
            "artifact_dir": str(bundle),
            "cache_dir": None,
            "threads": None,
        }
    ]


def test_reconcile_detects_fp32_to_int8_revision_change(tmp_path):
    fp32_dir = _write_fake_bundle(
        tmp_path / "bge-fp32",
        model_filename="model_optimized.onnx",
        model_bytes=b"fp32-payload",
        with_manifest=False,
    )
    int8_dir = _write_fake_bundle(
        tmp_path / "bge-int8",
        model_filename="model.onnx",
        model_bytes=b"int8-payload",
        with_manifest=True,
    )

    fp32_embedder = TextEmbedder(artifact_dir=str(fp32_dir), cache_dir="")
    int8_embedder = TextEmbedder(artifact_dir=str(int8_dir), cache_dir="")

    assert fp32_embedder.revision == "BAAI/bge-small-zh-v1.5"
    assert int8_embedder.revision != fp32_embedder.revision
    assert len(int8_embedder.revision) == 64

    entry = build_text_desired_entry(42, "一段用于验证动态 INT8 版本变更触发重建的社区正文。")
    assert entry is not None
    desired = {42: entry}
    fp32_inventory = [
        {
            "post_id": 42,
            "chunk_id": "42:0",
            "model_name": fp32_embedder.model_name,
            "model_revision": fp32_embedder.revision,
            "source_content_hash": entry["source_content_hash"],
            "chunk_version": entry["chunk_version"],
            "chunk_count": entry["chunk_count"],
        }
    ]

    # Same revision -> no repair; switched to INT8 bundle -> repair post 42.
    repair_fp32, stale_fp32 = calculate_text_diff(
        desired, fp32_inventory, fp32_embedder.model_name, model_revision=fp32_embedder.revision
    )
    repair_int8, stale_int8 = calculate_text_diff(
        desired, fp32_inventory, int8_embedder.model_name, model_revision=int8_embedder.revision
    )
    assert (repair_fp32, stale_fp32) == ([], [])
    assert (repair_int8, stale_int8) == ([42], [])


def test_query_cache_isolates_fp32_and_int8_revisions(tmp_path, monkeypatch):
    fp32_dir = _write_fake_bundle(tmp_path / "fp32", with_manifest=False)
    int8_dir = _write_fake_bundle(tmp_path / "int8", with_manifest=True)
    shared_cache = QueryEmbeddingCache(max_entries=16, max_bytes=1024 * 1024)

    class TagModel:
        def __init__(self, *, model_name, artifact_dir=None, cache_dir=None, threads=None):
            self.tag = 1.0 if artifact_dir == str(fp32_dir) else -1.0

        def query_embed(self, queries, batch_size=8):
            vec = np.zeros(512, dtype=np.float32)
            vec[0] = self.tag
            return iter([vec for _ in queries])

    monkeypatch.setattr("app.rag.embedding.OnnxTextModel", TagModel)

    fp32_emb = TextEmbedder(artifact_dir=str(fp32_dir), cache_dir="", query_cache=shared_cache)
    int8_emb = TextEmbedder(artifact_dir=str(int8_dir), cache_dir="", query_cache=shared_cache)

    v_fp32 = fp32_emb.embed_query("相同查询")
    v_int8 = int8_emb.embed_query("相同查询")
    assert v_fp32[0] == pytest.approx(1.0)
    assert v_int8[0] == pytest.approx(-1.0)


def test_quantize_text_encoder_mixed_preset_and_node_exclusion():
    import importlib.util

    script_path = Path(__file__).resolve().parents[2] / "scripts" / "quantize_text_encoder.py"
    spec = importlib.util.spec_from_file_location("quantize_text_encoder", script_path)
    assert spec is not None and spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)

    assert module.QUANT_PRESETS["mixed"] == ["MatMul", "Gemm", "Gather"]
    assert module.QUANT_PRESETS["conservative"] == ["MatMul", "Gemm"]
    assert module.QUANT_PRESETS["full"] is None

    graph_nodes = [
        "Attention_0",
        "/encoder/layer.0/output/dense/MatMul",
        "/encoder/layer.3/intermediate/dense/MatMul",
        "/encoder/layer.3/output/dense/MatMul",
    ]
    excluded = module.resolve_nodes_to_exclude(
        graph_nodes,
        nodes_to_exclude=[" Attention_0 ", ""],
        exclude_node_patterns=["layer.3"],
    )
    assert excluded == [
        "/encoder/layer.3/intermediate/dense/MatMul",
        "/encoder/layer.3/output/dense/MatMul",
        "Attention_0",
    ]
