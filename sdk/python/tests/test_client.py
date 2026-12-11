import json

import httpx
import pytest

import nexusyn
from nexusyn import (
    AsyncNexusyn,
    AuthenticationError,
    BadRequestError,
    Nexusyn,
    NexusynError,
    QuotaExceededError,
    RateLimitError,
    StreamError,
)
from nexusyn import client as client_mod


@pytest.fixture(autouse=True)
def no_sleep(monkeypatch):
    """Retry sem esperar de verdade."""
    monkeypatch.setattr(client_mod.time, "sleep", lambda s: None)

    async def fake_async_sleep(s):
        return None

    monkeypatch.setattr(client_mod.asyncio, "sleep", fake_async_sleep)


def make(handler, **kw):
    http = httpx.Client(transport=httpx.MockTransport(handler))
    return Nexusyn(api_key="nx_test", base_url="https://api.test", http_client=http, **kw)


def test_requires_api_key(monkeypatch):
    monkeypatch.delenv("NEXUSYN_API_KEY", raising=False)
    with pytest.raises(NexusynError):
        Nexusyn()


def test_reads_api_key_from_env(monkeypatch):
    monkeypatch.setenv("NEXUSYN_API_KEY", "nx_env")
    seen = {}

    def handler(req):
        seen["auth"] = req.headers["authorization"]
        return httpx.Response(202, json={"job_id": 1, "status": "queued"})

    c = Nexusyn(base_url="https://api.test", http_client=httpx.Client(transport=httpx.MockTransport(handler)))
    c.add("x")
    assert seen["auth"] == "Bearer nx_env"


def test_add_sends_scope_and_drops_none():
    seen = {}

    def handler(req):
        seen["path"] = req.url.path
        seen["body"] = json.loads(req.content)
        seen["ua"] = req.headers["user-agent"]
        return httpx.Response(202, json={"job_id": 7, "status": "queued"})

    c = make(handler, agent="my-app")
    out = c.add("Prefere segundas", user_id="user-42", metadata={"source": "chat"})
    assert out["job_id"] == 7
    assert seen["path"] == "/v1/ingest"
    assert seen["body"] == {"content": "Prefere segundas", "user_id": "user-42",
                            "metadata": {"source": "chat"}, "agent": "my-app"}
    assert seen["ua"] == f"nexusyn-python/{nexusyn.__version__}"


def test_add_rejects_empty_content():
    c = make(lambda r: httpx.Response(500))
    with pytest.raises(ValueError):
        c.add("   ")


def test_query_with_filters():
    seen = {}

    def handler(req):
        seen["body"] = json.loads(req.content)
        return httpx.Response(200, json={"question": "q", "answer": "a", "sources": [],
                                         "usage": {"tokens_in": 1, "tokens_out": 1, "latency_ms": 5, "reranked": True}})

    c = make(handler)
    r = c.query("q", user_id="u1", filters={"topic": "work", "priority": {"gte": 3}}, limit=5)
    assert r["answer"] == "a"
    assert seen["body"] == {"question": "q", "user_id": "u1",
                            "filters": {"topic": "work", "priority": {"gte": 3}}, "limit": 5}


def test_list_passes_query_params():
    seen = {}

    def handler(req):
        seen["params"] = dict(req.url.params)
        return httpx.Response(200, json={"pages": [], "count": 0, "total": 0, "limit": 10,
                                         "offset": 0, "has_more": False})

    make(handler).list(user_id="u1", limit=10)
    assert seen["params"] == {"user_id": "u1", "limit": "10"}


def test_related_escapes_slug():
    seen = {}

    def handler(req):
        seen["raw"] = req.url.raw_path
        return httpx.Response(200, json={})

    make(handler).related("a/b c")
    assert seen["raw"].startswith(b"/v1/entities/a%2Fb%20c/related")


@pytest.mark.parametrize("status,exc", [(400, BadRequestError), (401, AuthenticationError),
                                        (403, AuthenticationError), (402, QuotaExceededError)])
def test_typed_errors_without_retry(status, exc):
    calls = []

    def handler(req):
        calls.append(1)
        return httpx.Response(status, json={"error": "boom"})

    with pytest.raises(exc) as ei:
        make(handler).search("x")
    assert ei.value.status_code == status
    assert ei.value.message == "boom"
    assert len(calls) == 1, "4xx não é repetido"


def test_retries_429_then_succeeds():
    calls = []

    def handler(req):
        calls.append(1)
        if len(calls) < 3:
            return httpx.Response(429, json={"error": "slow down"}, headers={"Retry-After": "1"})
        return httpx.Response(200, json={"query": "x", "mode": "hybrid", "results": [], "total": 0})

    assert make(handler).search("x")["total"] == 0
    assert len(calls) == 3


def test_retry_exhausted_raises_rate_limit_with_retry_after():
    def handler(req):
        return httpx.Response(429, json={"error": "slow"}, headers={"Retry-After": "2"})

    with pytest.raises(RateLimitError) as ei:
        make(handler, max_retries=1).search("x")
    assert ei.value.retry_after == 2.0


def test_500_is_not_retried():
    calls = []

    def handler(req):
        calls.append(1)
        return httpx.Response(500, json={"error": "internal error"})

    with pytest.raises(nexusyn.ServerError):
        make(handler).search("x")
    assert len(calls) == 1


def test_connection_error_retried_then_raised():
    calls = []

    def handler(req):
        calls.append(1)
        raise httpx.ConnectError("refused")

    with pytest.raises(nexusyn.APIConnectionError):
        make(handler, max_retries=2).search("x")
    assert len(calls) == 3


SSE = (
    'event: sources\ndata: {"kind":"sources","sources":[{"chunk_id":1}]}\n\n'
    'event: delta\ndata: {"kind":"delta","delta":"Olá"}\n\n'
    ': comentário de keep-alive\n\n'
    'event: delta\ndata: {"kind":"delta","delta":" mundo"}\n\n'
    'event: done\ndata: {"kind":"done","usage":{"tokens_in":1,"tokens_out":2,"latency_ms":3,"reranked":false}}\n\n'
)


def test_query_stream_parses_events():
    def handler(req):
        assert req.headers["accept"] == "text/event-stream"
        return httpx.Response(200, content=SSE.encode(), headers={"content-type": "text/event-stream"})

    events = list(make(handler).query_stream("oi"))
    assert [e["kind"] for e in events] == ["sources", "delta", "delta", "done"]
    assert "".join(e.get("delta", "") for e in events) == "Olá mundo"


def test_query_stream_error_event_raises():
    body = 'event: sources\ndata: {"kind":"sources","sources":[]}\n\nevent: error\ndata: {"kind":"error","error":"falhou"}\n\n'

    def handler(req):
        return httpx.Response(200, content=body.encode())

    with pytest.raises(StreamError, match="falhou"):
        list(make(handler).query_stream("oi"))


def test_query_stream_http_error_before_stream():
    def handler(req):
        return httpx.Response(402, json={"error": "quota"})

    with pytest.raises(QuotaExceededError):
        list(make(handler).query_stream("oi"))


async def test_async_client_query_and_stream():
    def handler(req):
        if req.url.path == "/v1/query/stream":
            return httpx.Response(200, content=SSE.encode())
        return httpx.Response(200, json={"question": "q", "answer": "a", "sources": [],
                                         "usage": {"tokens_in": 0, "tokens_out": 0, "latency_ms": 0, "reranked": False}})

    http = httpx.AsyncClient(transport=httpx.MockTransport(handler))
    async with AsyncNexusyn(api_key="k", base_url="https://api.test", http_client=http) as c:
        assert (await c.query("q", user_id="u"))["answer"] == "a"
        kinds = [e["kind"] async for e in c.query_stream("q")]
    assert kinds == ["sources", "delta", "delta", "done"]


async def test_async_retries():
    calls = []

    def handler(req):
        calls.append(1)
        if len(calls) == 1:
            return httpx.Response(503, json={"error": "busy"})
        return httpx.Response(202, json={"job_id": 1, "status": "queued"})

    http = httpx.AsyncClient(transport=httpx.MockTransport(handler))
    c = AsyncNexusyn(api_key="k", base_url="https://api.test", http_client=http)
    assert (await c.add("x"))["status"] == "queued"
    assert len(calls) == 2
