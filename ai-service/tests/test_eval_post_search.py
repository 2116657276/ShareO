import pytest

from app.commands import eval_post_search
from app.commands.eval_post_search import ndcg_at, precision_at, reciprocal_rank, recall_at


def test_post_search_metrics_support_graded_relevance():
    ids = [2, 1, 9]
    relevance = {1: 2, 2: 1}
    assert recall_at(ids, set(relevance), 5) == 1
    assert reciprocal_rank(ids, set(relevance)) == 1
    assert precision_at(ids, set(relevance), 3) == pytest.approx(2 / 3)
    assert 0 < ndcg_at(ids, relevance, 5) < 1


def test_post_search_no_match_metrics_require_empty_results():
    assert recall_at([], set(), 5) == 1
    assert reciprocal_rank([], set()) == 1
    assert precision_at([], set(), 3) == 1
    assert ndcg_at([], {}, 5) == 1
    assert recall_at([1], set(), 5) == 0


def test_evaluate_retries_429_and_excludes_backoff_from_latency(monkeypatch):
    sleeps: list[float] = []
    now = [50.0]

    def fake_perf_counter() -> float:
        return now[0]

    def fake_sleep(seconds: float) -> None:
        sleeps.append(seconds)
        now[0] += seconds

    monkeypatch.setattr(eval_post_search.time, "perf_counter", fake_perf_counter)
    monkeypatch.setattr(eval_post_search.time, "sleep", fake_sleep)

    go_attempts = 0

    def respond(request):
        nonlocal go_attempts
        now[0] += 0.01
        if request.url.path == "/internal/search/posts":
            return eval_post_search.httpx.Response(200, json={"results": [{"post_id": 7}]})
        go_attempts += 1
        if go_attempts == 1:
            return eval_post_search.httpx.Response(429, headers={"Retry-After": "3"})
        if request.url.path == "/api/v1/search":
            return eval_post_search.httpx.Response(
                200,
                json={"data": {"list": [{"id": 7}]}},
            )
        return eval_post_search.httpx.Response(
            200,
            json={"data": {"items": [{"post_id": 7}]}},
        )

    class FakeClient(eval_post_search.httpx.Client):
        def __init__(self, **kwargs):
            super().__init__(
                base_url="http://shareo.test",
                transport=eval_post_search.httpx.MockTransport(respond),
            )

    monkeypatch.setattr(eval_post_search.httpx, "Client", FakeClient)
    report = eval_post_search.evaluate(
        "http://shareo.test",
        "http://ai.test",
        "tok",
        [{"query": "晚霞", "relevant_post_ids": [7]}],
    )
    assert sleeps == [3.0]
    assert report["keyword"]["recall_5"] == 1.0
    assert report["keyword"]["latency_p50_ms"] == pytest.approx(10.0, abs=0.5)
    assert report["hybrid"]["recall_5"] == 1.0
    assert report["hybrid"]["latency_p50_ms"] == pytest.approx(10.0, abs=0.5)
