import hashlib
import json
from unittest.mock import Mock

import numpy as np
import pytest

from app.rag.embedding import TextEmbedder


class FakeModel:
    passage_calls = []

    def passage_embed(self, documents, batch_size=None):
        self.passage_calls.append((list(documents), batch_size))
        return iter([np.ones(512, dtype=np.float32) for _ in documents])

    def query_embed(self, questions):
        return iter([np.ones(512, dtype=np.float32) for _ in questions])


class FakeFactory:
    calls = []

    def __new__(cls, **kwargs):
        cls.calls.append(kwargs)
        return FakeModel()


def test_fastembed_wrapper_is_lazy_normalized_and_configured(monkeypatch):
    FakeFactory.calls.clear()
    FakeModel.passage_calls.clear()
    monkeypatch.setattr("app.rag.embedding.settings.embedding_batch_size", 4)
    embedder = TextEmbedder(
        model_name="BAAI/bge-small-zh-v1.5",
        cache_dir="/tmp/text-models",
        model_factory=FakeFactory,
    )
    assert not embedder.loaded
    query = embedder.embed_query("怎么拍夜景？")
    documents = embedder.embed_documents(["使用三脚架。", "保持低感光度。"])
    embedder.embed_documents(["手动批次。"], batch_size=2)
    assert embedder.loaded
    assert FakeFactory.calls == [
        {"model_name": "BAAI/bge-small-zh-v1.5", "cache_dir": "/tmp/text-models"}
    ]
    assert FakeModel.passage_calls == [
        (["使用三脚架。", "保持低感光度。"], 4),
        (["手动批次。"], 2),
    ]
    assert len(query) == 512
    assert abs(np.linalg.norm(query) - 1.0) < 1e-5
    assert abs(np.linalg.norm(documents[0]) - 1.0) < 1e-5


def test_onnx_text_bundle_resolution_and_manifest_verification(tmp_path):
    from app.rag.embedding import _resolve_onnx_text_bundle, _verify_text_manifest

    bundle = tmp_path / "fast-bge-small-zh-v1.5"
    bundle.mkdir()
    model_file = bundle / "model_optimized.onnx"
    tok_file = bundle / "tokenizer.json"
    model_file.write_bytes(b"fake-onnx-bytes")
    tok_file.write_text("{}", encoding="utf-8")

    root, onnx_path, tok_path = _resolve_onnx_text_bundle(
        artifact_dir=None, cache_dir=str(tmp_path), model_name="BAAI/bge-small-zh-v1.5"
    )
    assert root == bundle.resolve()
    assert onnx_path == model_file.resolve()
    assert tok_path == tok_file.resolve()

    # Valid manifest passes verification and returns sha256 revision.
    manifest = {
        "files": {
            "model_optimized.onnx": hashlib.sha256(b"fake-onnx-bytes").hexdigest(),
            "tokenizer.json": hashlib.sha256(b"{}").hexdigest(),
        }
    }
    (bundle / "manifest.json").write_text(json.dumps(manifest), encoding="utf-8")
    rev = _verify_text_manifest(bundle)
    assert rev and len(rev) == 64

    # Checksum mismatch raises ValueError.
    model_file.write_bytes(b"tampered")
    with pytest.raises(ValueError, match="checksum mismatch"):
        _verify_text_manifest(bundle)

    # Path traversal in manifest raises ValueError.
    (bundle / "manifest.json").write_text(
        json.dumps({"files": {"../escape.onnx": "deadbeef"}}), encoding="utf-8"
    )
    with pytest.raises(ValueError, match="invalid text artifact filename"):
        _verify_text_manifest(bundle)


def test_text_embedder_verifies_artifacts_without_loading(monkeypatch, tmp_path):
    loader = Mock(side_effect=AssertionError("preflight must not load ONNX"))
    monkeypatch.setattr("app.rag.embedding.OnnxTextModel", loader)
    bundle = tmp_path / "offline"
    bundle.mkdir()
    model = bundle / "model.onnx"
    tokenizer = bundle / "tokenizer.json"
    model.write_bytes(b"fake-onnx")
    tokenizer.write_bytes(b"{}")
    manifest = {
        "files": {
            path.name: hashlib.sha256(path.read_bytes()).hexdigest() for path in (model, tokenizer)
        }
    }
    (bundle / "manifest.json").write_text(json.dumps(manifest), encoding="utf-8")
    embedder = TextEmbedder(artifact_dir=str(bundle), cache_dir="")

    embedder.verify_artifacts()
    assert not embedder.loaded

    model.write_bytes(b"tampered")
    with pytest.raises(ValueError, match="checksum mismatch: model.onnx"):
        embedder.verify_artifacts()

    tokenizer.unlink()
    with pytest.raises(FileNotFoundError, match="ONNX bundle not found"):
        embedder.verify_artifacts()

    TextEmbedder(artifact_dir="", cache_dir=str(bundle)).verify_artifacts()
    loader.assert_not_called()


def test_onnx_text_model_encode_batch_cls_pools_and_l2_normalizes():
    from app.rag.embedding import OnnxTextModel

    class FakeEncoding:
        def __init__(self, ids):
            self.ids = ids
            self.attention_mask = [1] * len(ids)
            self.type_ids = [0] * len(ids)

    class FakeTokenizer:
        def encode_batch(self, texts):
            return [FakeEncoding([101, 200 + i, 102]) for i, _ in enumerate(texts)]

    class FakeSession:
        def __init__(self, out):
            self._out = out

        def run(self, _output_names, _feed):
            return [self._out]

    model = OnnxTextModel.__new__(OnnxTextModel)
    model._tokenizer = FakeTokenizer()
    model._input_names = ("input_ids", "attention_mask", "token_type_ids")
    # 3D output (batch=2, seq=3, dim=4); CLS token is index 0.
    raw = np.array(
        [
            [[3.0, 4.0, 0.0, 0.0], [9.0, 9.0, 9.0, 9.0], [1.0, 1.0, 1.0, 1.0]],
            [[0.0, 0.0, 6.0, 8.0], [2.0, 2.0, 2.0, 2.0], [3.0, 3.0, 3.0, 3.0]],
        ],
        dtype=np.float32,
    )
    model._session = FakeSession(raw)

    vecs = list(model.passage_embed(["a", "b"], batch_size=2))
    assert len(vecs) == 2
    assert np.allclose(vecs[0], np.array([0.6, 0.8, 0.0, 0.0], dtype=np.float32), atol=1e-6)
    assert np.allclose(vecs[1], np.array([0.0, 0.0, 0.6, 0.8], dtype=np.float32), atol=1e-6)
    assert all(abs(float(np.linalg.norm(v)) - 1.0) < 1e-6 for v in vecs)

    # Zero-norm CLS vector must raise ValueError.
    model._session = FakeSession(np.zeros((1, 3, 4), dtype=np.float32))
    with pytest.raises(ValueError, match="zero norm"):
        list(model.query_embed("zero"))
