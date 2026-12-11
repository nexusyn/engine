/**
 * Integração com o Vercel AI SDK: ferramentas de memória para generateText/streamText.
 *
 * ```ts
 * import { generateText, isStepCount } from "ai";
 * import { Nexusyn } from "nexusyn";
 * import { nexusynTools } from "nexusyn/ai-sdk";
 *
 * const tools = nexusynTools(new Nexusyn(), { userId: session.userId });
 * await generateText({ model, tools, stopWhen: isStepCount(5), prompt });
 * ```
 *
 * O escopo (userId/project) é fixado aqui, pelo seu código no servidor — o modelo
 * NÃO escolhe de quem é a memória que lê ou grava.
 */
import { tool, type Tool } from "ai";
import { z } from "zod";

import type { Nexusyn } from "./client.js";
import type { MetadataFilter } from "./types.js";

export interface NexusynToolsOptions {
  /** Usuário final dono da conversa. Lê as memórias dele + as da organização. */
  userId?: string;
  project?: string;
  /** Filtro de metadata aplicado em toda busca. */
  filters?: MetadataFilter;
  /** Quantas memórias considerar por busca (padrão do servidor se omitido). */
  limit?: number;
  /** Metadata gravada junto de toda memória salva pela ferramenta. */
  metadata?: Record<string, unknown>;
  /** false = só a ferramenta de leitura (sem addMemory). Padrão true. */
  allowWrite?: boolean;
}

export interface SearchMemoryOutput {
  answer: string;
  sources: { title: string; excerpt: string }[];
}

export interface AddMemoryOutput {
  saved: boolean;
  job_id: number;
}

/**
 * Tipo de retorno explícito: sem ele o .d.ts inlinaria a estrutura interna do Tool
 * e importaria @ai-sdk/provider-utils (dependência transitiva — quebra no pnpm).
 */
export type NexusynTools = {
  searchMemory: Tool<{ query: string }, SearchMemoryOutput>;
  addMemory?: Tool<{ content: string; title?: string }, AddMemoryOutput>;
};

/** Trecho de fonte devolvido ao modelo (curto, para não estourar o contexto). */
const SOURCE_CHARS = 500;

export function nexusynTools(client: Nexusyn, opts: NexusynToolsOptions = {}): NexusynTools {
  const searchMemory = tool({
    description:
      "Search long-term memory about the user and past conversations. Use before answering anything that may depend on what the user said or did before (preferences, facts, history).",
    inputSchema: z.object({
      query: z.string().min(1).describe("What to recall, in natural language"),
    }),
    execute: async ({ query }): Promise<SearchMemoryOutput> => {
      const r = await client.query(query, {
        userId: opts.userId,
        project: opts.project,
        filters: opts.filters,
        limit: opts.limit,
      });
      return {
        answer: r.answer,
        sources: r.sources.map((s) => ({ title: s.page_title, excerpt: s.content.slice(0, SOURCE_CHARS) })),
      };
    },
  });

  if (opts.allowWrite === false) return { searchMemory };

  const addMemory = tool({
    description:
      "Save a durable fact about the user (preference, decision, personal detail, outcome) so it can be recalled in future conversations. Save one self-contained fact per call; do not save small talk.",
    inputSchema: z.object({
      content: z.string().min(1).describe("The fact to remember, self-contained"),
      title: z.string().optional().describe("Short label"),
    }),
    execute: async ({ content, title }): Promise<AddMemoryOutput> => {
      const r = await client.add(content, {
        title,
        userId: opts.userId,
        project: opts.project,
        metadata: opts.metadata,
      });
      return { saved: true, job_id: r.job_id };
    },
  });

  return { searchMemory, addMemory };
}
