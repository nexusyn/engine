import { test } from "node:test";
import assert from "node:assert/strict";

import { Nexusyn } from "../dist/index.js";
import { nexusynTools } from "../dist/ai-sdk.js";

function fake() {
  const calls = [];
  const fetch = async (url, init) => {
    const body = JSON.parse(init.body);
    calls.push({ path: new URL(url).pathname, body });
    if (new URL(url).pathname === "/v1/query") {
      return new Response(JSON.stringify({
        question: body.question, answer: "Mondays",
        sources: [{ page_title: "Report", content: "x".repeat(900) }], usage: {},
      }), { status: 200 });
    }
    return new Response(JSON.stringify({ job_id: 9, status: "queued" }), { status: 202 });
  };
  return { calls, nx: new Nexusyn({ apiKey: "k", baseURL: "https://api.test", fetch }) };
}

test("searchMemory usa o escopo fixado pelo servidor e corta as fontes", async () => {
  const { calls, nx } = fake();
  const tools = nexusynTools(nx, { userId: "user-42", project: "app", filters: { team: "x" } });
  const out = await tools.searchMemory.execute({ query: "report day?" }, { toolCallId: "1", messages: [] });
  assert.equal(out.answer, "Mondays");
  assert.equal(out.sources[0].excerpt.length, 500);
  assert.deepEqual(calls[0].body, { question: "report day?", user_id: "user-42", project: "app", filters: { team: "x" } });
});

test("addMemory grava no usuário do servidor, não no que o modelo mandar", async () => {
  const { calls, nx } = fake();
  const tools = nexusynTools(nx, { userId: "user-42", metadata: { via: "chat" } });
  // um modelo malicioso tentando trocar o dono: campo extra é ignorado pelo schema
  const parsed = tools.addMemory.inputSchema.parse({ content: "Likes tea", user_id: "victim" });
  const out = await tools.addMemory.execute(parsed, { toolCallId: "2", messages: [] });
  assert.equal(out.saved, true);
  assert.deepEqual(calls[0].body, { content: "Likes tea", user_id: "user-42", metadata: { via: "chat" } });
});

test("allowWrite=false expõe só a leitura", () => {
  const { nx } = fake();
  assert.deepEqual(Object.keys(nexusynTools(nx, { allowWrite: false })), ["searchMemory"]);
});
