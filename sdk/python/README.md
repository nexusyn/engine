# nexusyn — Python client

Official Python client for the [Nexusyn](https://nexusyn.ai) memory API: long-term, time-aware memory
for AI agents, with grounded answers and the sources they came from.

```bash
pip install nexusyn
```

## Quickstart

```python
from nexusyn import Nexusyn

client = Nexusyn()  # reads NEXUSYN_API_KEY (or pass api_key="...")

client.add("Prefers the weekly report on Mondays.", user_id="user-42")

answer = client.query("When should I send the report?", user_id="user-42")
print(answer["answer"])
for src in answer["sources"]:
    print("-", src["page_title"])
```

Ingestion is asynchronous on the server: a memory becomes searchable about 1–2 seconds after `add`.

## Serving many end users

Pass `user_id` on write and on recall. A query with `user_id` sees that user's memories plus the
organization's shared ones (saved without `user_id`) — never another user's. A call without `user_id`
sees everything, so call the API from your backend.
See [End users & filters](https://nexusyn.ai/docs/users-and-filters).

```python
client.add("Our refund window is 30 days.")                    # shared by every user
client.add("Ordered the blue model.", user_id="user-42")        # only user-42

client.query("Can I still return my order?", user_id="user-42")
client.list(user_id="user-42")                                  # browse one user's memories
client.export(user_id="user-42")                                # export them (data-access requests)
```

## Metadata filters

```python
client.add("Q3 pricing review", metadata={"source": "meeting", "priority": 4})

client.search("pricing", filters={"source": "meeting", "priority": {"gte": 3}})
client.query("What did we decide?", filters={"or": [{"team": "sales"}, {"team": {"in": ["product"]}}]})
```

Operators: `eq`, `ne`, `in`, `nin`, `gt`, `gte`, `lt`, `lte`, `exists`, plus `and` / `or`.

## Streaming

```python
for event in client.query_stream("Summarize what you know about me", user_id="user-42"):
    if event["kind"] == "delta":
        print(event["delta"], end="", flush=True)
```

Events arrive as `sources` → `delta`… → `done`. An error in the middle of the stream raises `StreamError`.

## Async

```python
from nexusyn import AsyncNexusyn

async with AsyncNexusyn() as client:
    await client.add("Likes window seats.", user_id="user-42")
    result = await client.query("Seat preference?", user_id="user-42")
    async for event in client.query_stream("And meals?", user_id="user-42"):
        ...
```

## LangChain

```bash
pip install "nexusyn[langchain]"
```

```python
from nexusyn import Nexusyn
from nexusyn.langchain import NexusynRetriever

retriever = NexusynRetriever(client=Nexusyn(), user_id="user-42", k=8)
docs = retriever.invoke("When should I send the report?")   # list[Document]
```

Each `Document` carries `memory_id`, `title`, `domain`, `score` (and `project` / `user_id` when set) in
`metadata`. Pass `async_client=AsyncNexusyn()` for a native async path (`ainvoke`). The scope
(`user_id`, `project`, `filters`) is fixed when you build the retriever.

## Reference

| Method | Endpoint |
|---|---|
| `add(content, *, title, user_id, project, domain, metadata, agent)` | `POST /v1/ingest` |
| `query(question, *, user_id, project, domain, filters, limit, multi_hop, agent)` | `POST /v1/query` |
| `query_stream(...)` | `POST /v1/query/stream` |
| `search(query, *, user_id, project, domain, filters, limit, mode)` | `POST /v1/search` |
| `get(id)` / `update(id, content, *, title, project)` / `delete(id)` | `/v1/memories/{id}` |
| `list(*, user_id, project, domain, q, limit, offset)` | `GET /v1/memories` |
| `export(*, user_id, project, domain, q)` | `GET /v1/export` |
| `context(*, project)` | `GET /v1/context` |
| `related(entity_slug, *, depth)` | `GET /v1/entities/{slug}/related` |

## Errors and retries

| Exception | When |
|---|---|
| `BadRequestError` | 400 — invalid request (e.g. bad `user_id` or `filters`) |
| `AuthenticationError` | 401 / 403 — invalid key, missing permission, suspended organization |
| `QuotaExceededError` | 402 — plan quota reached |
| `NotFoundError` | 404 |
| `RateLimitError` | 429 — has `retry_after` |
| `ServerError` | 5xx |
| `APIConnectionError` | network failure or timeout |

All inherit from `NexusynError`. Requests that fail with 408, 429, 502, 503, 504 or a network error are
retried with exponential backoff (honoring `Retry-After`), up to `max_retries` (default 2).

```python
client = Nexusyn(api_key="...", timeout=30, max_retries=3, agent="my-app")
```

`agent` tags every write and query with your app's name, so usage shows up per agent in the dashboard.

## License

Apache-2.0
