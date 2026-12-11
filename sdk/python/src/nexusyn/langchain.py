"""Integração com o LangChain: NexusynRetriever (BaseRetriever).

    pip install "nexusyn[langchain]"

    from nexusyn import Nexusyn
    from nexusyn.langchain import NexusynRetriever

    retriever = NexusynRetriever(client=Nexusyn(), user_id="user-42", k=8)
    docs = retriever.invoke("When should I send the report?")

Usa POST /v1/search (trechos ranqueados, sem resposta composta). O escopo
(user_id/project/filters) é fixado na construção, pelo seu código no servidor.
"""

from __future__ import annotations

from typing import Any, Dict, List, Optional

try:
    from langchain_core.callbacks import AsyncCallbackManagerForRetrieverRun, CallbackManagerForRetrieverRun
    from langchain_core.documents import Document
    from langchain_core.retrievers import BaseRetriever
except ImportError as e:  # pragma: no cover
    raise ImportError('nexusyn.langchain requer langchain-core: pip install "nexusyn[langchain]"') from e

from pydantic import ConfigDict

from .client import AsyncNexusyn, Nexusyn
from .types import Source


def _to_document(s: Source) -> Document:
    meta: Dict[str, Any] = {
        "memory_id": s.get("page_id"),
        "chunk_id": s.get("chunk_id"),
        "title": s.get("page_title"),
        "domain": s.get("domain"),
        "score": s.get("score"),
    }
    if s.get("project"):
        meta["project"] = s["project"]
    if s.get("user_id"):
        meta["user_id"] = s["user_id"]
    return Document(page_content=s.get("content", ""), metadata=meta)


class NexusynRetriever(BaseRetriever):
    """Recupera memórias do Nexusyn como Documents do LangChain.

    Passe `client` (síncrono) e, para uso assíncrono, `async_client`. Sem
    `async_client`, o caminho async roda o cliente síncrono em thread (padrão do
    LangChain).
    """

    model_config = ConfigDict(arbitrary_types_allowed=True)

    client: Nexusyn
    async_client: Optional[AsyncNexusyn] = None
    user_id: Optional[str] = None
    project: Optional[str] = None
    domain: Optional[str] = None
    filters: Optional[Dict[str, Any]] = None
    k: int = 8
    mode: Optional[str] = None

    def _kwargs(self) -> Dict[str, Any]:
        return dict(user_id=self.user_id, project=self.project, domain=self.domain,
                    filters=self.filters, limit=self.k, mode=self.mode)

    def _get_relevant_documents(self, query: str, *, run_manager: CallbackManagerForRetrieverRun) -> List[Document]:
        resp = self.client.search(query, **self._kwargs())
        return [_to_document(s) for s in resp.get("results", [])]

    async def _aget_relevant_documents(self, query: str, *,
                                       run_manager: AsyncCallbackManagerForRetrieverRun) -> List[Document]:
        if self.async_client is None:
            return await super()._aget_relevant_documents(query, run_manager=run_manager)
        resp = await self.async_client.search(query, **self._kwargs())
        return [_to_document(s) for s in resp.get("results", [])]
