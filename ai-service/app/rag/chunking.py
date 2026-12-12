"""Deterministic Chinese-first character chunking."""

import hashlib
import re

BOUNDARY_RE = re.compile(r"[。！？!?；;\n]")
CHUNK_ALGORITHM_VERSION = "v2"


def normalize_chunk_text(content: str) -> str:
    return re.sub(r"[ \t]+", " ", content.replace("\r\n", "\n").replace("\r", "\n")).strip()


def source_content_hash(content: str) -> str:
    normalized = normalize_chunk_text(content)
    return hashlib.sha256(normalized.encode("utf-8")).hexdigest()


def chunk_version(target_size: int = 400, overlap: int = 80) -> str:
    return f"{CHUNK_ALGORITHM_VERSION}:{target_size}:{overlap}"


def chunk_text(content: str, target_size: int = 400, overlap: int = 80) -> list[str]:
    if target_size < 1:
        raise ValueError("target_size must be positive")
    if overlap < 0 or overlap >= target_size:
        raise ValueError("overlap must be between zero and target_size")

    text = normalize_chunk_text(content)
    if not text:
        return []

    boundaries = sorted(match.end() for match in BOUNDARY_RE.finditer(text))
    chunks: list[str] = []
    start = 0
    previous_end = 0
    while start < len(text):
        limit = min(start + target_size, len(text))
        if limit >= len(text):
            end = len(text)
        else:
            min_end = max(start, previous_end)
            candidates = [position for position in boundaries if min_end < position <= limit]
            end = max(candidates) if candidates else limit
        if end <= previous_end:
            end = limit
        chunk = text[start:end].strip()
        if chunk:
            chunks.append(chunk)
        previous_end = end
        if end >= len(text):
            break
        start = max(start + 1, end - overlap)
    return chunks
