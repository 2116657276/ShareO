#!/usr/bin/env python3
"""Build a checksummed image-search bundle on a development machine."""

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
SAMPLE_TEXT = "一只黑色的猫坐在窗边"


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
        str(path), device="cpu", vision_model_name="RN50", text_model_name="RBT3-chinese",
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
        "width": 224, "height": 224, "resample": 3, "rescale": 1 / 255,
        "mean": [0.48145466, 0.4578275, 0.40821073],
        "std": [0.26862954, 0.26130258, 0.27577711],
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
        "width": 224, "height": 224, "resample": int(image_processor.resample),
        "rescale": image_processor.rescale_factor,
        "mean": image_processor.image_mean, "std": image_processor.image_std,
    }

    def transform(image):
        return processor(images=image, return_tensors="pt")["pixel_values"][0]

    token_ids = processor(
        text=SAMPLE_TEXT, truncation=True, max_length=TEXT_LENGTH, padding="max_length",
        return_tensors="pt",
    )["input_ids"]
    def encode_text(tokens, attention):
        return model.get_text_features(input_ids=tokens, attention_mask=attention)

    def encode_image(pixels):
        return model.get_image_features(pixel_values=pixels)

    return (model, encode_image, encode_text, processor.tokenizer.backend_tokenizer,
            spec, transform, token_ids)


def export_tower(tower, inputs, names, destination, quantized):
    with TemporaryDirectory() as tmp:
        raw = Path(tmp) / "tower.onnx" if quantized else destination
        torch.onnx.export(
            tower, inputs, str(raw), input_names=names, output_names=["features"],
            opset_version=17, dynamo=False,
        )
        if quantized:
            from onnxruntime.quantization import QuantType, quantize_dynamic

            quantize_dynamic(str(raw), str(destination), weight_type=QuantType.QInt8,
                             per_channel=True, op_types_to_quantize=["MatMul"],
                             extra_options={"MatMulConstBOnly": True})


def build(args):
    torch.set_num_threads(1)
    rn50 = args.backend == "rn50-onnx"
    model, vision, text, fast_tokenizer, spec, transform, expected_tokens = (
        load_rn50(args.rn50_checkpoint) if rn50 else load_vit(args.vit_source)
    )
    fast_tokenizer.enable_truncation(max_length=TEXT_LENGTH)
    fast_tokenizer.enable_padding(length=TEXT_LENGTH, pad_id=0)
    ids = torch.tensor([fast_tokenizer.encode(SAMPLE_TEXT).ids], dtype=torch.long)
    if not torch.equal(ids, expected_tokens):
        raise ValueError("exported tokenizer differs from the reference tokenizer")

    args.output.mkdir(parents=True, exist_ok=False)
    fast_tokenizer.save(str(args.output / "tokenizer.json"))
    (args.output / "processor.json").write_text(json.dumps(spec) + "\n")
    rng = np.random.default_rng(0)
    sample = Image.fromarray(rng.integers(0, 256, (239, 317, 3), dtype=np.uint8))
    pixels = transform(sample).unsqueeze(0)
    attention = ids.ne(0).long()
    text_inputs = (ids,) if rn50 else (ids, attention)
    text_names = ["tokens"] if rn50 else ["tokens", "attention"]
    vision_tower, text_tower = Tower(model, vision).eval(), Tower(model, text).eval()
    with torch.inference_mode():
        export_tower(vision_tower, (pixels,), ["pixels"], args.output / "image.onnx", not rn50)
        export_tower(text_tower, text_inputs, text_names, args.output / "text.onnx", not rn50)
        expected_image = torch.nn.functional.normalize(vision_tower(pixels), dim=-1)[0].tolist()
        expected_text = torch.nn.functional.normalize(text_tower(*text_inputs), dim=-1)[0].tolist()

    files = {}
    for artifact in sorted(args.output.iterdir()):
        with artifact.open("rb") as source:
            files[artifact.name] = hashlib.file_digest(source, "sha256").hexdigest()
    manifest = {"backend": args.backend, "model_revision": RN50_REVISION if rn50 else VIT_REVISION,
                "files": files}
    (args.output / "manifest.json").write_text(json.dumps(manifest, indent=2, sort_keys=True) + "\n")
    encoder = OnnxImageEncoder(args.backend, str(args.output))
    comparisons = (
        np.dot(expected_image, encoder.encode_images([sample])[0]),
        np.dot(expected_text, encoder.encode_text(SAMPLE_TEXT)),
    )
    print(f"Reference cosine: image={comparisons[0]:.6f} text={comparisons[1]:.6f}")
    if min(comparisons) < (0.999 if rn50 else 0.98):
        raise ValueError("ONNX export failed reference-vector comparison")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("backend", choices=("rn50-onnx", "vit-int8-onnx"))
    parser.add_argument("output", type=Path)
    parser.add_argument("--rn50-checkpoint", type=Path)
    parser.add_argument("--vit-source", type=Path)
    build(parser.parse_args())
