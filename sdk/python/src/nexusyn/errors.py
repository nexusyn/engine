"""Erros tipados do SDK. Todos herdam de NexusynError."""

from __future__ import annotations

from typing import Optional


class NexusynError(Exception):
    """Base de todos os erros do SDK."""


class APIConnectionError(NexusynError):
    """Falha de rede ou timeout antes de receber resposta da API."""


class APIStatusError(NexusynError):
    """A API respondeu com status de erro (4xx/5xx)."""

    def __init__(self, message: str, *, status_code: int, body: object = None) -> None:
        super().__init__(f"{status_code}: {message}")
        self.message = message
        self.status_code = status_code
        self.body = body


class BadRequestError(APIStatusError):
    """400 — pedido inválido (campo obrigatório ausente, user_id ou filters inválidos)."""


class AuthenticationError(APIStatusError):
    """401/403 — chave ausente, inválida, sem permissão, ou organização suspensa."""


class QuotaExceededError(APIStatusError):
    """402 — cota do plano atingida (memórias ou consultas do mês)."""


class NotFoundError(APIStatusError):
    """404 — recurso não existe (ex.: id de memória)."""


class RateLimitError(APIStatusError):
    """429 — limite de requisições por segundo. `retry_after` em segundos, quando informado."""

    def __init__(self, message: str, *, status_code: int, body: object = None,
                 retry_after: Optional[float] = None) -> None:
        super().__init__(message, status_code=status_code, body=body)
        self.retry_after = retry_after


class ServerError(APIStatusError):
    """5xx — erro do servidor."""


class StreamError(NexusynError):
    """Erro emitido no meio de um stream (evento `error`), depois do status 200."""


def error_for_status(status_code: int, message: str, body: object = None,
                     retry_after: Optional[float] = None) -> APIStatusError:
    if status_code == 400:
        return BadRequestError(message, status_code=status_code, body=body)
    if status_code in (401, 403):
        return AuthenticationError(message, status_code=status_code, body=body)
    if status_code == 402:
        return QuotaExceededError(message, status_code=status_code, body=body)
    if status_code == 404:
        return NotFoundError(message, status_code=status_code, body=body)
    if status_code == 429:
        return RateLimitError(message, status_code=status_code, body=body, retry_after=retry_after)
    if status_code >= 500:
        return ServerError(message, status_code=status_code, body=body)
    return APIStatusError(message, status_code=status_code, body=body)
