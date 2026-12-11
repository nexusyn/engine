"""Cliente oficial em Python da API do Nexusyn — memória de longo prazo para agentes de IA.

    from nexusyn import Nexusyn

    client = Nexusyn()  # lê NEXUSYN_API_KEY
    client.add("Prefere o relatório às segundas", user_id="user-42")
    print(client.query("Quando mandar o relatório?", user_id="user-42")["answer"])
"""

from ._version import __version__
from .client import AsyncNexusyn, Nexusyn
from .errors import (
    APIConnectionError,
    APIStatusError,
    AuthenticationError,
    BadRequestError,
    NexusynError,
    NotFoundError,
    QuotaExceededError,
    RateLimitError,
    ServerError,
    StreamError,
)

__all__ = [
    "__version__",
    "Nexusyn",
    "AsyncNexusyn",
    "NexusynError",
    "APIConnectionError",
    "APIStatusError",
    "BadRequestError",
    "AuthenticationError",
    "QuotaExceededError",
    "NotFoundError",
    "RateLimitError",
    "ServerError",
    "StreamError",
]
