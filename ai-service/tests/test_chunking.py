import pytest

from app.rag.chunking import chunk_text


def test_empty_content_has_no_chunks():
    assert chunk_text(" \n\t ") == []


def test_chinese_boundaries_are_preferred():
    chunks = chunk_text("第一句。第二句！第三句？", target_size=8, overlap=2)
    assert chunks[0][-1] in "。！？!?；;"
    assert all(len(item) <= 8 for item in chunks)


def test_long_content_is_bounded_and_overlapped():
    chunks = chunk_text("甲" * 25, target_size=10, overlap=3)
    assert chunks == ["甲" * 10, "甲" * 10, "甲" * 10, "甲" * 4]
    assert chunks[0][-3:] == chunks[1][:3]


def test_invalid_overlap_is_rejected():
    with pytest.raises(ValueError):
        chunk_text("内容", target_size=10, overlap=10)


def test_early_boundary_with_long_tail_does_not_produce_degenerate_chunks():
    text = "前" * 99 + "。" + "后" * 400
    assert len(text) == 500
    chunks = chunk_text(text, target_size=400, overlap=80)
    assert len(chunks) == 3
    assert all(len(chunk) <= 400 for chunk in chunks)
    assert chunks[0] == text[:100]
    assert chunks[1] == text[20:420]
    assert chunks[2] == text[340:500]


def test_chunk_coverage_invariant_and_no_string_deduplication():
    repeated = "完全相同的句子。" * 80
    chunks = chunk_text(repeated, target_size=100, overlap=20)
    assert len(chunks) >= 7
    assert chunks[0].startswith("完全相同的句子。")
    assert chunks[-1].endswith("完全相同的句子。")
    assert all(len(chunk) <= 100 for chunk in chunks)
    # Coverage check: every character of normalized text is covered without gaps.
    cursor = 0
    for chunk in chunks:
        pos = repeated.find(chunk, max(0, cursor - 20))
        assert pos != -1 and pos <= cursor
        assert pos + len(chunk) > cursor
        cursor = pos + len(chunk)
    assert cursor == len(repeated)
