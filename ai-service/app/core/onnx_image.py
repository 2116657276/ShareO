"""CPU image and query encoders using an offline, checksummed model bundle."""

from __future__ import annotations

import hashlib
import json
from collections.abc import Sequence
from pathlib import Path
from threading import Lock
from typing import Any

import numpy as np
from PIL import Image

from app.config import settings
from app.core.query_cache import QueryEmbeddingCache, default_query_cache


def _is_dynamic_dim(dim: Any) -> bool:
    return dim is None or isinstance(dim, str)


class OnnxImageEncoder:
    def __init__(
        self,
        backend: str,
        artifact_dir: str,
        *,
        query_cache: QueryEmbeddingCache | None = None,
    ):
        self.backend = backend
        self.root = Path(artifact_dir)
        self.model_name = (
            "OFA-Sys/chinese-clip-rn50"
            if backend == "rn50-onnx"
            else "OFA-Sys/chinese-clip-vit-base-patch16"
        )
        self.dimension = 1024 if backend == "rn50-onnx" else 512
        self.state = "idle"
        self.error = ""
        self._lock = Lock()
        self._sessions: dict[str, Any] = {}
        self._verified = False
        self._processor: dict[str, Any] = {}
        self._tokenizer: Any = None
        self._text_tokenizer_configured_for: int | None = None
        self._query_cache = query_cache if query_cache is not None else default_query_cache
        if not artifact_dir:
            raise ValueError("SHAREO_AI_IMAGE_ARTIFACT_DIR is required for ONNX")
        manifest = (self.root / "manifest.json").read_bytes()
        self.revision = hashlib.sha256(manifest).hexdigest()
        self._files = json.loads(manifest)
        if self._files["backend"] != backend:
            raise ValueError("image bundle backend does not match the configured backend")
        self.preprocess_ver = str(self._files.get("preprocess_ver", "v1"))

    def verify(self) -> None:
        if self._verified:
            return
        required = {"image.onnx", "text.onnx", "processor.json", "tokenizer.json"}
        files = self._files["files"]
        if not required.issubset(files):
            raise ValueError("image bundle is incomplete")
        for name, expected in files.items():
            if Path(name).name != name:
                raise ValueError(f"invalid artifact filename: {name}")
            with (self.root / name).open("rb") as source:
                if hashlib.file_digest(source, "sha256").hexdigest() != expected:
                    raise ValueError(f"checksum mismatch: {name}")
        self._verified = True

    def warmup(self) -> None:
        self._load("text")
        self._load("image")

    def _load(self, tower: str):
        with self._lock:
            if tower in self._sessions:
                return self._sessions[tower]
            self.state = "loading"
            try:
                import onnxruntime as ort
                from tokenizers import Tokenizer

                if not self._sessions:
                    self.verify()
                    self._processor = json.loads((self.root / "processor.json").read_text())
                    self._tokenizer = Tokenizer.from_file(str(self.root / "tokenizer.json"))
                options = ort.SessionOptions()
                options.graph_optimization_level = ort.GraphOptimizationLevel.ORT_ENABLE_ALL
                if settings.onnx_intra_op_threads > 0:
                    options.intra_op_num_threads = settings.onnx_intra_op_threads
                else:
                    options.intra_op_num_threads = 1
                options.inter_op_num_threads = 1
                options.enable_cpu_mem_arena = not settings.low_memory
                session = ort.InferenceSession(
                    str(self.root / f"{tower}.onnx"),
                    sess_options=options,
                    providers=["CPUExecutionProvider"],
                    provider_options=[{"arena_extend_strategy": "kSameAsRequested"}],
                )
                self._sessions[tower] = session
            except Exception as exc:
                self.state = "failed"
                self.error = str(exc)
                raise
            self.state = "ready"
            self.error = ""
            return session

    def _supports_dynamic_batch(self, session: Any) -> bool:
        inputs = session.get_inputs()
        if not inputs or not inputs[0].shape:
            return False
        return _is_dynamic_dim(inputs[0].shape[0])

    def _supports_dynamic_seq_len(self, session: Any) -> bool:
        inputs = session.get_inputs()
        if not inputs or len(inputs[0].shape) < 2:
            return False
        return _is_dynamic_dim(inputs[0].shape[1])

    def _encode_batch(self, session: Any, inputs: dict[str, np.ndarray]) -> list[list[float]]:
        feed = {item.name: inputs[item.name] for item in session.get_inputs()}
        raw = np.asarray(session.run(None, feed)[0], dtype=np.float32)
        if raw.ndim == 1:
            raw = raw[None, :]
        if raw.ndim != 2 or raw.shape[1] != self.dimension:
            raise ValueError(f"invalid ONNX image-search embedding shape: {raw.shape}")
        norms = np.linalg.norm(raw, axis=-1, keepdims=True)
        if not np.all(np.isfinite(norms)) or np.any(norms <= 1e-12):
            raise ValueError("invalid ONNX image-search embedding")
        return (raw / norms).tolist()

    def _preprocess_image(self, image: Image.Image) -> np.ndarray:
        config = self._processor
        with image.convert("RGB") as rgb:
            with rgb.resize((config["width"], config["height"]), config["resample"]) as resized:
                pixels = np.asarray(resized, dtype=np.float32) * config["rescale"]
        pixels = (pixels - np.asarray(config["mean"], dtype=np.float32)) / np.asarray(
            config["std"], dtype=np.float32
        )
        return pixels.transpose(2, 0, 1)

    def encode_images(self, images: Sequence[Image.Image]) -> list[list[float]]:
        if not images:
            return []
        session = self._load("image")
        if len(images) > 1 and self._supports_dynamic_batch(session):
            stacked = np.ascontiguousarray(
                np.stack([self._preprocess_image(img) for img in images], axis=0),
                dtype=np.float32,
            )
            return self._encode_batch(session, {"pixels": stacked})
        vectors: list[list[float]] = []
        for image in images:
            features = np.ascontiguousarray(self._preprocess_image(image)[None], dtype=np.float32)
            vectors.extend(self._encode_batch(session, {"pixels": features}))
        return vectors

    def _ensure_text_tokenizer_configured(self, session: Any) -> None:
        session_id = id(session)
        if self._text_tokenizer_configured_for == session_id:
            return
        with self._lock:
            if self._text_tokenizer_configured_for == session_id:
                return
            max_len = int(self._processor.get("max_text_length", 52))
            self._tokenizer.enable_truncation(max_length=max_len)
            if self._supports_dynamic_seq_len(session):
                self._tokenizer.no_padding()
            else:
                fixed_len = int(session.get_inputs()[0].shape[1])
                self._tokenizer.enable_padding(length=fixed_len, pad_id=0)
            self._text_tokenizer_configured_for = session_id

    def encode_text(self, query: str) -> list[float]:
        cached = self._query_cache.get(
            backend=self.backend,
            revision=self.revision,
            preprocess_ver=self.preprocess_ver,
            query=query,
        )
        if cached is not None:
            return cached

        session = self._load("text")
        self._ensure_text_tokenizer_configured(session)

        encoding = self._tokenizer.encode(query)
        tokens = np.asarray([encoding.ids], dtype=np.int64)
        attention = np.asarray([encoding.attention_mask], dtype=np.int64)
        vector = self._encode_batch(session, {"tokens": tokens, "attention": attention})[0]
        self._query_cache.put(
            backend=self.backend,
            revision=self.revision,
            preprocess_ver=self.preprocess_ver,
            query=query,
            vector=vector,
        )
        return vector
