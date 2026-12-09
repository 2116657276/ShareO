"""Stage 4A regression tests for ONNX image-tower idle unload."""

from __future__ import annotations

import asyncio
import hashlib
import json
import sys
import threading
import types
from pathlib import Path
from types import SimpleNamespace

import numpy as np
import pytest
from fastapi.testclient import TestClient
from PIL import Image

from app import main as main_module
from app.config import Settings
from app.core import onnx_image as onnx_image_module
from app.core.onnx_image import OnnxImageEncoder
from app.core.query_cache import QueryEmbeddingCache


def _make_fake_bundle(tmp_path: Path, backend: str = "vit-int8-onnx") -> Path:
    bundle = tmp_path / "bundle"
    bundle.mkdir(parents=True, exist_ok=True)
    processor = {
        "width": 4,
        "height": 4,
        "resample": int(Image.Resampling.BICUBIC),
        "rescale": 1.0 / 255.0,
        "mean": [0.0, 0.0, 0.0],
        "std": [1.0, 1.0, 1.0],
        "max_text_length": 52,
    }
    files_content = {
        "image.onnx": b"fake-image-onnx",
        "text.onnx": b"fake-text-onnx",
        "processor.json": json.dumps(processor).encode("utf-8"),
        "tokenizer.json": b"{}",
    }
    checksums: dict[str, str] = {}
    for name, data in files_content.items():
        (bundle / name).write_bytes(data)
        checksums[name] = hashlib.sha256(data).hexdigest()
    manifest = {
        "backend": backend,
        "preprocess_ver": "v1",
        "files": checksums,
    }
    (bundle / "manifest.json").write_text(json.dumps(manifest), encoding="utf-8")
    return bundle


def _install_fake_ort_and_tokenizer(
    monkeypatch: pytest.MonkeyPatch,
    *,
    dim: int = 512,
    on_image_run=None,
) -> dict[str, int]:
    counters = {"image_loads": 0, "text_loads": 0, "tokenizer_loads": 0}

    class FakeSessionOptions:
        def __init__(self) -> None:
            self.graph_optimization_level = None
            self.intra_op_num_threads = 1
            self.inter_op_num_threads = 1
            self.enable_cpu_mem_arena = True

    class FakeSession:
        def __init__(self, path: str, **_kwargs) -> None:
            self.path = path
            self.is_image = path.endswith("image.onnx")
            if self.is_image:
                counters["image_loads"] += 1
            else:
                counters["text_loads"] += 1

        def get_inputs(self):
            if self.is_image:
                return [SimpleNamespace(name="pixels", shape=["batch", 3, 4, 4])]
            return [
                SimpleNamespace(name="tokens", shape=["batch", "seq_len"]),
                SimpleNamespace(name="attention", shape=["batch", "seq_len"]),
            ]

        def run(self, _outputs, feed):
            if self.is_image:
                if on_image_run is not None:
                    on_image_run()
                batch = feed["pixels"].shape[0]
                return [np.ones((batch, dim), dtype=np.float32)]
            batch = feed["tokens"].shape[0]
            return [np.ones((batch, dim), dtype=np.float32)]

    fake_ort = types.SimpleNamespace(
        SessionOptions=FakeSessionOptions,
        GraphOptimizationLevel=SimpleNamespace(ORT_ENABLE_ALL="all"),
        InferenceSession=FakeSession,
    )

    class FakeTokenizer:
        @classmethod
        def from_file(cls, _path: str):
            counters["tokenizer_loads"] += 1
            return cls()

        def enable_truncation(self, **_kwargs) -> None:
            return None

        def no_padding(self) -> None:
            return None

        def enable_padding(self, **_kwargs) -> None:
            return None

        def encode(self, _text: str):
            return SimpleNamespace(ids=[101, 200, 102], attention_mask=[1, 1, 1])

    fake_tokenizers = types.SimpleNamespace(Tokenizer=FakeTokenizer)
    monkeypatch.setitem(sys.modules, "onnxruntime", fake_ort)
    monkeypatch.setitem(sys.modules, "tokenizers", fake_tokenizers)
    return counters


def test_config_image_tower_idle_unload_validation():
    assert Settings().image_tower_idle_unload_seconds == 0
    assert Settings(image_tower_idle_unload_seconds=120).image_tower_idle_unload_seconds == 120
    with pytest.raises(ValueError, match="image_tower_idle_unload_seconds"):
        Settings(image_tower_idle_unload_seconds=-1)


def test_idle_unload_and_reload_skips_reverify_and_keeps_ready(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
):
    bundle = _make_fake_bundle(tmp_path)
    counters = _install_fake_ort_and_tokenizer(monkeypatch)
    trim_calls = {"count": 0}
    monkeypatch.setattr(
        onnx_image_module,
        "_malloc_trim",
        lambda: (trim_calls.__setitem__("count", trim_calls["count"] + 1) or True),
    )

    now = [100.0]
    encoder = OnnxImageEncoder(
        "vit-int8-onnx",
        str(bundle),
        query_cache=QueryEmbeddingCache(),
        clock=lambda: now[0],
    )
    verify_calls = {"count": 0}
    real_verify = encoder.verify

    def tracked_verify() -> None:
        verify_calls["count"] += 1
        real_verify()

    monkeypatch.setattr(encoder, "verify", tracked_verify)

    encoder.warmup()
    assert encoder.state == "ready"
    assert encoder.image_tower_loaded is True
    assert "text" in encoder._sessions
    assert verify_calls["count"] == 1
    assert counters == {"image_loads": 1, "text_loads": 1, "tokenizer_loads": 1}

    # Disabled (0) must never unload even after long idle.
    now[0] = 500.0
    assert encoder.unload_image_tower_if_idle(0) is False
    assert encoder.image_tower_loaded is True

    # Before timeout (119s < 120s) must not unload.
    now[0] = 219.0
    assert encoder.unload_image_tower_if_idle(120) is False
    assert encoder.image_tower_loaded is True

    # At timeout (120s >= 120s): unloads image tower only, keeps text tower & ready state.
    now[0] = 220.0
    assert encoder.unload_image_tower_if_idle(120) is True
    assert encoder.image_tower_loaded is False
    assert "text" in encoder._sessions
    assert encoder.state == "ready"
    assert trim_calls["count"] == 1

    # Query encoding still works without touching image tower or re-loading text tower.
    vec = encoder.encode_text("落日海边")
    assert len(vec) == 512
    assert encoder.image_tower_loaded is False
    assert counters["text_loads"] == 1

    # Re-encoding an image reloads image tower without re-verifying or re-reading tokenizer.
    now[0] = 250.0
    img_vecs = encoder.encode_images([Image.new("RGB", (4, 4))])
    assert len(img_vecs) == 1
    assert encoder.image_tower_loaded is True
    assert encoder.state == "ready"
    assert verify_calls["count"] == 1
    assert counters == {"image_loads": 2, "text_loads": 1, "tokenizer_loads": 1}


def test_idle_unload_respects_inflight_encode_images(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
):
    bundle = _make_fake_bundle(tmp_path)
    entered = threading.Event()
    release = threading.Event()
    should_block = {"active": False}

    def on_image_run() -> None:
        if should_block["active"]:
            entered.set()
            assert release.wait(timeout=5.0)

    _install_fake_ort_and_tokenizer(monkeypatch, on_image_run=on_image_run)
    monkeypatch.setattr(onnx_image_module, "_malloc_trim", lambda: True)

    now = [10.0]
    encoder = OnnxImageEncoder(
        "vit-int8-onnx",
        str(bundle),
        query_cache=QueryEmbeddingCache(),
        clock=lambda: now[0],
    )
    encoder.warmup()

    should_block["active"] = True
    result: dict[str, object] = {}

    def worker() -> None:
        result["vectors"] = encoder.encode_images([Image.new("RGB", (4, 4))])

    thread = threading.Thread(target=worker)
    thread.start()
    assert entered.wait(timeout=5.0)

    # Even if wall clock is far past timeout, active encode_images blocks unload.
    now[0] = 500.0
    assert encoder.unload_image_tower_if_idle(120) is False
    assert encoder.image_tower_loaded is True

    release.set()
    thread.join(timeout=5.0)
    assert len(result["vectors"]) == 1

    # Immediately after encode finishes, last_used was refreshed to 500.0 -> not idle yet.
    assert encoder.unload_image_tower_if_idle(120) is False
    now[0] = 621.0
    assert encoder.unload_image_tower_if_idle(120) is True
    assert encoder.image_tower_loaded is False


def test_readyz_image_search_stays_200_after_image_tower_unload(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
):
    bundle = _make_fake_bundle(tmp_path)
    _install_fake_ort_and_tokenizer(monkeypatch)
    monkeypatch.setattr(onnx_image_module, "_malloc_trim", lambda: True)

    now = [0.0]
    encoder = OnnxImageEncoder(
        "vit-int8-onnx",
        str(bundle),
        query_cache=QueryEmbeddingCache(),
        clock=lambda: now[0],
    )
    encoder.warmup()
    now[0] = 200.0
    assert encoder.unload_image_tower_if_idle(120) is True
    assert encoder.image_tower_loaded is False

    fake_embedder = SimpleNamespace(
        loaded=encoder.state == "ready",
        state=encoder.state,
        metadata=lambda: {
            "model": encoder.model_name,
            "revision": encoder.revision,
            "device": "cpu",
            "dimension": 512,
            "backend": encoder.backend,
            "state": encoder.state,
            "error": encoder.error,
        },
    )

    class FakeVectorStore:
        async def ensure_collection(self) -> None:
            return None

        async def metadata(self) -> dict[str, object]:
            return {"collection": "images", "dimension": 512}

    fake_runtime = SimpleNamespace(status=lambda: {main_module.STREAM_INDEX_POST: "running"})
    monkeypatch.setattr(main_module, "embedder", fake_embedder)
    monkeypatch.setattr(main_module, "vector_store", FakeVectorStore())
    monkeypatch.setattr(main_module.settings, "internal_token", "test-stage4a-token")
    main_module.app.state.worker_runtime = fake_runtime

    client = TestClient(main_module.app, raise_server_exceptions=True)
    response = client.get(
        "/readyz/image-search",
        headers={"X-Internal-Token": "test-stage4a-token"},
    )
    assert response.status_code == 200
    assert response.json()["status"] == "ready"


def test_idle_unload_loop_runs_and_cancels_cleanly():
    calls = {"count": 0}

    class FakeEmbedder:
        def unload_image_tower_if_idle(self, idle_seconds: float) -> bool:
            assert idle_seconds == 120.0
            calls["count"] += 1
            return True

    async def scenario() -> None:
        task = asyncio.create_task(
            main_module._image_tower_idle_unload_loop(
                FakeEmbedder(),
                120.0,
                check_interval=0.01,
            )
        )
        await asyncio.sleep(0.035)
        task.cancel()
        await asyncio.gather(task, return_exceptions=True)
        assert task.cancelled()

    asyncio.run(scenario())
    assert calls["count"] >= 1
