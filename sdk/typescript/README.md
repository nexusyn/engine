# nexusyn — TypeScript / JavaScript client

Official client for the [Nexusyn](https://nexusyn.ai) memory API: long-term, time-aware memory for AI
agents, with grounded answers and the sources they came from. Zero dependencies — uses `fetch`
(Node 20+, Deno, Bun, edge runtimes).

```bash
npm install nexusyn
```

## Quickstart

```ts
import { Nexusyn } from "nexusyn";

const nx = new Nexusyn(); // reads NEXUSYN_API_KEY (or pass { apiKey })

await nx.add("Prefers the weekly report on Mondays.", { userId: "user-42" });

const { answer, sources } = await nx.query("When should I send the report?", { userId: "user-42" });
console.log(answer, sources.map((s) => s.page_title));
```

Ingestion is asynchronous on the server: a memory becomes searchable about 1–2 seconds after `add`.

## Serving many end users

Pass `userId` on write and on recall. A query with `userId` sees that user's memories plus the
organization's shared ones (saved without `userId`) — never another user's. A call without `userId`
sees everything, so keep your API key on the server.
See [End users & filters](https://nexusyn.ai/docs/users-and-filters).

```ts
await nx.add("Our refund window is 30 days.");                  // shared by every user
await nx.add("Ordered the blue model.", { userId: "user-42" });  // only user-42

await nx.query("Can I still return my order?", { userId: "user-42" });
await nx.list({ userId: "user-42" });
await nx.export({ userId: "user-42" });
```

## Metadata filters

```ts
await nx.add("Q3 pricing review", { metadata: { source: "meeting", priority: 4 } });

await nx.search("pricing", { filters: { source: "meeting", priority: { gte: 3 } } });
await nx.query("What did we decide?", { filters: { or: [{ team: "sales" }, { team: { in: ["product"] } }] } });
```

## Streaming

```ts
for await (const event of nx.queryStream("Summarize what you know about me", { userId: "user-42" })) {
  if (event.kind === "delta") process.stdout.write(event.delta);
}
```

Events arrive as `sources` → `delta`… → `done`. An error in the middle of the stream throws `StreamError`.
Pass `signal` (an `AbortSignal`) to `query`, `queryStream` or `search` to cancel.

## Vercel AI SDK

```ts
import { generateText, isStepCount } from "ai";
import { Nexusyn } from "nexusyn";
import { nexusynTools } from "nexusyn/ai-sdk";

const { text } = await generateText({
  model,
  tools: nexusynTools(new Nexusyn(), { userId: session.userId }),
  stopWhen: isStepCount(5),
  prompt: "When should I send the report?",
});
```

`nexusynTools` returns two tools: `searchMemory` (grounded recall) and `addMemory` (save a fact). The
scope — `userId`, `project`, `filters`, `metadata` — is fixed by your server code: the model can't choose
whose memory it reads or writes. Pass `{ allowWrite: false }` for read-only. Requires `ai` (v5+) and `zod`.

## Errors and retries

`BadRequestError` (400), `AuthenticationError` (401/403), `QuotaExceededError` (402), `NotFoundError`
(404), `RateLimitError` (429, with `retryAfter`), `ServerError` (5xx) and `APIConnectionError` all extend
`NexusynError`. Requests that fail with 408, 429, 502, 503, 504 or a network error are retried with
exponential backoff (honoring `Retry-After`), up to `maxRetries` (default 2).

```ts
const nx = new Nexusyn({ apiKey: "...", timeout: 30_000, maxRetries: 3, agent: "my-app" });
```

## License

Apache-2.0
