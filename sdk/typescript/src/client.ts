import { APIConnectionError, NexusynError, StreamError, errorForStatus } from "./errors.js";
import type {
  AddOptions,
  IngestResult,
  ListOptions,
  Memory,
  MemoryList,
  QueryOptions,
  QueryResponse,
  SearchOptions,
  SearchResponse,
  StreamEvent,
} from "./types.js";
import { VERSION } from "./version.js";

export const DEFAULT_BASE_URL = "https://api.nexusyn.ai";

// 500 não repete (tende a se repetir); 503 no stream = "modelo sem streaming".
const RETRY_STATUS = new Set([408, 429, 502, 503, 504]);
const RETRY_STATUS_STREAM = new Set([408, 429, 502, 504]);

export interface NexusynOptions {
  /** Chave da API. Padrão: process.env.NEXUSYN_API_KEY. */
  apiKey?: string;
  /** Padrão: process.env.NEXUSYN_BASE_URL ou https://api.nexusyn.ai. */
  baseURL?: string;
  /** Marca escritas e consultas com o nome do seu app (uso por agente no painel). */
  agent?: string;
  /** Timeout por tentativa, em ms. Padrão 60000. */
  timeout?: number;
  /** Novas tentativas em 408/429/502/503/504 e erro de rede. Padrão 2. */
  maxRetries?: number;
  /** fetch customizado (testes, proxies). Padrão: globalThis.fetch. */
  fetch?: typeof fetch;
}

type Json = Record<string, unknown>;

function env(name: string): string | undefined {
  const p = (globalThis as { process?: { env?: Record<string, string | undefined> } }).process;
  return p?.env?.[name];
}

function clean(obj: Json): Json {
  const out: Json = {};
  for (const [k, v] of Object.entries(obj)) if (v !== undefined && v !== null) out[k] = v;
  return out;
}

function retryAfter(res: Response | undefined): number | undefined {
  const raw = res?.headers.get("retry-after");
  if (!raw) return undefined;
  const n = Number(raw);
  return Number.isFinite(n) && n >= 0 ? n : undefined;
}

function backoffMs(attempt: number, ra: number | undefined): number {
  if (ra !== undefined) return Math.min(ra, 30) * 1000;
  return Math.min(500 * 2 ** attempt, 8000) * (0.75 + Math.random() * 0.5);
}

const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));

async function raiseFor(res: Response): Promise<never> {
  const text = await res.text().catch(() => "");
  let body: unknown = text;
  let message = text || res.statusText || "erro";
  try {
    body = JSON.parse(text);
    if (body && typeof body === "object" && typeof (body as Json).error === "string") {
      message = (body as { error: string }).error;
    }
  } catch {
    /* corpo não-JSON: mantém o texto */
  }
  throw errorForStatus(res.status, message, body, retryAfter(res));
}

/** Parser de Server-Sent Events: devolve eventos completos conforme os blocos chegam. */
export async function* parseSSE(stream: ReadableStream<Uint8Array>): AsyncGenerator<StreamEvent> {
  const reader = stream.getReader();
  const decoder = new TextDecoder();
  let buf = "";
  const flush = function* (block: string): Generator<StreamEvent> {
    let event = "";
    const data: string[] = [];
    for (const raw of block.split("\n")) {
      const line = raw.endsWith("\r") ? raw.slice(0, -1) : raw;
      if (line === "" || line.startsWith(":")) continue;
      const i = line.indexOf(":");
      const field = i === -1 ? line : line.slice(0, i);
      let value = i === -1 ? "" : line.slice(i + 1);
      if (value.startsWith(" ")) value = value.slice(1);
      if (field === "event") event = value;
      else if (field === "data") data.push(value);
    }
    if (data.length === 0) return;
    let payload: Json;
    try {
      const parsed = JSON.parse(data.join("\n"));
      payload = parsed && typeof parsed === "object" ? (parsed as Json) : { error: String(parsed) };
    } catch {
      payload = { error: data.join("\n") };
    }
    if (payload.kind === undefined) payload.kind = event || "message";
    if (payload.kind === "error") throw new StreamError(String(payload.error ?? "erro no stream"));
    yield payload as unknown as StreamEvent;
  };
  try {
    for (;;) {
      const { value, done } = await reader.read();
      if (done) break;
      buf += decoder.decode(value, { stream: true }).replace(/\r\n/g, "\n");
      let idx: number;
      while ((idx = buf.indexOf("\n\n")) !== -1) {
        const block = buf.slice(0, idx);
        buf = buf.slice(idx + 2);
        yield* flush(block);
      }
    }
    buf += decoder.decode();
    if (buf.trim()) yield* flush(buf);
  } finally {
    reader.releaseLock();
  }
}

/**
 * Cliente da API do Nexusyn.
 *
 * ```ts
 * const nx = new Nexusyn(); // lê NEXUSYN_API_KEY
 * await nx.add("Prefere o relatório às segundas", { userId: "user-42" });
 * const { answer } = await nx.query("Quando mandar o relatório?", { userId: "user-42" });
 * ```
 */
export class Nexusyn {
  readonly baseURL: string;
  readonly agent: string | undefined;
  private readonly apiKey: string;
  private readonly timeout: number;
  private readonly maxRetries: number;
  private readonly fetchImpl: typeof fetch;

  constructor(opts: NexusynOptions = {}) {
    const key = opts.apiKey ?? env("NEXUSYN_API_KEY");
    if (!key) throw new NexusynError("apiKey ausente: passe { apiKey } ou defina NEXUSYN_API_KEY");
    this.apiKey = key;
    this.baseURL = (opts.baseURL ?? env("NEXUSYN_BASE_URL") ?? DEFAULT_BASE_URL).replace(/\/+$/, "");
    this.agent = opts.agent;
    this.timeout = opts.timeout ?? 60_000;
    this.maxRetries = Math.max(0, opts.maxRetries ?? 2);
    const f = opts.fetch ?? globalThis.fetch;
    if (!f) throw new NexusynError("fetch indisponível: use Node 18+ ou passe { fetch }");
    this.fetchImpl = f.bind(globalThis);
  }

  private headers(accept = "application/json"): Record<string, string> {
    return {
      Authorization: `Bearer ${this.apiKey}`,
      "Content-Type": "application/json",
      Accept: accept,
      "User-Agent": `nexusyn-js/${VERSION}`,
    };
  }

  private url(path: string, params?: Json): string {
    const u = new URL(this.baseURL + path);
    if (params) for (const [k, v] of Object.entries(clean(params))) u.searchParams.set(k, String(v));
    return u.toString();
  }

  private async send(method: string, url: string, body: Json | undefined, accept: string,
                     retryOn: Set<number>, signal?: AbortSignal): Promise<Response> {
    let lastErr: unknown;
    for (let attempt = 0; attempt <= this.maxRetries; attempt++) {
      const ctrl = new AbortController();
      const timer = setTimeout(() => ctrl.abort(new Error("timeout")), this.timeout);
      const onAbort = () => ctrl.abort(signal?.reason);
      signal?.addEventListener("abort", onAbort, { once: true });
      let res: Response | undefined;
      try {
        res = await this.fetchImpl(url, {
          method,
          headers: this.headers(accept),
          body: body === undefined ? undefined : JSON.stringify(body),
          signal: ctrl.signal,
        });
      } catch (e) {
        if (signal?.aborted) throw e;
        lastErr = new APIConnectionError(e instanceof Error ? e.message : String(e));
      } finally {
        clearTimeout(timer);
        signal?.removeEventListener("abort", onAbort);
      }
      if (res) {
        if (!retryOn.has(res.status) || attempt === this.maxRetries) {
          if (res.status >= 400) await raiseFor(res);
          return res;
        }
        await res.body?.cancel().catch(() => undefined);
      }
      if (attempt < this.maxRetries) await sleep(backoffMs(attempt, retryAfter(res)));
    }
    throw lastErr;
  }

  private async json<T>(method: string, path: string, body?: Json, params?: Json, signal?: AbortSignal): Promise<T> {
    const res = await this.send(method, this.url(path, params), body, "application/json", RETRY_STATUS, signal);
    const text = await res.text();
    return (text ? JSON.parse(text) : null) as T;
  }

  private queryBody(question: string, o: QueryOptions): Json {
    if (!question?.trim()) throw new TypeError("question é obrigatória");
    return clean({
      question,
      user_id: o.userId,
      project: o.project,
      domain: o.domain,
      filters: o.filters,
      limit: o.limit,
      multi_hop: o.multiHop || undefined,
      agent: o.agent ?? this.agent,
    });
  }

  /** Guarda uma memória. Assíncrono no servidor: fica pesquisável em ~1–2 s. */
  add(content: string, o: AddOptions = {}): Promise<IngestResult> {
    if (!content?.trim()) throw new TypeError("content é obrigatório");
    return this.json("POST", "/v1/ingest", clean({
      content,
      title: o.title,
      user_id: o.userId,
      project: o.project,
      domain: o.domain,
      metadata: o.metadata,
      agent: o.agent ?? this.agent,
    }));
  }

  /** Pergunta em linguagem natural: resposta embasada + fontes. */
  query(question: string, o: QueryOptions = {}): Promise<QueryResponse> {
    return this.json("POST", "/v1/query", this.queryBody(question, o), undefined, o.signal);
  }

  /** Como query(), mas em eventos: sources → delta… → done. Erro no meio do stream lança StreamError. */
  async *queryStream(question: string, o: QueryOptions = {}): AsyncGenerator<StreamEvent> {
    const res = await this.send("POST", this.url("/v1/query/stream"), this.queryBody(question, o),
      "text/event-stream", RETRY_STATUS_STREAM, o.signal);
    if (!res.body) return;
    yield* parseSSE(res.body);
  }

  /** Trechos ranqueados, sem resposta composta. */
  search(query: string, o: SearchOptions = {}): Promise<SearchResponse> {
    if (!query?.trim()) throw new TypeError("query é obrigatória");
    return this.json("POST", "/v1/search", clean({
      query,
      user_id: o.userId,
      project: o.project,
      domain: o.domain,
      filters: o.filters,
      limit: o.limit,
      mode: o.mode,
    }), undefined, o.signal);
  }

  get(id: number): Promise<Memory> {
    return this.json("GET", `/v1/memories/${Math.trunc(id)}`);
  }

  /** Edita a memória no lugar e re-indexa. Use para corrigir um fato desatualizado. */
  update(id: number, content: string, o: { title?: string; project?: string } = {}): Promise<{ id: number; status: string }> {
    if (!content?.trim()) throw new TypeError("content é obrigatório");
    return this.json("PUT", `/v1/memories/${Math.trunc(id)}`, clean({ content, title: o.title, project: o.project }));
  }

  delete(id: number): Promise<{ id: number; status: string }> {
    return this.json("DELETE", `/v1/memories/${Math.trunc(id)}`);
  }

  /** Lista memórias (filtro estrito por userId/project). Paginado. */
  list(o: ListOptions = {}): Promise<MemoryList> {
    return this.json("GET", "/v1/memories", undefined, {
      user_id: o.userId, project: o.project, domain: o.domain, q: o.q, limit: o.limit, offset: o.offset,
    });
  }

  /** Exporta memórias com conteúdo completo (ex.: todas as de um usuário final). */
  export(o: Omit<ListOptions, "limit" | "offset"> = {}): Promise<Json> {
    return this.json("GET", "/v1/export", undefined, {
      user_id: o.userId, project: o.project, domain: o.domain, q: o.q,
    });
  }

  /** Pacote de contexto de início de sessão. */
  context(o: { project?: string } = {}): Promise<Json> {
    return this.json("GET", "/v1/context", undefined, { project: o.project });
  }

  /** Entidades relacionadas no grafo de conhecimento. */
  related(entitySlug: string, o: { depth?: number } = {}): Promise<Json> {
    return this.json("GET", `/v1/entities/${encodeURIComponent(entitySlug)}/related`, undefined, { depth: o.depth });
  }
}
