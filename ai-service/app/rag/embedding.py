"""Direct ONNX Runtime + tokenizers wrapper for Chinese passage and query vectors.

Replaces FastEmbed and its transitive dependencies (huggingface-hub, tqdm, loguru)
while preserving exact numerical compatibility with BAAI/bge-small-zh-v1.5
(CLS pooling + L2 normalization, max 512 tokens, dynamic batch padding).
"""

from __future__ import annotations

import hashlib
import json
import logging
import time
from collections.abc import Iterable, Iterator, Sequence
from pathlib import Path
from threading import Lock
from typing import Any

import numpy as np

from app.config import settings
from app.core.query_cache import QueryEmbeddingCache, default_query_cache

logger = logging.getLogger(__name__)

_MODEL_CANDIDATE_FILENAMES = ("model_optimized.onnx", "model.onnx")
_MAX_TEXT_TOKENS = 512


def _resolve_onnx_text_bundle(
    artifact_dir: str | None,
    cache_dir: str | None,
    model_name: str,
) -> tuple[Path, Path, Path]:
    """Locate (bundle_root, onnx_path, tokenizer_path) from an offline bundle or cache dir."""
    candidates: list[Path] = []
    if artifact_dir:
        candidates.append(Path(artifact_dir))
    if cache_dir:
        base = Path(cache_dir)
        short = model_name.split("/")[-1]
        candidates.extend(
            [
                base,
                base / short,
                base / f"fast-{short}",
            ]
        )
        if base.is_dir():
            for pattern in (
                f"models--*--{short}*/snapshots/*",
                f"*{short}*/snapshots/*",
                f"*{short}*",
            ):
                for match in sorted(base.glob(pattern)):
                    if match.is_dir():
                        candidates.append(match)

    seen: set[Path] = set()
    for root in candidates:
        resolved = root.resolve() if root.exists() else root
        if resolved in seen or not resolved.is_dir():
            continue
        seen.add(resolved)
        tokenizer_path = resolved / "tokenizer.json"
        if not tokenizer_path.is_file():
            continue
        for model_filename in _MODEL_CANDIDATE_FILENAMES:
            onnx_path = resolved / model_filename
            if onnx_path.is_file():
                return resolved, onnx_path, tokenizer_path

    searched = ", ".join(str(p) for p in candidates) if candidates else "<none>"
    raise FileNotFoundError(
        f"bge-small-zh-v1.5 ONNX bundle not found (searched: {searched}); "
        "set SHAREO_AI_TEXT_ARTIFACT_DIR or SHAREO_AI_TEXT_MODEL_CACHE_DIR"
    )


def _resolve_manifest_revision(
    artifact_dir: str | None,
    cache_dir: str | None,
    model_name: str,
) -> str | None:
    """Lightly locate the text bundle and hash manifest.json without loading ONNX."""
    try:
        root, _, _ = _resolve_onnx_text_bundle(
            artifact_dir=artifact_dir or None,
            cache_dir=cache_dir or None,
            model_name=model_name,
        )
    except FileNotFoundError:
        return None
    manifest_path = root / "manifest.json"
    if not manifest_path.is_file():
        return None
    try:
        return hashlib.sha256(manifest_path.read_bytes()).hexdigest()
    except OSError:
        return None


def _verify_text_manifest(root: Path) -> str | None:
    """Verify sha256 checksums if manifest.json is present in the bundle directory."""
    manifest_path = root / "manifest.json"
    if not manifest_path.is_file():
        return None
    raw = manifest_path.read_bytes()
    payload = json.loads(raw)
    files = payload.get("files")
    if not isinstance(files, dict) or not files:
        raise ValueError("text model manifest.json has invalid or empty files mapping")
    for name, expected in files.items():
        if Path(name).name != name:
            raise ValueError(f"invalid text artifact filename: {name}")
        target = root / name
        if not target.is_file():
            raise ValueError(f"missing text artifact file: {name}")
        with target.open("rb") as source:
            actual = hashlib.file_digest(source, "sha256").hexdigest()
        if actual != expected:
            raise ValueError(f"text artifact checksum mismatch: {name}")
    return hashlib.sha256(raw).hexdigest()


class OnnxTextModel:
    """Direct ONNX Runtime + tokenizers inference engine for BGE-small-zh-v1.5."""

    def __init__(
        self,
        *,
        model_name: str,
        artifact_dir: str | None = None,
        cache_dir: str | None = None,
        threads: int | None = None,
    ) -> None:
        import onnxruntime as ort
        from tokenizers import Tokenizer

        root, onnx_path, tokenizer_path = _resolve_onnx_text_bundle(
            artifact_dir=artifact_dir,
            cache_dir=cache_dir,
            model_name=model_name,
        )
        self.root = root
        self.manifest_revision = _verify_text_manifest(root)

        tokenizer = Tokenizer.from_file(str(tokenizer_path))
        tokenizer.enable_truncation(max_length=_MAX_TEXT_TOKENS)
        pad_id = tokenizer.token_to_id("[PAD]")
        if pad_id is None:
            pad_id = 0
        tokenizer.enable_padding(pad_id=pad_id, pad_token="[PAD]")
        self._tokenizer = tokenizer

        options = ort.SessionOptions()
        options.graph_optimization_level = ort.GraphOptimizationLevel.ORT_ENABLE_ALL
        if threads is not None and threads > 0:
            options.intra_op_num_threads = threads
        elif settings.onnx_intra_op_threads > 0:
            options.intra_op_num_threads = settings.onnx_intra_op_threads
        elif settings.low_memory:
            options.intra_op_num_threads = 1
        options.inter_op_num_threads = 1
        options.enable_cpu_mem_arena = not settings.low_memory

        provider_options = [{"arena_extend_strategy": "kSameAsRequested"}]
        self._session = ort.InferenceSession(
            str(onnx_path),
            sess_options=options,
            providers=["CPUExecutionProvider"],
            provider_options=provider_options,
        )
        self._input_names = tuple(item.name for item in self._session.get_inputs())

    def _encode_batch(self, texts: Sequence[str]) -> np.ndarray:
        encodings = self._tokenizer.encode_batch(list(texts))
        input_ids = np.asarray([enc.ids for enc in encodings], dtype=np.int64)
        attention_mask = np.asarray([enc.attention_mask for enc in encodings], dtype=np.int64)
        token_type_ids = np.asarray([enc.type_ids for enc in encodings], dtype=np.int64)

        all_inputs = {
            "input_ids": input_ids,
            "attention_mask": attention_mask,
            "token_type_ids": token_type_ids,
        }
        feed = {name: all_inputs[name] for name in self._input_names if name in all_inputs}
        output = np.asarray(self._session.run(None, feed)[0], dtype=np.float32)
        if output.ndim == 3:
            pooled = output[:, 0]
        elif output.ndim == 2:
            pooled = output
        else:
            raise ValueError(f"Unsupported text embedding output shape: {output.shape}")
        norms = np.linalg.norm(pooled, axis=1, keepdims=True)
        if not np.all(np.isfinite(norms)) or np.any(norms <= 1e-12):
            raise ValueError("embedding vector has zero norm")
        return pooled / norms

    def embed(self, texts: Iterable[str], batch_size: int = 8) -> Iterator[np.ndarray]:
        batch: list[str] = []
        size = max(1, int(batch_size))
        for text in texts:
            batch.append(text)
            if len(batch) >= size:
                for row in self._encode_batch(batch):
                    yield row
                batch.clear()
        if batch:
            for row in self._encode_batch(batch):
                yield row

    def passage_embed(self, documents: Iterable[str], batch_size: int = 8) -> Iterator[np.ndarray]:
        return self.embed(documents, batch_size=batch_size)

    def query_embed(
        self, queries: str | Iterable[str], batch_size: int = 8
    ) -> Iterator[np.ndarray]:
        if isinstance(queries, str):
            return self.embed([queries], batch_size=1)
        return self.embed(queries, batch_size=batch_size)


class TextEmbedder:
    dimension = 512

    def __init__(
        self,
        model_name: str | None = None,
        cache_dir: str | None = None,
        model_factory: Any = None,
        batch_size: int | None = None,
        model_revision: str | None = None,
        artifact_dir: str | None = None,
        query_cache: QueryEmbeddingCache | None = None,
    ) -> None:
        self.model_name = model_name or settings.text_embedding_model
        self.artifact_dir = artifact_dir if artifact_dir is not None else settings.text_artifact_dir
        configured_cache = settings.text_model_cache_dir or settings.model_cache_dir
        self.cache_dir = cache_dir if cache_dir is not None else configured_cache
        self._model_factory = model_factory
        if model_revision:
            self.revision = model_revision
        elif model_factory is None:
            self.revision = (
                _resolve_manifest_revision(self.artifact_dir, self.cache_dir, self.model_name)
                or self.model_name
            )
        else:
            self.revision = self.model_name
        self._batch_size = batch_size
        self._query_cache = query_cache if query_cache is not None else default_query_cache
        self._model: Any = None
        self._state = "idle"
        self._error = ""
        self._load_lock = Lock()

    @property
    def loaded(self) -> bool:
        return self._model is not None and self._state == "ready"

    @property
    def state(self) -> str:
        return self._state

    def _load(self) -> None:
        if self._model is not None:
            return
        with self._load_lock:
            if self._model is not None:
                return
            self._state = "loading"
            self._error = ""
            started = time.perf_counter()
            try:
                if self._model_factory is not None:
                    options: dict[str, Any] = {"model_name": self.model_name}
                    if settings.low_memory:
                        options["threads"] = 1
                    if self.cache_dir:
                        options["cache_dir"] = self.cache_dir
                    self._model = self._model_factory(**options)
                else:
                    threads = (
                        settings.onnx_intra_op_threads
                        if settings.onnx_intra_op_threads > 0
                        else (1 if settings.low_memory else None)
                    )
                    model = OnnxTextModel(
                        model_name=self.model_name,
                        artifact_dir=self.artifact_dir or None,
                        cache_dir=self.cache_dir or None,
                        threads=threads,
                    )
                    self._model = model
                self._state = "ready"
                logger.info(
                    "text model load complete model=%s duration_ms=%.1f",
                    self.model_name,
                    (time.perf_counter() - started) * 1000,
                )
            except Exception as exc:
                self._state = "failed"
                self._error = str(exc)
                logger.exception(
                    "text model load failed model=%s duration_ms=%.1f",
                    self.model_name,
                    (time.perf_counter() - started) * 1000,
                )
                raise

    @staticmethod
    def _normalized(vector: Any) -> list[float]:
        values = np.asarray(vector, dtype=np.float32)
        norm = float(np.linalg.norm(values))
        if not np.isfinite(norm) or norm <= 1e-12:
            raise ValueError("embedding vector has zero norm")
        return (values / norm).tolist()

    def verify_artifacts(self) -> None:
        """Verify the configured offline bundle without loading the model."""
        if not self.artifact_dir:
            return
        root, _, _ = _resolve_onnx_text_bundle(
            artifact_dir=self.artifact_dir, cache_dir=None, model_name=self.model_name
        )
        _verify_text_manifest(root)

    def warmup(self) -> None:
        self._load()

    def _effective_batch_size(self, batch_size: int | None = None) -> int:
        if batch_size is not None:
            return max(1, int(batch_size))
        if self._batch_size is not None:
            return max(1, int(self._batch_size))
        return max(1, int(settings.embedding_batch_size))

    def embed_documents(
        self, documents: list[str], batch_size: int | None = None
    ) -> list[list[float]]:
        if not documents:
            return []
        started = time.perf_counter()
        self._load()
        effective_batch_size = self._effective_batch_size(batch_size)
        vectors = [
            self._normalized(item)
            for item in self._model.passage_embed(documents, batch_size=effective_batch_size)
        ]
        logger.info(
            "text passage encode complete count=%d batch_size=%d duration_ms=%.1f",
            len(documents),
            effective_batch_size,
            (time.perf_counter() - started) * 1000,
        )
        return vectors

    def embed_query(self, question: str) -> list[float]:
        # Only use process-wide query cache when using real ONNX model (not injected test mocks)
        use_cache = self._model_factory is None
        if use_cache:
            cached = self._query_cache.get(
                backend=f"text:{self.model_name}",
                revision=self.revision,
                preprocess_ver="v1",
                query=question,
            )
            if cached is not None:
                return cached
        started = time.perf_counter()
        self._load()
        vector = next(iter(self._model.query_embed([question])))
        result = self._normalized(vector)
        if use_cache:
            self._query_cache.put(
                backend=f"text:{self.model_name}",
                revision=self.revision,
                preprocess_ver="v1",
                query=question,
                vector=result,
            )
        logger.info(
            "text query encode complete length=%d duration_ms=%.1f",
            len(question),
            (time.perf_counter() - started) * 1000,
        )
        return result

    def metadata(self) -> dict[str, Any]:
        return {
            "model": self.model_name,
            "dimension": self.dimension,
            "state": self.state,
            "error": self._error,
        }
