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
