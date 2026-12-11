import json

import httpx

from nexusyn import AsyncNexusyn, Nexusyn
from nexusyn.langchain import NexusynRetriever

RESULTS = {"query": "q", "mode": "hybrid", "total": 2, "results": [
    {"chunk_id": 1, "page_id": 10, "position": 0, "content": "Prefers Mondays", "page_title": "Report",
     "page_slug": "report", "domain": "memory", "user_id": "user-42", "score": 0.9, "source": "hybrid"},
    {"chunk_id": 2, "page_id": 11, "position": 0, "content": "Refund window is 30 days", "page_title": "Policy",
     "page_slug": "policy", "domain": "memory", "score": 0.5, "source": "hybrid"},
]}


def handler(seen):
    def h(req):
        seen.append(json.loads(req.content))
        return httpx.Response(200, json=RESULTS)
    return h


def test_retriever_invoke_maps_documents_and_scope():
    seen = []
    c = Nexusyn(api_key="k", base_url="https://api.test", http_client=httpx.Client(transport=httpx.MockTransport(handler(seen))))
    r = NexusynRetriever(client=c, user_id="user-42", project="app", filters={"team": "x"}, k=5)
    docs = r.invoke("report day?")
    assert [d.page_content for d in docs] == ["Prefers Mondays", "Refund window is 30 days"]
    assert docs[0].metadata == {"memory_id": 10, "chunk_id": 1, "title": "Report", "domain": "memory",
                                "score": 0.9, "user_id": "user-42"}
    assert "user_id" not in docs[1].metadata
    assert seen[0] == {"query": "report day?", "user_id": "user-42", "project": "app",
                       "filters": {"team": "x"}, "limit": 5}


async def test_retriever_async_client():
    seen = []
    ac = AsyncNexusyn(api_key="k", base_url="https://api.test",
                      http_client=httpx.AsyncClient(transport=httpx.MockTransport(handler(seen))))
    c = Nexusyn(api_key="k", base_url="https://api.test",
                http_client=httpx.Client(transport=httpx.MockTransport(lambda r: httpx.Response(500))))
    r = NexusynRetriever(client=c, async_client=ac, user_id="u")
    docs = await r.ainvoke("q")
    assert len(docs) == 2 and seen[0]["user_id"] == "u"
