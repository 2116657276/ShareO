"""Byte-bounded LRU cache for query embedding vectors only.

Keys include (backend, revision, preprocess_ver, norm_query) so model/preprocess
upgrades automatically miss. Never caches authorization state, visibility, or
cross-user answers.
"""

from __future__ import annotations

from collections import OrderedDict
from threading import Lock
from typing import Sequence

DEFAULT_QUERY_CACHE_MAX_ENTRIES = 2048
DEFAULT_QUERY_CACHE_MAX_BYTES = 6 * 1024 * 1024  # 6 MiB


def normalize_query_text(query: str) -> str:
    return " ".join(query.strip().lower().split())


def _estimate_entry_bytes(key: tuple[str, str, str, str], vec_len: int) -> int:
    key_bytes = sum(len(part.encode("utf-8")) for part in key) + 64
    # Python tuple of floats + float objects (~32 bytes/elem in CPython, conservative)
    # or compact float32 array (~4 bytes/elem); we store bytes/tuple, estimate conservatively.
    return key_bytes + vec_len * 4 + 64


class QueryEmbeddingCache:
    """Thread-safe, entry- and byte-bounded LRU cache for normalized query vectors."""

    def __init__(
        self,
        max_entries: int = DEFAULT_QUERY_CACHE_MAX_ENTRIES,
        max_bytes: int = DEFAULT_QUERY_CACHE_MAX_BYTES,
    ) -> None:
        self.max_entries = max(0, int(max_entries))
        self.max_bytes = max(0, int(max_bytes))
        self._lock = Lock()
        self._entries: OrderedDict[tuple[str, str, str, str], tuple[bytes, int]] = OrderedDict()
        self._cur_bytes = 0
        self.hits = 0
        self.misses = 0

    def get(
        self,
        *,
        backend: str,
        revision: str,
        preprocess_ver: str,
        query: str,
    ) -> list[float] | None:
        if self.max_entries <= 0 or self.max_bytes <= 0:
            return None
        key = (backend, revision, preprocess_ver, normalize_query_text(query))
        with self._lock:
            item = self._entries.get(key)
            if item is None:
                self.misses += 1
                return None
            self._entries.move_to_end(key)
            self.hits += 1
            raw_bytes, _ = item
        import numpy as np

        return np.frombuffer(raw_bytes, dtype=np.float32).tolist()

    def put(
        self,
        *,
        backend: str,
        revision: str,
        preprocess_ver: str,
        query: str,
        vector: Sequence[float],
    ) -> None:
        if self.max_entries <= 0 or self.max_bytes <= 0 or not vector:
            return
        import numpy as np

        arr = np.asarray(vector, dtype=np.float32)
        raw_bytes = arr.tobytes()
        key = (backend, revision, preprocess_ver, normalize_query_text(query))
        size = _estimate_entry_bytes(key, len(arr))
        if size > self.max_bytes:
            return
        with self._lock:
            existing = self._entries.pop(key, None)
            if existing is not None:
                self._cur_bytes -= existing[1]
            self._entries[key] = (raw_bytes, size)
            self._cur_bytes += size
            while len(self._entries) > self.max_entries or self._cur_bytes > self.max_bytes:
                _, (_, evicted_size) = self._entries.popitem(last=False)
                self._cur_bytes -= evicted_size
                if self._cur_bytes < 0:
                    self._cur_bytes = 0

    def clear(self) -> None:
        with self._lock:
            self._entries.clear()
            self._cur_bytes = 0

    @property
    def current_bytes(self) -> int:
        with self._lock:
            return self._cur_bytes

    def __len__(self) -> int:
        with self._lock:
            return len(self._entries)


default_query_cache = QueryEmbeddingCache()
