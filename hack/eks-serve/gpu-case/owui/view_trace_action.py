"""
title: View trace
description: Shows the link to the gateway's trace of this reply.
version: 0.1.0
"""

# An Open WebUI Action function: a button under each reply.
# It reads the same gateway record as the diagnostics filter, by the same correlation id, and shows a link to the trace.

import json
import urllib.error
import urllib.request

from pydantic import BaseModel, Field

CORRELATION_PREFIX = "owui-"


def tenant_keys(text):
    out = {}
    for part in (text or "").split(";"):
        name, sep, key = part.strip().partition("=")
        if sep and name and key:
            out[name] = key
    return out


class Action:
    class Valves(BaseModel):
        gateway_url: str = Field(default="", description="The gateway's base URL, with or without /v1.")
        tenant_keys: str = Field(default="", description="One entry per connection prefix id: team-a=<key>;team-b=<key>.")
        trace_url_template: str = Field(default="", description="A trace viewer URL with {trace_id}.")
        timeout_s: float = Field(default=3.0)

    def __init__(self):
        self.valves = self.Valves()

    async def action(self, body: dict, __event_emitter__=None, __model__: dict = None, __metadata__: dict = None):
        mid = body.get("id") or (__metadata__ or {}).get("message_id")
        model = body.get("model") or (__model__ or {}).get("id", "")
        key = tenant_keys(self.valves.tenant_keys).get(str(model).split(".", 1)[0], "")
        if not mid or __event_emitter__ is None or not key or not self.valves.gateway_url:
            return None
        base = self.valves.gateway_url.rstrip("/")
        if base.endswith("/v1"):
            base = base[: -len("/v1")]
        req = urllib.request.Request(f"{base}/v1/gpuaas/requests/{CORRELATION_PREFIX}{mid}", headers={"Authorization": f"Bearer {key}"})
        try:
            with urllib.request.urlopen(req, timeout=self.valves.timeout_s) as r:
                trace_id = json.loads(r.read()).get("traceId", "")
        except (urllib.error.URLError, TimeoutError, ValueError):
            trace_id = ""
        if not trace_id:
            await __event_emitter__({"type": "notification", "data": {"type": "warning", "content": "The gateway has no trace for this reply."}})
            return None
        if self.valves.trace_url_template:
            text = f"Trace: {self.valves.trace_url_template.replace('{trace_id}', trace_id)}"
        else:
            text = f"Trace id: {trace_id}"
        await __event_emitter__({"type": "notification", "data": {"type": "info", "content": text}})
        return None
