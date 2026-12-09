#!/usr/bin/env python3
"""Build a checksummed, dynamic-axes image-search bundle on a development machine."""

import argparse
import hashlib
import json
from pathlib import Path
from tempfile import TemporaryDirectory

import numpy as np
import torch
from huggingface_hub import hf_hub_download
from PIL import Image
from tokenizers import Tokenizer, models, normalizers, pre_tokenizers, processors
from transformers import ChineseCLIPModel, ChineseCLIPProcessor

from app.core.onnx_image import OnnxImageEncoder

RN50 = "OFA-Sys/chinese-clip-rn50"
RN50_REVISION = "717ba21"
RN50_SHA256 = "b196ee3ee528b70be1158ab1aafb1d2f1c801ad2d9ffb3bae31b0d305f82fc88"
VIT = "OFA-Sys/chinese-clip-vit-base-patch16"
VIT_REVISION = "36e679e65c2a2fead755ae21162091293ad37834"
TEXT_LENGTH = 52
PREPROCESS_VERSION = "v2"
SAMPLE_TEXT = "一只黑色的猫坐在窗边"
VERIFICATION_TEXTS = [
    "黑猫",  # short query (dynamic seq_len << 52)
    SAMPLE_TEXT,  # medium query
    "这是一段非常长的中文测试文本用于验证超过最大长度后的截断一致性" * 4,  # long >52 tokens
    "量子力学与高温超导材料研究报告",  # unmatched/out-of-domain sample
]


class Tower(torch.nn.Module):
    def __init__(self, model, encode):
        super().__init__()
        self.model = model
        self.encode = encode

    def forward(self, *inputs):
        result = self.encode(*inputs)
        return getattr(result, "pooler_output", result)


def load_rn50(checkpoint):
    from cn_clip.clip import _tokenizer, load_from_name, tokenize

    path = checkpoint or hf_hub_download(RN50, "clip_cn_rn50.pt", revision=RN50_REVISION)
    with Path(path).open("rb") as source:
        if hashlib.file_digest(source, "sha256").hexdigest() != RN50_SHA256:
            raise ValueError("RN50 checkpoint does not match the pinned SHA-256")
    model, transform = load_from_name(
        str(path),
        device="cpu",
        vision_model_name="RN50",
        text_model_name="RBT3-chinese",
        input_resolution=224,
    )
    model.eval()
    vocab = dict(_tokenizer.vocab)
    tokenizer = Tokenizer(models.WordPiece(vocab, unk_token="[UNK]"))
    tokenizer.normalizer = normalizers.BertNormalizer(lowercase=True)
    tokenizer.pre_tokenizer = pre_tokenizers.BertPreTokenizer()
    tokenizer.post_processor = processors.BertProcessing(
        ("[SEP]", vocab["[SEP]"]), ("[CLS]", vocab["[CLS]"])
    )
    processor = {
        "width": 224,
        "height": 224,
        "resample": 3,
        "rescale": 1 / 255,
        "mean": [0.48145466, 0.4578275, 0.40821073],
        "std": [0.26862954, 0.26130258, 0.27577711],
        "max_text_length": TEXT_LENGTH,
        "preprocess_ver": PREPROCESS_VERSION,
    }
    token_ids = tokenize([SAMPLE_TEXT], context_length=TEXT_LENGTH)
    return model, model.encode_image, model.encode_text, tokenizer, processor, transform, token_ids


def load_vit(source):
    model = ChineseCLIPModel.from_pretrained(
        source or VIT, revision=VIT_REVISION, attn_implementation="eager"
    ).eval()
    processor = ChineseCLIPProcessor.from_pretrained(source or VIT, revision=VIT_REVISION)
    image_processor = processor.image_processor
    spec = {
        "width": 224,
        "height": 224,
        "resample": int(image_processor.resample),
        "rescale": image_processor.rescale_factor,
        "mean": image_processor.image_mean,
        "std": image_processor.image_std,
        "max_text_length": TEXT_LENGTH,
        "preprocess_ver": PREPROCESS_VERSION,
    }

    def transform(image):
        return processor(images=image, return_tensors="pt")["pixel_values"][0]

    token_ids = processor(
        text=SAMPLE_TEXT,
        truncation=True,
        max_length=TEXT_LENGTH,
        padding="max_length",
        return_tensors="pt",
    )["input_ids"]

    def encode_text(tokens, attention):
        return model.get_text_features(input_ids=tokens, attention_mask=attention)

    def encode_image(pixels):
        return model.get_image_features(pixel_values=pixels)

    return (
        model,
        encode_image,
        encode_text,
        processor.tokenizer.backend_tokenizer,
        spec,
        transform,
        token_ids,
    )


def export_tower(tower, inputs, names, destination, quantized, dynamic_axes):
    with TemporaryDirectory() as tmp:
        raw = Path(tmp) / "tower.onnx" if quantized else destination
        torch.onnx.export(
            tower,
            inputs,
            str(raw),
            input_names=names,
            output_names=["features"],
            dynamic_axes=dynamic_axes,
            opset_version=17,
            dynamo=False,
        )
        if quantized:
            from onnxruntime.quantization import QuantType, quantize_dynamic

            quantize_dynamic(
                str(raw),
                str(destination),
                weight_type=QuantType.QInt8,
                per_channel=True,
                op_types_to_quantize=["MatMul"],
                extra_options={"MatMulConstBOnly": True},
            )


def _verification_images() -> list[tuple[str, Image.Image]]:
    """Build diverse synthetic images covering aspect ratios, grayscale, and alpha."""
    rng = np.random.default_rng(0)

    def _gradient_rgb(height: int, width: int, seed_offset: int) -> Image.Image:
        y = np.linspace(0, 255, height, dtype=np.float32)[:, None]
        x = np.linspace(0, 255, width, dtype=np.float32)[None, :]
        r = (x + seed_offset * 37) % 256
        g = (y + seed_offset * 53) % 256
        b = ((x + y) * 0.5 + seed_offset * 19) % 256
        r, g, b = np.broadcast_arrays(r, g, b)
        noise = rng.integers(-12, 13, (height, width, 3))
        arr = np.clip(np.stack([r, g, b], axis=-1) + noise, 0, 255).astype(np.uint8)
        return Image.fromarray(arr)

    gray_y = np.linspace(0, 255, 300, dtype=np.float32)[:, None]
    gray_x = np.linspace(0, 255, 200, dtype=np.float32)[None, :]
    gray_arr = np.clip((gray_y * 0.6 + gray_x * 0.4), 0, 255).astype(np.uint8)

    rgba_rgb = np.asarray(_gradient_rgb(256, 256, 5))
    # Varying alpha (including fully transparent 0 regions) to catch RGBA premultiplied-resize bugs.
    alpha = np.linspace(0, 255, 256, dtype=np.uint8)[None, :, None]
    alpha = np.broadcast_to(alpha, (256, 256, 1)).copy()
    alpha[:128, :, :] = 0
    rgba_arr = np.concatenate([rgba_rgb, alpha], axis=-1)

    return [
        ("landscape_rgb", _gradient_rgb(239, 317, 1)),
        ("portrait_rgb", _gradient_rgb(420, 180, 2)),
        ("wide_rgb", _gradient_rgb(120, 640, 3)),
        ("square_rgb", _gradient_rgb(224, 224, 4)),
        ("grayscale_L", Image.fromarray(gray_arr)),
        ("transparent_RGBA", Image.fromarray(rgba_arr)),
    ]


def build(args):
    torch.set_num_threads(1)
    rn50 = args.backend == "rn50-onnx"
    model, vision, text, fast_tokenizer, spec, transform, expected_tokens = (
        load_rn50(args.rn50_checkpoint) if rn50 else load_vit(args.vit_source)
    )
    # Verify tokenization matches reference when padded, then disable fixed padding
    # so dynamic-length text inference avoids wasting compute on 52-token padding.
    fast_tokenizer.enable_truncation(max_length=TEXT_LENGTH)
    fast_tokenizer.enable_padding(length=TEXT_LENGTH, pad_id=0)
    padded_ids = torch.tensor([fast_tokenizer.encode(SAMPLE_TEXT).ids], dtype=torch.long)
    if not torch.equal(padded_ids, expected_tokens):
        raise ValueError("exported tokenizer differs from the reference tokenizer")
    fast_tokenizer.no_padding()

    args.output.mkdir(parents=True, exist_ok=False)
    fast_tokenizer.save(str(args.output / "tokenizer.json"))
    (args.output / "processor.json").write_text(json.dumps(spec) + "\n")

    verification_images = _verification_images()
    sample = verification_images[0][1]
    pixels = transform(sample).unsqueeze(0)
    unpadded_ids = torch.tensor([fast_tokenizer.encode(SAMPLE_TEXT).ids], dtype=torch.long)
    attention = unpadded_ids.ne(0).long()
    text_inputs = (unpadded_ids,) if rn50 else (unpadded_ids, attention)
    text_names = ["tokens"] if rn50 else ["tokens", "attention"]

    vision_dynamic_axes = {"pixels": {0: "batch"}, "features": {0: "batch"}}
    text_dynamic_axes = {
        "tokens": {0: "batch", 1: "seq_len"},
        "features": {0: "batch"},
    }
    if not rn50:
        text_dynamic_axes["attention"] = {0: "batch", 1: "seq_len"}

    vision_tower, text_tower = Tower(model, vision).eval(), Tower(model, text).eval()
    with torch.inference_mode():
        export_tower(
            vision_tower,
            (pixels,),
            ["pixels"],
            args.output / "image.onnx",
            not rn50,
            vision_dynamic_axes,
        )
        export_tower(
            text_tower,
            text_inputs,
            text_names,
            args.output / "text.onnx",
            not rn50,
            text_dynamic_axes,
        )

    files = {}
    for artifact in sorted(args.output.iterdir()):
        with artifact.open("rb") as source:
            files[artifact.name] = hashlib.file_digest(source, "sha256").hexdigest()
    manifest = {
        "backend": args.backend,
        "model_revision": RN50_REVISION if rn50 else VIT_REVISION,
        "dynamic_axes": True,
        "preprocess_ver": PREPROCESS_VERSION,
        "files": files,
    }
    (args.output / "manifest.json").write_text(
        json.dumps(manifest, indent=2, sort_keys=True) + "\n"
    )

    encoder = OnnxImageEncoder(args.backend, str(args.output))
    min_threshold = 0.999 if rn50 else 0.98

    with torch.inference_mode():
        # 1. Verify diverse single images (aspect ratios, grayscale, RGBA).
        img_cosines = []
        for label, img in verification_images:
            ref_pixels = transform(img.convert("RGB")).unsqueeze(0)
            expected = torch.nn.functional.normalize(vision_tower(ref_pixels), dim=-1)[0].tolist()
            actual = encoder.encode_images([img])[0]
            cos = float(np.dot(expected, actual))
            img_cosines.append((label, cos))
            if cos < min_threshold:
                raise ValueError(f"ONNX image verification failed for {label}: cosine={cos:.6f}")

        # 2. Verify multi-image dynamic batch matches single-image outputs.
        # Dynamic INT8 activation quantization computes per-tensor min/max across the batch,
        # so vit-int8-onnx uses the quantized threshold while FP32 rn50-onnx requires >= 0.9999.
        batch_threshold = 0.9999 if rn50 else min_threshold
        batch_imgs = [img for _, img in verification_images[:3]]
        batch_vecs = encoder.encode_images(batch_imgs)
        if len(batch_vecs) != 3:
            raise ValueError(f"expected 3 batch vectors, got {len(batch_vecs)}")
        for idx, img in enumerate(batch_imgs):
            single_vec = encoder.encode_images([img])[0]
            cos = float(np.dot(batch_vecs[idx], single_vec))
            if cos < batch_threshold:
                raise ValueError(f"batch/single mismatch at idx={idx}: cosine={cos:.6f}")

        # 3. Verify dynamic-length text queries (short, medium, truncated long, unmatched).
        text_cosines = []
        for query in VERIFICATION_TEXTS:
            enc_ids = torch.tensor([fast_tokenizer.encode(query).ids], dtype=torch.long)
            enc_attn = enc_ids.ne(0).long()
            t_in = (enc_ids,) if rn50 else (enc_ids, enc_attn)
            expected = torch.nn.functional.normalize(text_tower(*t_in), dim=-1)[0].tolist()
            actual = encoder.encode_text(query)
            cos = float(np.dot(expected, actual))
            text_cosines.append((len(query), cos))
            if cos < min_threshold:
                raise ValueError(
                    f"ONNX text verification failed for len={len(query)}: cosine={cos:.6f}"
                )

    print(
        f"Export verification PASSED ({args.backend}, dynamic_axes=True): "
        f"min_image_cos={min(c for _, c in img_cosines):.6f} "
        f"min_text_cos={min(c for _, c in text_cosines):.6f}"
    )


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("backend", choices=("rn50-onnx", "vit-int8-onnx"))
    parser.add_argument("output", type=Path)
    parser.add_argument("--rn50-checkpoint", type=Path)
    parser.add_argument("--vit-source", type=Path)
    build(parser.parse_args())
