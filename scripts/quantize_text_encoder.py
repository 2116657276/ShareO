#!/usr/bin/env python3
"""Build a checksummed FP32 or dynamic-INT8 ONNX bundle for BAAI/bge-small-zh-v1.5.

The fp32 preset copies an offline source model and verifies it with the runtime
dependencies. INT8 presets also require onnx and onnxruntime.quantization.
Set SHAREO_AI_TEXT_ARTIFACT_DIR to the resulting bundle directory.
"""

from __future__ import annotations

import argparse
import hashlib
import json
import shutil
import sys
import tempfile
from collections.abc import Iterator
from contextlib import contextmanager
from pathlib import Path

import numpy as np

REPO_ROOT = Path(__file__).resolve().parent.parent
AI_SERVICE_DIR = REPO_ROOT / "ai-service"
if str(AI_SERVICE_DIR) not in sys.path:
    sys.path.insert(0, str(AI_SERVICE_DIR))

from app.rag.embedding import OnnxTextModel, TextEmbedder, _resolve_onnx_text_bundle  # noqa: E402

DEFAULT_MODEL_NAME = "BAAI/bge-small-zh-v1.5"

# 14+ diverse verification samples covering Chinese, English, mixed text,
# punctuation/whitespace, empty string, special tokens, and >512-token truncation.
VERIFICATION_SAMPLES: list[tuple[str, str]] = [
    ("zh_short", "黑猫"),
    ("zh_medium", "一只黑色的猫坐在窗边晒太阳，旁边放着一杯热咖啡。"),
    ("zh_tech", "PostgreSQL pgvector 半精度 halfvec HNSW 索引与低内存容器优化方案"),
    ("zh_community", "周末去西湖边拍了几张胶片照片，大家觉得哪张构图更好？"),
    ("en_short", "low memory container"),
    (
        "en_medium",
        "ShareO community post search and RAG assistant evaluation benchmark 2026.",
    ),
    ("mixed_short", "Docker + Redis 7 volatile-lru 48MB 内存限制"),
    (
        "mixed_medium",
        "使用 ONNX Runtime dynamic INT8 量化 BAAI/bge-small-zh-v1.5 降低 RSS",
    ),
    ("punctuation", "！！！？？？……——【测试】《标题》（括号）@#￥%"),
    ("whitespace", "   多个   空格\t和\n换行符   测试   "),
    ("empty", ""),
    ("special_tokens", "[CLS] [SEP] [PAD] [UNK] 特殊标记混排测试 [MASK]"),
    (
        "zh_long_trunc",
        "这是一段用于测试超过五百一十二个标记截断行为的中文长文本段落，包含社区分享、摄影技巧与系统调优记录。"
        * 18,
    ),
    (
        "en_long_trunc",
        "Long English passage to verify 512 token truncation alignment across FP32 and INT8 models. "
        * 40,
    ),
    (
        "mixed_long_trunc",
        "ShareO 低内存架构演进：Go scratch 24MB + Python ONNX Runtime 334MB + pgvector halfvec 索引压缩实测。"
        * 14,
    ),
]

_VALID_WEIGHT_TYPES = ("qint8", "quint8")

# Preset quantization strategies for bge-small-zh-v1.5 ONNX graphs:
# - mixed (default): quantize MatMul/Gemm/Gather while keeping fused Attention
#   nodes in FP32, eliminating the primary cosine drift source while preserving
#   ~66.5% size reduction.
# - conservative: quantize only MatMul/Gemm (keep both Attention and Embedding
#   Gather layers in FP32) for maximum numerical fidelity (~33% size reduction).
# - full: ORT default dynamic INT8 across all supported ops (~75.9% reduction).
QUANT_PRESETS: dict[str, list[str] | None] = {
    "mixed": ["MatMul", "Gemm", "Gather"],
    "conservative": ["MatMul", "Gemm"],
    "full": None,
}


def _sha256_file(path: Path) -> str:
    with path.open("rb") as source:
        return hashlib.file_digest(source, "sha256").hexdigest()


@contextmanager
def _stage_text_bundle(
    source: Path, output: Path, model_name: str, overwrite: bool
) -> Iterator[tuple[Path, Path, Path, Path]]:
    source_root, source_onnx, source_tokenizer = _resolve_onnx_text_bundle(
        artifact_dir=str(source),
        cache_dir=str(source),
        model_name=model_name,
    )
    resolved_source = source_root.resolve()
    resolved_output = output.resolve()
    if (
        resolved_output == resolved_source
        or resolved_output in resolved_source.parents
        or resolved_source in resolved_output.parents
    ):
        raise ValueError(
            f"Output directory must not overlap source directory: output={output}, source={source_root}"
        )
    if output.exists() and not overwrite:
        raise FileExistsError(f"Output directory already exists: {output} (use --overwrite)")

    output.parent.mkdir(parents=True, exist_ok=True)
    staging_dir = Path(tempfile.mkdtemp(dir=output.parent, prefix=f".{output.name}.tmp."))
    try:
        yield source_root, source_onnx, source_tokenizer, staging_dir
        for filename in ("model.onnx", "tokenizer.json", "manifest.json"):
            (staging_dir / filename).chmod(0o644)
        staging_dir.chmod(0o755)
        if output.exists():
            if not overwrite:
                raise FileExistsError(
                    f"Output directory already exists: {output} (use --overwrite)"
                )
            shutil.rmtree(output)
        staging_dir.rename(output)
    except BaseException:
        shutil.rmtree(staging_dir, ignore_errors=True)
        raise


def _write_text_manifest(staging_dir: Path, manifest: dict) -> None:
    payload = {
        **manifest,
        "files": {
            filename: _sha256_file(staging_dir / filename)
            for filename in ("model.onnx", "tokenizer.json")
        },
    }
    (staging_dir / "manifest.json").write_text(
        json.dumps(payload, indent=2, sort_keys=True) + "\n", encoding="utf-8"
    )


def _package_fp32_text_bundle(source: Path, output: Path, model_name: str, overwrite: bool) -> dict:
    with _stage_text_bundle(source, output, model_name, overwrite) as bundle:
        source_root, source_onnx, source_tokenizer, staging_dir = bundle
        target_onnx = staging_dir / "model.onnx"
        shutil.copy2(source_onnx, target_onnx)
        shutil.copy2(source_tokenizer, staging_dir / "tokenizer.json")
        _write_text_manifest(
            staging_dir,
            {
                "model_name": model_name,
                "quantization": "fp32",
                "preset": "fp32",
                "source_model_file": source_onnx.name,
                "source_model_sha256": _sha256_file(source_onnx),
            },
        )

        model = OnnxTextModel(model_name=model_name, artifact_dir=str(staging_dir), threads=1)
        if not model.manifest_revision:
            raise ValueError("FP32 verification failed: missing manifest revision")
        texts = [text for _, text in VERIFICATION_SAMPLES]
        vectors = np.asarray(list(model.passage_embed(texts, batch_size=8)), dtype=np.float32)
        if vectors.shape != (len(texts), TextEmbedder.dimension) or not np.isfinite(vectors).all():
            raise ValueError(f"FP32 verification failed: invalid embedding output {vectors.shape}")

        summary = {
            "source_root": str(source_root),
            "output": str(output),
            "preset": "fp32",
            "manifest_revision": model.manifest_revision,
            "fp32_bytes": target_onnx.stat().st_size,
            "sample_count": len(texts),
        }
    return summary


def resolve_nodes_to_exclude(
    node_names: list[str],
    *,
    nodes_to_exclude: list[str] | None = None,
    exclude_node_patterns: list[str] | None = None,
) -> list[str]:
    """Resolve exact node names and substring patterns against ONNX graph nodes."""
    excluded: set[str] = set()
    for name in nodes_to_exclude or []:
        cleaned = name.strip()
        if cleaned:
            excluded.add(cleaned)
    patterns = [p.strip() for p in (exclude_node_patterns or []) if p.strip()]
    if patterns:
        for node_name in node_names:
            if any(pattern in node_name for pattern in patterns):
                excluded.add(node_name)
    return sorted(excluded)


def quantize_text_bundle(
    *,
    source: Path,
    output: Path,
    model_name: str = DEFAULT_MODEL_NAME,
    preset: str = "mixed",
    weight_type: str = "qint8",
    per_channel: bool = True,
    op_types: list[str] | None = None,
    nodes_to_exclude: list[str] | None = None,
    exclude_node_patterns: list[str] | None = None,
    min_cosine: float = 0.97,
    min_non_empty_cosine: float = 0.985,
    overwrite: bool = False,
) -> dict:
    if preset == "fp32":
        return _package_fp32_text_bundle(source, output, model_name, overwrite)
    if weight_type not in _VALID_WEIGHT_TYPES:
        raise ValueError(f"Unsupported weight_type: {weight_type}")
    if preset not in QUANT_PRESETS:
        raise ValueError(f"Unsupported preset: {preset}")

    import onnx
    from onnxruntime.quantization import QuantType, quantize_dynamic

    weight_type_enum = {"qint8": QuantType.QInt8, "quint8": QuantType.QUInt8}[weight_type]
    effective_op_types = op_types if op_types is not None else QUANT_PRESETS[preset]

    with _stage_text_bundle(source, output, model_name, overwrite) as bundle:
        source_root, source_onnx, source_tokenizer, staging_dir = bundle
        target_onnx = staging_dir / "model.onnx"
        target_tokenizer = staging_dir / "tokenizer.json"

        source_graph = onnx.load(str(source_onnx), load_external_data=False)
        graph_node_names = [node.name for node in source_graph.graph.node if node.name]
        resolved_excluded_nodes = resolve_nodes_to_exclude(
            graph_node_names,
            nodes_to_exclude=nodes_to_exclude,
            exclude_node_patterns=exclude_node_patterns,
        )

        quantize_dynamic(
            model_input=str(source_onnx),
            model_output=str(target_onnx),
            weight_type=weight_type_enum,
            per_channel=per_channel,
            op_types_to_quantize=effective_op_types,
            nodes_to_exclude=resolved_excluded_nodes or None,
            extra_options={"DefaultTensorType": onnx.TensorProto.FLOAT},
        )
        shutil.copy2(source_tokenizer, target_tokenizer)

        manifest = {
            "model_name": model_name,
            "quantization": f"dynamic-int8-{preset}",
            "preset": preset,
            "weight_type": weight_type,
            "per_channel": per_channel,
            "op_types_to_quantize": (
                effective_op_types if effective_op_types is not None else "default"
            ),
            "nodes_to_exclude": resolved_excluded_nodes,
            "source_model_file": source_onnx.name,
            "source_model_sha256": _sha256_file(source_onnx),
        }
        _write_text_manifest(staging_dir, manifest)

        # Verify numerical alignment through the exact runtime OnnxTextModel loader
        # before publishing the bundle to the final output directory.
        fp32_model = OnnxTextModel(model_name=model_name, artifact_dir=str(source_root), threads=1)
        int8_model = OnnxTextModel(model_name=model_name, artifact_dir=str(staging_dir), threads=1)
        texts = [text for _, text in VERIFICATION_SAMPLES]
        fp32_vecs = np.asarray(
            list(fp32_model.passage_embed(texts, batch_size=8)), dtype=np.float32
        )
        int8_vecs = np.asarray(
            list(int8_model.passage_embed(texts, batch_size=8)), dtype=np.float32
        )

        cosines = np.sum(fp32_vecs * int8_vecs, axis=1)
        max_abs_err = float(np.max(np.abs(fp32_vecs - int8_vecs)))
        min_cos = float(np.min(cosines))
        mean_cos = float(np.mean(cosines))
        non_empty_cosines = [
            float(c)
            for (label, text), c in zip(VERIFICATION_SAMPLES, cosines, strict=True)
            if text.strip()
        ]
        min_cos_non_empty = min(non_empty_cosines) if non_empty_cosines else min_cos

        if min_cos < min_cosine:
            worst_idx = int(np.argmin(cosines))
            worst_label = VERIFICATION_SAMPLES[worst_idx][0]
            raise ValueError(
                f"Dynamic INT8 verification failed: min_cos={min_cos:.6f} < {min_cosine:.6f} "
                f"(worst sample={worst_label})"
            )
        if min_cos_non_empty < min_non_empty_cosine:
            raise ValueError(
                f"Dynamic INT8 non-empty verification failed: "
                f"min_cos_non_empty={min_cos_non_empty:.6f} < {min_non_empty_cosine:.6f}"
            )

        int8_bytes = target_onnx.stat().st_size

    summary = {
        "source_root": str(source_root),
        "output": str(output),
        "preset": preset,
        "op_types_to_quantize": effective_op_types if effective_op_types is not None else "default",
        "excluded_node_count": len(resolved_excluded_nodes),
        "manifest_revision": int8_model.manifest_revision,
        "fp32_bytes": source_onnx.stat().st_size,
        "int8_bytes": int8_bytes,
        "size_reduction_pct": round((1.0 - int8_bytes / source_onnx.stat().st_size) * 100.0, 2),
        "sample_count": len(VERIFICATION_SAMPLES),
        "min_cos": round(min_cos, 6),
        "min_cos_non_empty": round(min_cos_non_empty, 6),
        "mean_cos": round(mean_cos, 6),
        "max_abs_err": round(max_abs_err, 6),
    }
    return summary


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument(
        "--source",
        type=Path,
        required=True,
        help="Path to FP32 bge-small-zh-v1.5 snapshot directory or HuggingFace cache directory",
    )
    parser.add_argument(
        "--output",
        type=Path,
        required=True,
        help="Destination directory for the verified ONNX bundle",
    )
    parser.add_argument("--model-name", default=DEFAULT_MODEL_NAME)
    parser.add_argument(
        "--preset",
        choices=(*QUANT_PRESETS, "fp32"),
        default="mixed",
        help=(
            "mixed (default, keeps Attention FP32), conservative (MatMul/Gemm only), "
            "full, or fp32 (copy without quantization)"
        ),
    )
    parser.add_argument("--weight-type", choices=("qint8", "quint8"), default="qint8")
    parser.add_argument("--no-per-channel", action="store_true")
    parser.add_argument(
        "--op-types",
        nargs="+",
        default=None,
        help="Optional explicit op_types_to_quantize list (overrides --preset)",
    )
    parser.add_argument(
        "--nodes-to-exclude",
        nargs="+",
        default=None,
        help="Optional exact ONNX node names to keep in FP32",
    )
    parser.add_argument(
        "--exclude-node-patterns",
        nargs="+",
        default=None,
        help="Optional substring patterns matching ONNX node names to keep in FP32 (e.g. layer.3)",
    )
    parser.add_argument("--min-cosine", type=float, default=0.97)
    parser.add_argument("--min-non-empty-cosine", type=float, default=0.985)
    parser.add_argument("--overwrite", action="store_true")
    args = parser.parse_args()

    summary = quantize_text_bundle(
        source=args.source,
        output=args.output,
        model_name=args.model_name,
        preset=args.preset,
        weight_type=args.weight_type,
        per_channel=not args.no_per_channel,
        op_types=args.op_types,
        nodes_to_exclude=args.nodes_to_exclude,
        exclude_node_patterns=args.exclude_node_patterns,
        min_cosine=args.min_cosine,
        min_non_empty_cosine=args.min_non_empty_cosine,
        overwrite=args.overwrite,
    )
    print(json.dumps(summary, indent=2, ensure_ascii=False))


if __name__ == "__main__":
    main()
