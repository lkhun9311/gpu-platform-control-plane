"""
title: Gateway diagnostics
description: Adds a card under each reply showing what the platform gateway did with it: tenant, replica, routing, gateway first content and admission wait.
version: 0.1.0
"""

# An Open WebUI Filter function, installed through Open WebUI's own functions API; Open WebUI itself is not modified.
# A filter cannot set HTTP headers, so the inlet tags the request body with the reply's message id in gpuaas_correlation_id.
# The gateway keeps that value as the request's correlation id, and the outlet reads the gateway's record back by it.
# Every number on the card is the gateway's own record; nothing here measures or estimates.

import json
import urllib.error
import urllib.request

from pydantic import BaseModel, Field

# Plain-English names for the gateway's routing reasons, for readers who do not know the code.
ROUTING_LABELS = {
    "prefix_match": "Prefix affinity: replica already holds this prompt's prefix",
    "prefix_none": "Prefix affinity: new prefix, least busy replica",
    "prefix_escape": "Prefix affinity: holder too busy, least busy replica",
    "least_queue": "Least busy replica",
    "round_robin": "Round robin",
}

CORRELATION_PREFIX = "owui-"


def correlation_id(message_id):
    return CORRELATION_PREFIX + str(message_id) if message_id else ""


def tenant_keys(text):
    """Parses "team-a=key;team-b=key" into a dict; an entry without "=" is ignored."""
    out = {}
    for part in (text or "").split(";"):
        name, sep, key = part.strip().partition("=")
        if sep and name and key:
            out[name] = key
    return out


def fmt_ms(v):
    if v is None:
        return "not reached"
    return f"{v:,.0f} ms" if v >= 10 else f"{v:.1f} ms"


def render_card(entry, output_tokens=None, trace_url=""):
    """The card as Markdown, two label/value pairs per row, in the order a reader scans it."""
    policy = entry.get("routingPolicy") or "default"
    reason = entry.get("routingReason") or ""
    routing = ROUTING_LABELS.get(reason, reason or f"{policy} (no routing policy)")
    replica = (entry.get("backend") or "").rsplit("/", 1)[-1] or "none"
    tokens = f"{output_tokens:,}" if isinstance(output_tokens, int) else "not reported"
    trace_id = entry.get("traceId") or ""
    if trace_id and trace_url:
        trace = f"[View trace]({trace_url.replace('{trace_id}', trace_id)}) `{trace_id[:16]}…`"
    elif trace_id:
        trace = f"`{trace_id}`"
    else:
        trace = "not traced"
    rows = [
        ("Tenant", f"`{entry.get('tenant', '')}`", "Gateway first content", fmt_ms(entry.get("firstContentMs"))),
        ("Replica", f"`{replica}`", "Admission wait", fmt_ms(entry.get("admissionWaitMs"))),
        ("Routing", routing, "Output tokens", tokens),
        ("Trace", trace, "Status", str(entry.get("status", ""))),
    ]
    # Open WebUI renders a table's first row as a styled header, so the header names the two halves of the card.
    # It shows details collapsed whatever the open attribute says, and prints sub tags literally, so neither is used.
    lines = ["", "<details>", "<summary>Gateway diagnostics</summary>", "",
             "| Request | | Timing | |", "|:--|:--|:--|:--|"]
    for r in rows:
        lines.append(f"| {r[0]} | {r[1]} | {r[2]} | {r[3]} |")
    lines += ["", "*Gateway first content is the time from the gateway receiving the request to it sending the first "
              "token on, measured at the gateway, not in your browser.*", "", "</details>"]
    return "\n".join(lines)


class Filter:
    class Valves(BaseModel):
        gateway_url: str = Field(default="", description="The gateway's base URL, the same one the Open WebUI connections use, with or without /v1.")
        # Open WebUI keeps its connection keys out of a function's reach, so the admin gives them here once per tenant.
        tenant_keys: str = Field(default="", description="One entry per connection prefix id: team-a=<key>;team-b=<key>.")
        trace_url_template: str = Field(default="", description="A trace viewer URL with {trace_id}, such as http://localhost:16686/trace/{trace_id}; empty shows the id only.")
        timeout_s: float = Field(default=3.0, description="How long to wait for the gateway's record.")
        attempts: int = Field(default=5, description="The record is written when the request ends, so it is read up to this many times, a quarter second apart.")

    def __init__(self):
        self.valves = self.Valves()

    def inlet(self, body: dict, __metadata__: dict = None) -> dict:
        cid = correlation_id((__metadata__ or {}).get("message_id"))
        if cid:
            body["gpuaas_correlation_id"] = cid
        return body

    def _key(self, model_id):
        """The tenant key for a model, chosen by the connection's prefix id ("team-a.model" uses team-a's key)."""
        return tenant_keys(self.valves.tenant_keys).get(str(model_id).split(".", 1)[0], "")

    def _read(self, base, key, cid):
        import time

        url = base.rstrip("/")
        if url.endswith("/v1"):
            url = url[: -len("/v1")]
        req = urllib.request.Request(f"{url}/v1/gpuaas/requests/{cid}", headers={"Authorization": f"Bearer {key}"})
        for i in range(max(1, self.valves.attempts)):
            try:
                with urllib.request.urlopen(req, timeout=self.valves.timeout_s) as r:
                    return json.loads(r.read())
            except urllib.error.HTTPError as e:
                if e.code != 404:
                    return None
            except (urllib.error.URLError, TimeoutError, ValueError):
                return None
            time.sleep(0.25)
        return None

    def outlet(self, body: dict, __metadata__: dict = None, __model__: dict = None) -> dict:
        cid = correlation_id(body.get("id") or (__metadata__ or {}).get("message_id"))
        messages = body.get("messages") or []
        if not cid or not messages or messages[-1].get("role") != "assistant":
            return body
        base = self.valves.gateway_url
        key = self._key(body.get("model") or (__model__ or {}).get("id", ""))
        if not base or not key:
            return body
        entry = self._read(base, key, cid)
        if not entry:
            return body
        last = messages[-1]
        usage = last.get("usage") or (last.get("info") or {}).get("usage") or {}
        tokens = usage.get("completion_tokens")
        card = render_card(entry, tokens if isinstance(tokens, int) else None, self.valves.trace_url_template)
        if "Gateway diagnostics" not in (last.get("content") or ""):
            last["content"] = (last.get("content") or "") + "\n" + card
            append_to_output(last, card)
        return body


def append_to_output(message, text):
    """Adds text to the message's structured output, which Open WebUI 0.13 renders in place of content when present.

    The kind rehearsal showed the card stored in content and missing from the screen, because the reply also had output.
    """
    output = message.get("output")
    if not isinstance(output, list):
        return
    for item in reversed(output):
        if item.get("type") == "message" and isinstance(item.get("content"), list):
            for part in reversed(item["content"]):
                if part.get("type") == "output_text":
                    part["text"] = (part.get("text") or "") + "\n" + text
                    return
            item["content"].append({"type": "output_text", "text": text})
            return
    output.append({"type": "message", "role": "assistant", "status": "completed", "content": [{"type": "output_text", "text": text}]})
