"""Tipos das respostas da API (TypedDict — o SDK devolve dicts JSON simples)."""

from __future__ import annotations

from typing import Any, Dict, List, NotRequired, TypedDict


class IngestResult(TypedDict):
    job_id: int
    status: str
    message: NotRequired[str]


class Source(TypedDict):
    chunk_id: int
    page_id: int
    position: int
    content: str
    page_title: str
    page_slug: str
    domain: str
    project: NotRequired[str]
    user_id: NotRequired[str]
    score: float
    source: str


class Usage(TypedDict):
    tokens_in: int
    tokens_out: int
    latency_ms: int
    reranked: bool


class QueryResponse(TypedDict):
    question: str
    answer: str
    sources: List[Source]
    usage: Usage


class SearchResponse(TypedDict):
    query: str
    mode: str
    results: List[Source]
    total: int


class StreamEvent(TypedDict):
    """Evento do /v1/query/stream. `kind` ∈ sources | delta | done | error."""

    kind: str
    sources: NotRequired[List[Source]]
    delta: NotRequired[str]
    usage: NotRequired[Usage]
    error: NotRequired[str]


class Memory(TypedDict):
    id: int
    title: str
    content: str
    domain: str
    agent: str
    project: str
    user_id: str
    metadata: Dict[str, Any]
    created_at: str


class MemoryListItem(TypedDict):
    id: int
    title: str
    domain: str
    project: NotRequired[str]
    user_id: NotRequired[str]
    agent: str
    preview: str
    created_at: str


class MemoryList(TypedDict):
    pages: List[MemoryListItem]
    count: int
    total: int
    limit: int
    offset: int
    has_more: bool
