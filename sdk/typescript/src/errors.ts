/** Base de todos os erros do SDK. */
export class NexusynError extends Error {
  constructor(message: string) {
    super(message);
    this.name = new.target.name;
  }
}

/** Falha de rede ou timeout antes de receber resposta da API. */
export class APIConnectionError extends NexusynError {}

/** A API respondeu com status de erro (4xx/5xx). */
export class APIStatusError extends NexusynError {
  readonly status: number;
  readonly body: unknown;
  /** Mensagem da API (sem o prefixo do status). */
  readonly apiMessage: string;

  constructor(status: number, apiMessage: string, body?: unknown) {
    super(`${status}: ${apiMessage}`);
    this.status = status;
    this.apiMessage = apiMessage;
    this.body = body;
  }
}

/** 400 — pedido inválido (campo obrigatório ausente, user_id ou filters inválidos). */
export class BadRequestError extends APIStatusError {}
/** 401/403 — chave inválida, sem permissão, ou organização suspensa. */
export class AuthenticationError extends APIStatusError {}
/** 402 — cota do plano atingida. */
export class QuotaExceededError extends APIStatusError {}
/** 404 — recurso não existe. */
export class NotFoundError extends APIStatusError {}
/** 5xx — erro do servidor. */
export class ServerError extends APIStatusError {}

/** 429 — limite de requisições. `retryAfter` em segundos, quando informado. */
export class RateLimitError extends APIStatusError {
  readonly retryAfter: number | undefined;
  constructor(status: number, apiMessage: string, body?: unknown, retryAfter?: number) {
    super(status, apiMessage, body);
    this.retryAfter = retryAfter;
  }
}

/** Erro emitido no meio de um stream (evento `error`), depois do status 200. */
export class StreamError extends NexusynError {}

export function errorForStatus(status: number, message: string, body?: unknown, retryAfter?: number): APIStatusError {
  if (status === 400) return new BadRequestError(status, message, body);
  if (status === 401 || status === 403) return new AuthenticationError(status, message, body);
  if (status === 402) return new QuotaExceededError(status, message, body);
  if (status === 404) return new NotFoundError(status, message, body);
  if (status === 429) return new RateLimitError(status, message, body, retryAfter);
  if (status >= 500) return new ServerError(status, message, body);
  return new APIStatusError(status, message, body);
}
