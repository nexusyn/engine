"""Clientes síncrono (Nexusyn) e assíncrono (AsyncNexusyn) da API do Nexusyn."""

from __future__ import annotations

import asyncio
import json
import os
import random
import time
from urllib.parse import quote
from typing import Any, AsyncIterator, Dict, Iterator, List, Mapping, Optional, Tuple

import httpx

from ._version import __version__
from .errors import APIConnectionError, NexusynError, StreamError, error_for_status
from .types import (
    IngestResult,
    Memory,
    MemoryList,
    QueryResponse,
    SearchResponse,
    StreamEvent,
)

DEFAULT_BASE_URL = "https://api.nexusyn.ai"
DEFAULT_TIMEOUT = 60.0
DEFAULT_MAX_RETRIES = 2

# Status que valem nova tentativa. 500 fica de fora (erro do servidor que tende a se
# repetir); 503 no stream significa "modelo sem streaming" e não muda com retry.
_RETRY_STATUS = {408, 429, 502, 503, 504}
_RETRY_STATUS_STREAM = {408, 429, 502, 504}


def _clean(d: Mapping[str, Any]) -> Dict[str, Any]:
    """Remove campos None — a API trata ausência como "não informado"."""
    return {k: v for k, v in d.items() if v is not None}


def _error_message(resp: httpx.Response) -> Tuple[str, Any]:
    try:
        body = resp.json()
    except ValueError:
        return (resp.text or resp.reason_phrase or "erro"), resp.text
    if isinstance(body, dict) and isinstance(body.get("error"), str):
        return body["error"], body
    return str(body), body


def _retry_after(resp: Optional[httpx.Response]) -> Optional[float]:
    if resp is None:
        return None
    raw = resp.headers.get("retry-after")
    if not raw:
        return None
    try:
        return max(0.0, float(raw))
    except ValueError:
        return None


def _backoff(attempt: int, retry_after: Optional[float]) -> float:
    if retry_after is not None:
        return min(retry_after, 30.0)
    return min(0.5 * (2 ** attempt), 8.0) * (0.75 + random.random() * 0.5)


def _raise_for(resp: httpx.Response) -> None:
    if resp.status_code < 400:
        return
    msg, body = _error_message(resp)
    raise error_for_status(resp.status_code, msg, body, _retry_after(resp))


def _parse_sse(lines: Iterator[str]) -> Iterator[StreamEvent]:
    event, data = "", []
    for line in lines:
        if line == "":
            if data:
                yield _sse_event(event, "\n".join(data))
            event, data = "", []
            continue
        if line.startswith(":"):
            continue
        field, _, value = line.partition(":")
        value = value[1:] if value.startswith(" ") else value
        if field == "event":
            event = value
        elif field == "data":
            data.append(value)
    if data:
        yield _sse_event(event, "\n".join(data))


def _sse_event(event: str, data: str) -> StreamEvent:
    try:
        payload = json.loads(data)
    except ValueError:
        payload = {"error": data}
    if not isinstance(payload, dict):
        payload = {"error": str(payload)}
    payload.setdefault("kind", event or "message")
    if payload["kind"] == "error":
        raise StreamError(str(payload.get("error", "erro no stream")))
    return payload  # type: ignore[return-value]


class _Base:
    def __init__(self, api_key: Optional[str], base_url: Optional[str], agent: Optional[str],
                 timeout: float, max_retries: int) -> None:
        key = api_key or os.environ.get("NEXUSYN_API_KEY")
        if not key:
            raise NexusynError("api_key ausente: passe api_key=... ou defina NEXUSYN_API_KEY")
        self.base_url = (base_url or os.environ.get("NEXUSYN_BASE_URL") or DEFAULT_BASE_URL).rstrip("/")
        self.agent = agent
        self.timeout = timeout
        self.max_retries = max(0, max_retries)
        self._headers = {
            "Authorization": f"Bearer {key}",
            "User-Agent": f"nexusyn-python/{__version__}",
            "Accept": "application/json",
        }

    # ── Corpos das requisições (compartilhados pelos dois clientes) ──────────────

    def _ingest_body(self, content: str, title: Optional[str], user_id: Optional[str],
                     project: Optional[str], domain: Optional[str],
                     metadata: Optional[Mapping[str, Any]], agent: Optional[str]) -> Dict[str, Any]:
        if not content or not content.strip():
            raise ValueError("content é obrigatório")
        return _clean({"content": content, "title": title, "user_id": user_id, "project": project,
                       "domain": domain, "metadata": dict(metadata) if metadata else None,
                       "agent": agent or self.agent})

    def _query_body(self, question: str, user_id: Optional[str], project: Optional[str],
                    domain: Optional[str], filters: Optional[Mapping[str, Any]], limit: Optional[int],
                    multi_hop: Optional[bool], agent: Optional[str]) -> Dict[str, Any]:
        if not question or not question.strip():
            raise ValueError("question é obrigatória")
        return _clean({"question": question, "user_id": user_id, "project": project, "domain": domain,
                       "filters": dict(filters) if filters else None, "limit": limit,
                       "multi_hop": multi_hop or None, "agent": agent or self.agent})

    @staticmethod
    def _search_body(query: str, user_id: Optional[str], project: Optional[str], domain: Optional[str],
                     filters: Optional[Mapping[str, Any]], limit: Optional[int],
                     mode: Optional[str]) -> Dict[str, Any]:
        if not query or not query.strip():
            raise ValueError("query é obrigatória")
        return _clean({"query": query, "user_id": user_id, "project": project, "domain": domain,
                       "filters": dict(filters) if filters else None, "limit": limit, "mode": mode})

    @staticmethod
    def _list_params(user_id: Optional[str], project: Optional[str], domain: Optional[str],
                     q: Optional[str], limit: Optional[int], offset: Optional[int]) -> Dict[str, Any]:
        return _clean({"user_id": user_id, "project": project, "domain": domain, "q": q,
                       "limit": limit, "offset": offset})


class Nexusyn(_Base):
    """Cliente síncrono.

    >>> client = Nexusyn(api_key="nx_...")   # ou NEXUSYN_API_KEY no ambiente
    >>> client.add("Prefere o relatório às segundas", user_id="user-42")
    >>> client.query("Quando mandar o relatório?", user_id="user-42")["answer"]
    """

    def __init__(self, api_key: Optional[str] = None, *, base_url: Optional[str] = None,
                 agent: Optional[str] = None, timeout: float = DEFAULT_TIMEOUT,
                 max_retries: int = DEFAULT_MAX_RETRIES, http_client: Optional[httpx.Client] = None) -> None:
        super().__init__(api_key, base_url, agent, timeout, max_retries)
        self._http = http_client or httpx.Client(timeout=timeout)
        self._owns_http = http_client is None

    def close(self) -> None:
        if self._owns_http:
            self._http.close()

    def __enter__(self) -> "Nexusyn":
        return self

    def __exit__(self, *exc: object) -> None:
        self.close()

    def _request(self, method: str, path: str, *, json_body: Any = None,
                 params: Optional[Mapping[str, Any]] = None) -> Any:
        url = self.base_url + path
        last: Optional[Exception] = None
        for attempt in range(self.max_retries + 1):
            resp: Optional[httpx.Response] = None
            try:
                resp = self._http.request(method, url, json=json_body, params=params, headers=self._headers)
            except httpx.TransportError as e:
                last = APIConnectionError(str(e) or e.__class__.__name__)
            else:
                if resp.status_code not in _RETRY_STATUS or attempt == self.max_retries:
                    _raise_for(resp)
                    return resp.json() if resp.content else None
            if attempt < self.max_retries:
                time.sleep(_backoff(attempt, _retry_after(resp)))
        assert last is not None
        raise last

    # ── Memória ──────────────────────────────────────────────────────────────

    def add(self, content: str, *, title: Optional[str] = None, user_id: Optional[str] = None,
            project: Optional[str] = None, domain: Optional[str] = None,
            metadata: Optional[Mapping[str, Any]] = None, agent: Optional[str] = None) -> IngestResult:
        """Guarda uma memória. Assíncrono no servidor: fica pesquisável em ~1–2 s."""
        body = self._ingest_body(content, title, user_id, project, domain, metadata, agent)
        return self._request("POST", "/v1/ingest", json_body=body)

    def query(self, question: str, *, user_id: Optional[str] = None, project: Optional[str] = None,
              domain: Optional[str] = None, filters: Optional[Mapping[str, Any]] = None,
              limit: Optional[int] = None, multi_hop: Optional[bool] = None,
              agent: Optional[str] = None) -> QueryResponse:
        """Pergunta em linguagem natural: resposta embasada + fontes."""
        body = self._query_body(question, user_id, project, domain, filters, limit, multi_hop, agent)
        return self._request("POST", "/v1/query", json_body=body)

    def query_stream(self, question: str, *, user_id: Optional[str] = None,
                     project: Optional[str] = None, domain: Optional[str] = None,
                     filters: Optional[Mapping[str, Any]] = None, limit: Optional[int] = None,
                     multi_hop: Optional[bool] = None, agent: Optional[str] = None) -> Iterator[StreamEvent]:
        """Como query(), mas a resposta chega em eventos: sources → delta… → done.

        Erro no meio do stream levanta StreamError.
        """
        body = self._query_body(question, user_id, project, domain, filters, limit, multi_hop, agent)
        headers = {**self._headers, "Accept": "text/event-stream"}
        url = self.base_url + "/v1/query/stream"
        for attempt in range(self.max_retries + 1):
            try:
                with self._http.stream("POST", url, json=body, headers=headers) as resp:
                    if resp.status_code in _RETRY_STATUS_STREAM and attempt < self.max_retries:
                        wait = _backoff(attempt, _retry_after(resp))
                    elif resp.status_code >= 400:
                        resp.read()
                        _raise_for(resp)
                        return
                    else:
                        yield from _parse_sse(resp.iter_lines())
                        return
            except httpx.TransportError as e:
                if attempt == self.max_retries:
                    raise APIConnectionError(str(e) or e.__class__.__name__) from e
                wait = _backoff(attempt, None)
            time.sleep(wait)

    def search(self, query: str, *, user_id: Optional[str] = None, project: Optional[str] = None,
               domain: Optional[str] = None, filters: Optional[Mapping[str, Any]] = None,
               limit: Optional[int] = None, mode: Optional[str] = None) -> SearchResponse:
        """Trechos ranqueados, sem resposta composta. mode: hybrid (padrão) | vector | fts."""
        body = self._search_body(query, user_id, project, domain, filters, limit, mode)
        return self._request("POST", "/v1/search", json_body=body)

    def get(self, memory_id: int) -> Memory:
        return self._request("GET", f"/v1/memories/{int(memory_id)}")

    def update(self, memory_id: int, content: str, *, title: Optional[str] = None,
               project: Optional[str] = None) -> Dict[str, Any]:
        """Edita a memória no lugar e re-indexa. Use para corrigir um fato desatualizado."""
        if not content or not content.strip():
            raise ValueError("content é obrigatório")
        return self._request("PUT", f"/v1/memories/{int(memory_id)}",
                             json_body=_clean({"content": content, "title": title, "project": project}))

    def delete(self, memory_id: int) -> Dict[str, Any]:
        return self._request("DELETE", f"/v1/memories/{int(memory_id)}")

    def list(self, *, user_id: Optional[str] = None, project: Optional[str] = None,
             domain: Optional[str] = None, q: Optional[str] = None, limit: Optional[int] = None,
             offset: Optional[int] = None) -> MemoryList:
        """Lista memórias (filtro estrito por user_id/project). Paginado: limit/offset/has_more."""
        return self._request("GET", "/v1/memories", params=self._list_params(user_id, project, domain, q, limit, offset))

    def export(self, *, user_id: Optional[str] = None, project: Optional[str] = None,
               domain: Optional[str] = None, q: Optional[str] = None) -> Dict[str, Any]:
        """Exporta memórias com conteúdo completo (ex.: todas as de um usuário final)."""
        return self._request("GET", "/v1/export", params=_clean({"user_id": user_id, "project": project,
                                                                 "domain": domain, "q": q}))

    def context(self, *, project: Optional[str] = None) -> Dict[str, Any]:
        """Pacote de contexto de início de sessão (guidelines, perfil, índice do projeto…)."""
        return self._request("GET", "/v1/context", params=_clean({"project": project}))

    def related(self, entity_slug: str, *, depth: Optional[int] = None) -> Dict[str, Any]:
        """Entidades relacionadas no grafo de conhecimento."""
        return self._request("GET", f"/v1/entities/{quote(entity_slug, safe='')}/related",
                             params=_clean({"depth": depth}))


class AsyncNexusyn(_Base):
    """Cliente assíncrono — mesma interface do Nexusyn, com await."""

    def __init__(self, api_key: Optional[str] = None, *, base_url: Optional[str] = None,
                 agent: Optional[str] = None, timeout: float = DEFAULT_TIMEOUT,
                 max_retries: int = DEFAULT_MAX_RETRIES,
                 http_client: Optional[httpx.AsyncClient] = None) -> None:
        super().__init__(api_key, base_url, agent, timeout, max_retries)
        self._http = http_client or httpx.AsyncClient(timeout=timeout)
        self._owns_http = http_client is None

    async def aclose(self) -> None:
        if self._owns_http:
            await self._http.aclose()

    async def __aenter__(self) -> "AsyncNexusyn":
        return self

    async def __aexit__(self, *exc: object) -> None:
        await self.aclose()

    async def _request(self, method: str, path: str, *, json_body: Any = None,
                       params: Optional[Mapping[str, Any]] = None) -> Any:
        url = self.base_url + path
        last: Optional[Exception] = None
        for attempt in range(self.max_retries + 1):
            resp: Optional[httpx.Response] = None
            try:
                resp = await self._http.request(method, url, json=json_body, params=params, headers=self._headers)
            except httpx.TransportError as e:
                last = APIConnectionError(str(e) or e.__class__.__name__)
            else:
                if resp.status_code not in _RETRY_STATUS or attempt == self.max_retries:
                    _raise_for(resp)
                    return resp.json() if resp.content else None
            if attempt < self.max_retries:
                await asyncio.sleep(_backoff(attempt, _retry_after(resp)))
        assert last is not None
        raise last

    async def add(self, content: str, *, title: Optional[str] = None, user_id: Optional[str] = None,
                  project: Optional[str] = None, domain: Optional[str] = None,
                  metadata: Optional[Mapping[str, Any]] = None, agent: Optional[str] = None) -> IngestResult:
        body = self._ingest_body(content, title, user_id, project, domain, metadata, agent)
        return await self._request("POST", "/v1/ingest", json_body=body)

    async def query(self, question: str, *, user_id: Optional[str] = None, project: Optional[str] = None,
                    domain: Optional[str] = None, filters: Optional[Mapping[str, Any]] = None,
                    limit: Optional[int] = None, multi_hop: Optional[bool] = None,
                    agent: Optional[str] = None) -> QueryResponse:
        body = self._query_body(question, user_id, project, domain, filters, limit, multi_hop, agent)
        return await self._request("POST", "/v1/query", json_body=body)

    async def query_stream(self, question: str, *, user_id: Optional[str] = None,
                           project: Optional[str] = None, domain: Optional[str] = None,
                           filters: Optional[Mapping[str, Any]] = None, limit: Optional[int] = None,
                           multi_hop: Optional[bool] = None,
                           agent: Optional[str] = None) -> AsyncIterator[StreamEvent]:
        body = self._query_body(question, user_id, project, domain, filters, limit, multi_hop, agent)
        headers = {**self._headers, "Accept": "text/event-stream"}
        url = self.base_url + "/v1/query/stream"
        for attempt in range(self.max_retries + 1):
            try:
                async with self._http.stream("POST", url, json=body, headers=headers) as resp:
                    if resp.status_code in _RETRY_STATUS_STREAM and attempt < self.max_retries:
                        wait = _backoff(attempt, _retry_after(resp))
                    elif resp.status_code >= 400:
                        await resp.aread()
                        _raise_for(resp)
                        return
                    else:
                        lines: List[str] = []
                        async for line in resp.aiter_lines():
                            lines.append(line)
                            if line == "":
                                for evt in _parse_sse(iter(lines)):
                                    yield evt
                                lines = []
                        for evt in _parse_sse(iter(lines)):
                            yield evt
                        return
            except httpx.TransportError as e:
                if attempt == self.max_retries:
                    raise APIConnectionError(str(e) or e.__class__.__name__) from e
                wait = _backoff(attempt, None)
            await asyncio.sleep(wait)

    async def search(self, query: str, *, user_id: Optional[str] = None, project: Optional[str] = None,
                     domain: Optional[str] = None, filters: Optional[Mapping[str, Any]] = None,
                     limit: Optional[int] = None, mode: Optional[str] = None) -> SearchResponse:
        body = self._search_body(query, user_id, project, domain, filters, limit, mode)
        return await self._request("POST", "/v1/search", json_body=body)

    async def get(self, memory_id: int) -> Memory:
        return await self._request("GET", f"/v1/memories/{int(memory_id)}")

    async def update(self, memory_id: int, content: str, *, title: Optional[str] = None,
                     project: Optional[str] = None) -> Dict[str, Any]:
        if not content or not content.strip():
            raise ValueError("content é obrigatório")
        return await self._request("PUT", f"/v1/memories/{int(memory_id)}",
                                   json_body=_clean({"content": content, "title": title, "project": project}))

    async def delete(self, memory_id: int) -> Dict[str, Any]:
        return await self._request("DELETE", f"/v1/memories/{int(memory_id)}")

    async def list(self, *, user_id: Optional[str] = None, project: Optional[str] = None,
                   domain: Optional[str] = None, q: Optional[str] = None, limit: Optional[int] = None,
                   offset: Optional[int] = None) -> MemoryList:
        return await self._request("GET", "/v1/memories",
                                   params=self._list_params(user_id, project, domain, q, limit, offset))

    async def export(self, *, user_id: Optional[str] = None, project: Optional[str] = None,
                     domain: Optional[str] = None, q: Optional[str] = None) -> Dict[str, Any]:
        return await self._request("GET", "/v1/export", params=_clean({"user_id": user_id, "project": project,
                                                                       "domain": domain, "q": q}))

    async def context(self, *, project: Optional[str] = None) -> Dict[str, Any]:
        return await self._request("GET", "/v1/context", params=_clean({"project": project}))

    async def related(self, entity_slug: str, *, depth: Optional[int] = None) -> Dict[str, Any]:
        return await self._request("GET", f"/v1/entities/{quote(entity_slug, safe='')}/related",
                                   params=_clean({"depth": depth}))
