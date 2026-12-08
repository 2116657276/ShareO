"""CPU image and query encoders using an offline, checksummed model bundle."""

import hashlib
import json
from collections.abc import Sequence
from pathlib import Path
from threading import Lock

import numpy as np
from PIL import Image


class OnnxImageEncoder:
    def __init__(self, backend: str, artifact_dir: str):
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
        self._sessions = {}
        self._verified = False
        if not artifact_dir:
            raise ValueError("SHAREO_AI_IMAGE_ARTIFACT_DIR is required for ONNX")
        manifest = (self.root / "manifest.json").read_bytes()
        self.revision = hashlib.sha256(manifest).hexdigest()
        self._files = json.loads(manifest)
        if self._files["backend"] != backend:
            raise ValueError("image bundle backend does not match the configured backend")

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

    def _load(self, tower):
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
                options.intra_op_num_threads = 1
                options.inter_op_num_threads = 1
                options.enable_cpu_mem_arena = False
                session = ort.InferenceSession(
                    str(self.root / f"{tower}.onnx"),
                    sess_options=options,
                    providers=["CPUExecutionProvider"],
                )
                self._sessions[tower] = session
            except Exception as exc:
                self.state = "failed"
                self.error = str(exc)
                raise
            self.state = "ready"
            self.error = ""
            return session

    def _encode(self, session, inputs):
        feed = {item.name: inputs[item.name] for item in session.get_inputs()}
        result = np.asarray(session.run(None, feed)[0][0], dtype=np.float32)
        norm = float(np.linalg.norm(result))
        if result.shape != (self.dimension,) or not np.isfinite(norm) or norm <= 1e-12:
            raise ValueError("invalid ONNX image-search embedding")
        return (result / norm).tolist()

    def encode_images(self, images: Sequence[Image.Image]) -> list[list[float]]:
        if not images:
            return []
        session = self._load("image")
        vectors = []
        config = self._processor
        for image in images:
            with image.resize((config["width"], config["height"]), config["resample"]) as resized:
                with resized.convert("RGB") as rgb:
                    pixels = np.asarray(rgb, dtype=np.float32) * config["rescale"]
            pixels = (pixels - np.asarray(config["mean"], dtype=np.float32)) / np.asarray(
                config["std"], dtype=np.float32
            )
            features = np.ascontiguousarray(pixels.transpose(2, 0, 1)[None])
            vectors.append(self._encode(session, {"pixels": features}))
        return vectors

    def encode_text(self, query: str) -> list[float]:
        session = self._load("text")
        encoding = self._tokenizer.encode(query)
        tokens = np.asarray([encoding.ids], dtype=np.int64)
        attention = np.asarray([encoding.attention_mask], dtype=np.int64)
        return self._encode(session, {"tokens": tokens, "attention": attention})
