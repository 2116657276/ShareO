import pytest

from app.commands import eval_image_search
from app.commands.eval_image_search import recall_at, reciprocal_rank


def test_recall_and_reciprocal_rank():
    ids = [9, 3, 5, 7]
    relevant = {3, 7}
    assert recall_at(ids, relevant, 2) == 0.5
    assert recall_at(ids, relevant, 10) == 1.0
    assert reciprocal_rank(ids, relevant) == 0.5


def test_evaluate_retries_429_and_excludes_backoff_from_latency(monkeypatch):
    sleeps: list[float] = []
    now = [10.0]

    def fake_perf_counter() -> float:
        return now[0]

    def fake_sleep(seconds: float) -> None:
        sleeps.append(seconds)
        now[0] += seconds

    monkeypatch.setattr(eval_image_search.time, "perf_counter", fake_perf_counter)
    monkeypatch.setattr(eval_image_search.time, "sleep", fake_sleep)

    attempts = 0

    def respond(request):
        nonlocal attempts
        attempts += 1
        now[0] += 0.015
        if attempts == 1:
            return eval_image_search.httpx.Response(429, headers={"Retry-After": "2.5"})
        return eval_image_search.httpx.Response(
            200,
            json={"data": {"results": [{"post_id": 5, "score": 0.45}]}},
        )

    class FakeClient(eval_image_search.httpx.Client):
        def __init__(self, **kwargs):
            super().__init__(
                base_url="http://shareo.test",
                transport=eval_image_search.httpx.MockTransport(respond),
            )

    monkeypatch.setattr(eval_image_search.httpx, "Client", FakeClient)
    report = eval_image_search.evaluate(
        "http://shareo.test",
        [{"query": "海边晚霞", "relevant_post_ids": [5]}],
    )
    assert sleeps == [2.5]
    assert report["semantic"]["recall_5"] == 1.0
    assert report["semantic"]["latency_p50_ms"] == pytest.approx(15.0, abs=0.5)
