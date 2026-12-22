"""Whether a cell's evidence excludes a second backend attempt, shared by the pool and routing scorers.

A study row names the backend the gateway chose first (X-Routing-Backend is set before proxying), so a request a
later backend handled would be counted against the wrong engine.
gpuaas_gateway_backend_fallbacks_total cannot exclude that on its own: it rises only when the later backend answers
2xx or 3xx, so a second attempt that failed leaves it flat.

Two counters together do, and each is read before and after the replay:
- gpuaas_gateway_upstream_errors_total rises on every failed attempt, and the gateway tries another backend only after
  an attempt failed (tryBackendsObserved), so a cell where it did not move had no second attempt at all.
- vLLM's http_requests_total for the chat handler counts every request that reached the engine, whatever it answered.
  That includes a request whose client went away, measured on the library vLLM mounts for the counter, not on vLLM
  0.27.1 itself: prometheus-fastapi-instrumentator 8.1.1 (vLLM requires 8.0.0 or later) under fastapi 0.168.4 counted
  three complete streams, two cut mid-stream and one whose client left before the headers as six.
  The gateway falls back only from an attempt that provably reached no backend (neverReachedBackend).
  A fallback therefore leaves its first-choice engine one request short of the rows routed to it.
  Only another request reaching that engine without being routed to it can hide the shortfall: a second fallback,
  which costs a second failed attempt, or a row whose response never arrived and so names no backend.
"""
import re

CHAT = "/v1/chat/completions"
ENGINE_REQUESTS = "http_requests_total"
UPSTREAM_ERRORS = "gpuaas_gateway_upstream_errors_total"
LINE = re.compile(r'^([A-Za-z_:][A-Za-z0-9_:]*)(\{[^}]*\})?\s+(\S+)')


def _series(path: str, name: str) -> list[tuple[str, float]]:
    with open(path) as handle:
        text = handle.read()
    out = []
    for line in text.splitlines():
        m = LINE.match(line)
        if m and m.group(1) == name:
            out.append((m.group(2) or "", float(m.group(3))))
    return out


def engine_requests(path: str) -> float:
    """The engine's chat requests in every status class; a file with no such series was not read from the engine."""
    rows = [v for labels, v in _series(path, ENGINE_REQUESTS) if f'handler="{CHAT}"' in labels]
    if not rows:
        raise ValueError(f"{path} has no {ENGINE_REQUESTS} series for {CHAT}")
    return sum(rows)


def upstream_errors(path: str) -> float:
    """The gateway's failed attempts; the series appears only at a first failure, so an absent one is zero, but a file
    with no gateway series at all was not read from the gateway and is refused."""
    with open(path) as handle:
        if not any(line.startswith("gpuaas_gateway_") for line in handle):
            raise ValueError(f"{path} has no gpuaas_gateway_ series")
    return sum(v for _, v in _series(path, UPSTREAM_ERRORS))


def why_not_single_attempt(rows: list[dict], engines: dict[str, tuple[str, str]], gateway: tuple[str, str],
                           one_candidate: bool = False) -> str | None:
    """None when the counters exclude every second attempt, else the reason they do not.

    engines maps each backend, as rows name it, to its engine's (before, after) metrics files; gateway is the gateway's.
    A file that cannot be read, or lacks its series, is a reason too.
    one_candidate says every row's tenant could reach only the backend it names, so no second attempt was possible.
    """
    try:
        failed = upstream_errors(gateway[1]) - upstream_errors(gateway[0])
        reached = {b: engine_requests(a) - engine_requests(p) for b, (p, a) in engines.items()}
    except (OSError, ValueError) as exc:
        return f"the attempt counters cannot be read: {exc}"
    routed = {b: sum(1 for r in rows if r.get("routedBackend") == b) for b in engines}
    unnamed = sum(1 for r in rows if not r.get("routedBackend"))
    counts = ", ".join(f"{b} reached by {reached[b]:g} for {routed[b]} routed" for b in sorted(engines))
    # A fallback leaves its first choice short, and so does a first attempt that reached no engine and was not retried.
    # Either way some routed row was not served where it says, so the cell is refused without telling the two apart.
    short = sorted(b for b in engines if reached[b] < routed[b])
    if one_candidate:
        # With one candidate the shortfall can only be attempts that reached no engine, and each is a row that failed.
        # Those rows are scored as not served, so only a shortfall larger than the failed rows routed there is refused.
        unanswered = {b: sum(1 for r in rows if r.get("routedBackend") == b and r.get("httpStatus") != 200)
                      for b in engines}
        short = [b for b in short if routed[b] - reached[b] > unanswered[b]]
    if short:
        return f"{', '.join(short)} saw fewer requests than were routed to it ({counts}), so one went elsewhere or nowhere"
    # A row with no backend reached at most one engine, so more extra requests than such rows came from elsewhere.
    extra = sum(max(reached[b] - routed[b], 0) for b in engines)
    if extra > unnamed:
        return f"the engines saw {extra:g} requests beyond the routed rows and only {unnamed} rows name no backend ({counts})"
    # The gateway tries another backend only after an attempt failed, so no failed attempt means no second one.
    if failed == 0 or one_candidate:
        return None
    # A fallback the engine counts balance needs a compensating request that no row routed to its first choice.
    # With one failed attempt there is no second fallback to be that request, and with no unnamed row nothing else is.
    if failed == 1 and unnamed == 0 and extra == 0:
        return None
    return (f"{failed:g} failed attempt(s) with {unnamed} rows naming no backend, so a second attempt the engine counts "
            f"would balance cannot be excluded ({counts})")
