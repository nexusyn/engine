import { test } from "node:test";
import assert from "node:assert/strict";

import {
  AuthenticationError,
  BadRequestError,
  Nexusyn,
  NexusynError,
  QuotaExceededError,
  RateLimitError,
  ServerError,
  StreamError,
  APIConnectionError,
  VERSION,
} from "../dist/index.js";

/** fetch falso: registra chamadas e responde com a função dada. */
function fakeFetch(respond) {
  const calls = [];
  const fn = async (url, init) => {
    const call = { url: new URL(url), init, body: init.body ? JSON.parse(init.body) : undefined };
    calls.push(call);
    return respond(call, calls.length);
  };
  fn.calls = calls;
  return fn;
}

const json = (status, body, headers = {}) =>
  new Response(JSON.stringify(body), { status, headers: { "content-type": "application/json", ...headers } });

const client = (fetch, opts = {}) => new Nexusyn({ apiKey: "nx_test", baseURL: "https://api.test", fetch, ...opts });

test("exige apiKey", () => {
  const saved = process.env.NEXUSYN_API_KEY;
  delete process.env.NEXUSYN_API_KEY;
  try {
    assert.throws(() => new Nexusyn({ fetch: async () => json(200, {}) }), NexusynError);
  } finally {
    if (saved !== undefined) process.env.NEXUSYN_API_KEY = saved;
  }
});

test("add envia escopo, metadata e agent; omite undefined", async () => {
  const f = fakeFetch(() => json(202, { job_id: 7, status: "queued" }));
  const out = await client(f, { agent: "my-app" }).add("Prefere segundas", { userId: "user-42", metadata: { s: 1 } });
  assert.equal(out.job_id, 7);
  const c = f.calls[0];
  assert.equal(c.url.pathname, "/v1/ingest");
  assert.equal(c.init.method, "POST");
  assert.deepEqual(c.body, { content: "Prefere segundas", user_id: "user-42", metadata: { s: 1 }, agent: "my-app" });
  assert.equal(c.init.headers.Authorization, "Bearer nx_test");
  assert.equal(c.init.headers["User-Agent"], `nexusyn-js/${VERSION}`);
});

test("add rejeita conteúdo vazio", () => {
  assert.throws(() => client(fakeFetch(() => json(500, {}))).add("  "), TypeError);
});

test("query com filters, limit e multiHop", async () => {
  const f = fakeFetch(() => json(200, { question: "q", answer: "a", sources: [], usage: {} }));
  const r = await client(f).query("q", { userId: "u1", filters: { topic: "work", p: { gte: 3 } }, limit: 5, multiHop: true });
  assert.equal(r.answer, "a");
  assert.deepEqual(f.calls[0].body, { question: "q", user_id: "u1", filters: { topic: "work", p: { gte: 3 } }, limit: 5, multi_hop: true });
});

test("list manda query params", async () => {
  const f = fakeFetch(() => json(200, { pages: [], count: 0, total: 0, limit: 10, offset: 0, has_more: false }));
  await client(f).list({ userId: "u1", limit: 10 });
  assert.equal(f.calls[0].url.searchParams.get("user_id"), "u1");
  assert.equal(f.calls[0].url.searchParams.get("limit"), "10");
  assert.equal(f.calls[0].url.searchParams.has("project"), false);
});

test("related escapa o slug", async () => {
  const f = fakeFetch(() => json(200, {}));
  await client(f).related("a/b c");
  assert.equal(f.calls[0].url.pathname, "/v1/entities/a%2Fb%20c/related");
});

for (const [status, Err] of [[400, BadRequestError], [401, AuthenticationError], [403, AuthenticationError], [402, QuotaExceededError], [500, ServerError]]) {
  test(`status ${status} → ${Err.name}, sem retry`, async () => {
    const f = fakeFetch(() => json(status, { error: "boom" }));
    await assert.rejects(client(f).search("x"), (e) => e instanceof Err && e.status === status && e.apiMessage === "boom");
    assert.equal(f.calls.length, 1);
  });
}

test("429 repete e depois funciona (honra Retry-After)", async () => {
  const f = fakeFetch((_, n) => (n < 3 ? json(429, { error: "slow" }, { "retry-after": "0" }) : json(200, { total: 0, results: [] })));
  const r = await client(f).search("x");
  assert.equal(r.total, 0);
  assert.equal(f.calls.length, 3);
});

test("429 esgotado lança RateLimitError com retryAfter", async () => {
  const f = fakeFetch(() => json(429, { error: "slow" }, { "retry-after": "0" }));
  await assert.rejects(client(f, { maxRetries: 1 }).search("x"), (e) => e instanceof RateLimitError && e.retryAfter === 0);
  assert.equal(f.calls.length, 2);
});

test("erro de rede repete e vira APIConnectionError", async () => {
  let n = 0;
  const f = async () => {
    n++;
    throw new TypeError("fetch failed");
  };
  await assert.rejects(client(f, { maxRetries: 1 }).search("x"), APIConnectionError);
  assert.equal(n, 2);
});

function sseResponse(text, chunkSize = 7) {
  const bytes = new TextEncoder().encode(text);
  const stream = new ReadableStream({
    start(ctrl) {
      // fatia em pedaços pequenos: o parser precisa juntar blocos partidos no meio
      for (let i = 0; i < bytes.length; i += chunkSize) ctrl.enqueue(bytes.slice(i, i + chunkSize));
      ctrl.close();
    },
  });
  return new Response(stream, { status: 200, headers: { "content-type": "text/event-stream" } });
}

const SSE =
  'event: sources\ndata: {"kind":"sources","sources":[{"chunk_id":1}]}\n\n' +
  'event: delta\ndata: {"kind":"delta","delta":"Olá"}\n\n' +
  ": keep-alive\n\n" +
  'event: delta\r\ndata: {"kind":"delta","delta":" mundo"}\r\n\r\n' +
  'event: done\ndata: {"kind":"done","usage":{"tokens_in":1}}\n\n';

test("queryStream devolve eventos na ordem, mesmo com chunks partidos e CRLF", async () => {
  const f = fakeFetch(() => sseResponse(SSE));
  const events = [];
  for await (const e of client(f).queryStream("oi")) events.push(e);
  assert.deepEqual(events.map((e) => e.kind), ["sources", "delta", "delta", "done"]);
  assert.equal(events.filter((e) => e.kind === "delta").map((e) => e.delta).join(""), "Olá mundo");
  assert.equal(f.calls[0].init.headers.Accept, "text/event-stream");
});

test("evento error no stream lança StreamError", async () => {
  const f = fakeFetch(() => sseResponse('event: error\ndata: {"kind":"error","error":"falhou"}\n\n'));
  await assert.rejects(async () => {
    for await (const _ of client(f).queryStream("oi")) { /* consome */ }
  }, (e) => e instanceof StreamError && /falhou/.test(e.message));
});

test("erro HTTP antes do stream lança erro tipado", async () => {
  const f = fakeFetch(() => json(402, { error: "quota" }));
  await assert.rejects(async () => {
    for await (const _ of client(f).queryStream("oi")) { /* consome */ }
  }, QuotaExceededError);
});

test("503 no stream não repete", async () => {
  const f = fakeFetch(() => json(503, { error: "sem streaming" }));
  await assert.rejects(async () => {
    for await (const _ of client(f).queryStream("oi")) { /* consome */ }
  }, ServerError);
  assert.equal(f.calls.length, 1);
});
