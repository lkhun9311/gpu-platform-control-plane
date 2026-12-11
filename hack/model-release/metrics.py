"""Reads the Prometheus text the gateway serves on :8081/metrics.

Only what the gate needs: sample lines with their labels, and a sum over the samples that match some labels.
A line that is not a comment and does not parse is an error, so a truncated scrape cannot read as a smaller counter.
"""

import math
import re

NAME = re.compile(r"[a-zA-Z_:][a-zA-Z0-9_:]*")
LABEL = re.compile(r'\s*([a-zA-Z_][a-zA-Z0-9_]*)\s*=\s*"((?:[^"\\]|\\.)*)"\s*(,)?')
ESCAPES = {"\\\\": "\\", '\\"': '"', "\\n": "\n"}

PREFIX = "gpuaas_gateway_"
REQUESTS = PREFIX + "requests_total"
FALLBACKS = PREFIX + "backend_fallbacks_total"
UPSTREAM_ERRORS = PREFIX + "upstream_errors_total"


def _unescape(v):
    return re.sub(r'\\[\\"n]', lambda m: ESCAPES[m.group(0)], v)


def parse(text):
    """Returns (name, labels, value) for every sample line; raises ValueError on a line it cannot read."""
    out = []
    for n, raw in enumerate(text.splitlines(), 1):
        line = raw.strip()
        if not line or line.startswith("#"):
            continue
        m = NAME.match(line)
        if not m:
            raise ValueError(f"line {n}: no metric name: {raw!r}")
        name, rest = m.group(0), line[m.end():]
        labels = {}
        if rest.startswith("{"):
            rest = rest[1:]
            while not rest.lstrip().startswith("}"):
                lm = LABEL.match(rest)
                if not lm:
                    raise ValueError(f"line {n}: bad label set: {raw!r}")
                labels[lm.group(1)] = _unescape(lm.group(2))
                rest = rest[lm.end():]
                if lm.group(3) is None and not rest.lstrip().startswith("}"):
                    raise ValueError(f"line {n}: labels not separated by commas: {raw!r}")
            rest = rest.lstrip()[1:]
        fields = rest.split()
        if len(fields) not in (1, 2):
            raise ValueError(f"line {n}: want a value and an optional timestamp: {raw!r}")
        try:
            value = float(fields[0])
        except ValueError as e:
            raise ValueError(f"line {n}: value {fields[0]!r} is not a number") from e
        if math.isnan(value):
            raise ValueError(f"line {n}: value is NaN")
        out.append((name, labels, value))
    return out


def total(samples, name, match):
    """The sum of the samples of name whose labels include match, or None when there is no such sample.

    None and zero differ: a counter vector exports a series only once it has been touched, so an absent series is
    zero only for a counter that may legitimately never have moved, and the caller decides which those are.
    """
    hits = [v for (n, labels, v) in samples if n == name and all(labels.get(k) == want for k, want in match.items())]
    return sum(hits) if hits else None


def is_gateway(samples):
    return any(n.startswith(PREFIX) for (n, _, _) in samples)
