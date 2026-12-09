import numpy as np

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
    import hashlib
    import json
    import pytest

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
