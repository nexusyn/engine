/** Valor escalar aceito nos filtros de metadata. */
export type FilterValue = string | number | boolean;

/** Condição sobre um campo: valor direto (= eq) ou objeto de operadores. */
export type FieldCondition =
  | FilterValue
  | {
      eq?: FilterValue;
      ne?: FilterValue;
      in?: FilterValue[];
      nin?: FilterValue[];
      gt?: number | string;
      gte?: number | string;
      lt?: number | string;
      lte?: number | string;
      exists?: boolean;
    };

/**
 * Filtro de metadata. Vários campos no mesmo objeto = AND. `and`/`or` combinam filtros.
 * Nomes com ponto acessam campos aninhados (`"source.app"`).
 */
export type MetadataFilter =
  | { and: MetadataFilter[] }
  | { or: MetadataFilter[] }
  | { [field: string]: FieldCondition | MetadataFilter[] };

export interface Scope {
  /** Usuário final. Traz as memórias dele + as da organização, nunca as de outro usuário. */
  userId?: string;
  /** Projeto. Traz o projeto + as memórias globais. */
  project?: string;
  domain?: string;
}

export interface AddOptions extends Scope {
  title?: string;
  metadata?: Record<string, unknown>;
  agent?: string;
}

export interface QueryOptions extends Scope {
  filters?: MetadataFilter;
  limit?: number;
  multiHop?: boolean;
  agent?: string;
  signal?: AbortSignal;
}

export interface SearchOptions extends Scope {
  filters?: MetadataFilter;
  limit?: number;
  mode?: "hybrid" | "vector" | "fts";
  signal?: AbortSignal;
}

export interface ListOptions extends Scope {
  q?: string;
  limit?: number;
  offset?: number;
}

export interface IngestResult {
  job_id: number;
  status: string;
  message?: string;
}

export interface Source {
  chunk_id: number;
  page_id: number;
  position: number;
  content: string;
  page_title: string;
  page_slug: string;
  domain: string;
  project?: string;
  user_id?: string;
  score: number;
  source: string;
}

export interface Usage {
  tokens_in: number;
  tokens_out: number;
  latency_ms: number;
  reranked: boolean;
}

export interface QueryResponse {
  question: string;
  answer: string;
  sources: Source[];
  usage: Usage;
}

export interface SearchResponse {
  query: string;
  mode: string;
  results: Source[];
  total: number;
}

export type StreamEvent =
  | { kind: "sources"; sources: Source[] }
  | { kind: "delta"; delta: string }
  | { kind: "done"; usage?: Usage };

export interface Memory {
  id: number;
  title: string;
  content: string;
  domain: string;
  agent: string;
  project: string;
  user_id: string;
  metadata: Record<string, unknown>;
  created_at: string;
}

export interface MemoryListItem {
  id: number;
  title: string;
  domain: string;
  project?: string;
  user_id?: string;
  agent: string;
  preview: string;
  created_at: string;
}

export interface MemoryList {
  pages: MemoryListItem[];
  count: number;
  total: number;
  limit: number;
  offset: number;
  has_more: boolean;
}
