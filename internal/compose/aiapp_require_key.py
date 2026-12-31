"""ASGI middleware for `vllm serve --middleware`: ask for the API key everywhere.

With an API key set, vLLM asks for it only under /v1, /v2, /inference and
/cohere. Other paths, such as /invocations, /pooling, /score, /rerank and
/tokenize, run the model or control the server without it. Here every path needs
`Authorization: Bearer <key>`, except the ones in OPEN_PATHS.
"""

import hashlib
import json
import os
import secrets

# Read without a key: the health check of a deployment, and the metrics a
# Prometheus server scrapes. Neither runs the model.
OPEN_PATHS = ("/health", "/metrics")


class RequireAPIKey:
    def __init__(self, app):
        self.app = app

    async def __call__(self, scope, receive, send):
        if scope["type"] not in ("http", "websocket") or is_open(scope) or has_key(scope):
            await self.app(scope, receive, send)
            return
        if scope["type"] == "websocket":
            await send({"type": "websocket.close", "code": 1008})
            return
        body = json.dumps({"error": "Unauthorized"}).encode()
        await send({
            "type": "http.response.start",
            "status": 401,
            "headers": [
                (b"content-type", b"application/json"),
                (b"content-length", str(len(body)).encode()),
            ],
        })
        await send({"type": "http.response.body", "body": body})


def is_open(scope):
    if scope["type"] != "http":
        return False
    headers = header_values(scope)
    if scope["method"] == "OPTIONS":
        # A browser sends no key with a CORS preflight. The CORS middleware of
        # vLLM answers one itself, so it reaches no endpoint.
        return b"origin" in headers and b"access-control-request-method" in headers
    root = scope.get("root_path", "").rstrip("/")
    return scope["path"] in OPEN_PATHS or scope["path"] in [root + path for path in OPEN_PATHS]


def has_key(scope):
    scheme, _, given = header_values(scope).get(b"authorization", b"").partition(b" ")
    if scheme.lower() != b"bearer":
        return False
    digest = hashlib.sha256(given).digest()
    found = False
    for key in api_keys(scope):
        found |= secrets.compare_digest(digest, hashlib.sha256(key.encode()).digest())
    return found


def api_keys(scope):
    """The keys vLLM itself accepts: --api-key, or else VLLM_API_KEY."""
    args = getattr(getattr(scope.get("app"), "state", None), "args", None)
    keys = getattr(args, "api_key", None) or [os.environ.get("VLLM_API_KEY")]
    return [key for key in keys if key]


def header_values(scope):
    """The first value of each header, as vLLM reads them."""
    values = {}
    for name, value in scope["headers"]:
        values.setdefault(name.lower(), value)
    return values
