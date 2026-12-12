"""The release gate: promote, roll back, or refuse to decide, from one window of gateway evidence.

decide is a pure function of its arguments and every argument is written into the record, so `release.py recheck`
can recompute a verdict from the record and the files it names.
The rule is docs/superpowers/specs/2026-12-11-model-release-pipeline-design.md, "The gate rule".
A refusal never promotes; the pipeline treats it like a roll-back and removes the canary.
"""

import hashlib
import math

import metrics

SCHEMA = "model-release-record/v1"

DEFAULTS = {
    "minSamplesPerArm": 100,
    "maxErrorRate": 0.01,
    "ttftRatio": 1.25,
    "ttftSlackMs": 50.0,
    "ttftSloMs": 1000.0,
    "maxStalenessS": 300.0,
}

# The refusal codes, in the order the design lists them, so a record's reasons read in the same order.
REFUSALS = ("window-invalid", "stale", "row-outside-window", "metrics-missing", "metrics-not-bracketing",
            "counter-reset", "request-count-mismatch", "fallback-in-window", "diagnostics-missing",
            "status-disagrees", "unattributed", "insufficient-samples", "stable-errors")
ROLLBACKS = ("canary-error-rate", "canary-ttft-regression")


def thresholds_of(overrides=None):
    t = dict(DEFAULTS)
    for k, v in (overrides or {}).items():
        if k not in DEFAULTS:
            raise ValueError(f"unknown threshold {k}")
        t[k] = v
    if not (isinstance(t["minSamplesPerArm"], int) and t["minSamplesPerArm"] >= 1):
        raise ValueError("minSamplesPerArm must be a whole number of at least 1")
    for k in ("maxErrorRate", "ttftRatio", "ttftSlackMs", "ttftSloMs", "maxStalenessS"):
        if not (isinstance(t[k], (int, float)) and math.isfinite(t[k]) and t[k] >= 0):
            raise ValueError(f"{k} must be a finite number of at least 0")
    return t


def nearest_rank(values, q):
    """The q-quantile by nearest rank, so the reported figure is always one of the observed values."""
    if not values:
        return None
    s = sorted(values)
    return s[max(math.ceil(q * len(s)), 1) - 1]


def row_error(row):
    """The reason a row counts as an error, or None; it reads the gateway's entry, not the client's view of time."""
    d = row.get("diag")
    if not isinstance(d, dict):
        return "no-diagnostics"
    if d.get("status") != 200:
        return "status"
    if not row.get("done"):
        return "no-done"
    if d.get("firstContentMs") is None:
        return "no-first-content"
    if d.get("cutShort"):
        return "cut-short"
    return None


def _scrape_summary(scrape, tenant, model):
    """Returns (summary for the record, samples or None, problem or None)."""
    if not isinstance(scrape, dict) or not isinstance(scrape.get("text"), str) or not scrape["text"].strip():
        return {"present": False}, None, "absent or empty"
    if not isinstance(scrape.get("at"), (int, float)):
        return {"present": False}, None, "has no scrape time"
    summary = {"present": True, "at": scrape["at"], "sha256": hashlib.sha256(scrape["text"].encode()).hexdigest()}
    try:
        samples = metrics.parse(scrape["text"])
    except ValueError as e:
        return summary, None, f"does not parse: {e}"
    if not metrics.is_gateway(samples):
        return summary, None, f"holds no {metrics.PREFIX} sample, so it is not the gateway's"
    match = {"tenant": tenant, "model": model}
    summary["requestsTotal"] = metrics.total(samples, metrics.REQUESTS, match)
    summary["fallbacksTotal"] = metrics.total(samples, metrics.FALLBACKS, match)
    summary["upstreamErrorsTotal"] = metrics.total(samples, metrics.UPSTREAM_ERRORS, match)
    return summary, samples, None


def _arm_stats(rows, backend):
    errs = {}
    ttfts = []
    for r in rows:
        e = row_error(r)
        if e:
            errs[e] = errs.get(e, 0) + 1
        elif isinstance(r["diag"].get("firstContentMs"), (int, float)):
            ttfts.append(float(r["diag"]["firstContentMs"]))
    n = len(rows)
    errors = sum(errs.values())
    return {"backend": backend, "rows": n, "errors": errors, "errorCodes": dict(sorted(errs.items())),
            "errorRate": (errors / n) if n else None,
            "ttftP50Ms": nearest_rank(ttfts, 0.50), "ttftP99Ms": nearest_rank(ttfts, 0.99),
            "ttftSamples": len(ttfts)}


def decide(rows, window, before, after, stable_backend, canary_backend, tenant, model, decided_at,
           thresholds=None):
    """Returns the gate's record: verdict, reasons, per-arm statistics, the scrapes' readings and every setting."""
    t = thresholds_of(thresholds)
    reasons = []

    def refuse(code, detail):
        reasons.append({"code": code, "detail": detail})

    start, end = (window or {}).get("start"), (window or {}).get("end")
    window_ok = isinstance(start, (int, float)) and isinstance(end, (int, float)) and end > start
    if not window_ok:
        refuse("window-invalid", f"window {window!r} does not have an end after its start")
    elif end > decided_at:
        refuse("window-invalid", f"the window ends at {end}, after the decision at {decided_at}")
    elif decided_at - end > t["maxStalenessS"]:
        refuse("stale", f"decided {decided_at - end:.1f}s after the window ended, over {t['maxStalenessS']}s")

    if window_ok:
        outside = [r.get("id") for r in rows
                   if not (isinstance(r.get("sent"), (int, float)) and isinstance(r.get("ended"), (int, float))
                           and start <= r["sent"] and r["ended"] <= end)]
        if outside:
            refuse("row-outside-window", f"{len(outside)} rows, first {outside[:3]}")

    b_sum, b_samples, b_problem = _scrape_summary(before, tenant, model)
    a_sum, a_samples, a_problem = _scrape_summary(after, tenant, model)
    for label, problem in (("before", b_problem), ("after", a_problem)):
        if problem:
            refuse("metrics-missing", f"the {label} scrape {problem}")
    delta = {}
    if b_samples is not None and a_samples is not None:
        if window_ok:
            if b_sum["at"] > start:
                refuse("metrics-not-bracketing", f"the before scrape at {b_sum['at']} is after the window opened at {start}")
            if a_sum["at"] < end:
                refuse("metrics-not-bracketing", f"the after scrape at {a_sum['at']} is before the window closed at {end}")
            elif a_sum["at"] - end > t["maxStalenessS"]:
                refuse("metrics-not-bracketing", f"the after scrape is {a_sum['at'] - end:.1f}s past the window")
        if a_sum["requestsTotal"] is None:
            refuse("metrics-missing", f"the after scrape has no {metrics.REQUESTS} for tenant {tenant}, model {model}")
        else:
            # An absent series before the window is a counter that had not been touched yet.
            for key in ("requestsTotal", "fallbacksTotal", "upstreamErrorsTotal"):
                b, a = b_sum[key] or 0.0, a_sum[key] or 0.0
                delta[key] = a - b
                if a < b:
                    refuse("counter-reset", f"{key} went from {b} to {a}, so the gateway restarted in the window")
            if delta["requestsTotal"] >= 0 and delta["requestsTotal"] != len(rows):
                refuse("request-count-mismatch",
                       f"the gateway counted {delta['requestsTotal']:g} requests, the window has {len(rows)} rows")
            if delta["fallbacksTotal"] > 0:
                refuse("fallback-in-window",
                       f"{delta['fallbacksTotal']:g} requests were answered by a backend other than the one routed to")

    arms = {"stable": [], "canary": []}
    by_backend = {stable_backend: "stable", canary_backend: "canary"}
    missing, disagree, unattributed = [], [], []
    for r in rows:
        d = r.get("diag")
        if not isinstance(d, dict):
            missing.append(r.get("id"))
            continue
        if r.get("status") != d.get("status"):
            disagree.append(r.get("id"))
        backend = d.get("backend")
        if stable_backend == canary_backend or backend not in by_backend or r.get("backendHeader") != backend:
            unattributed.append(r.get("id"))
            continue
        arms[by_backend[backend]].append(r)
    if missing:
        refuse("diagnostics-missing", f"{len(missing)} rows, first {missing[:3]}")
    if disagree:
        refuse("status-disagrees", f"{len(disagree)} rows, first {disagree[:3]}")
    if unattributed:
        refuse("unattributed", f"{len(unattributed)} rows, first {unattributed[:3]}")

    stats = {arm: _arm_stats(arms[arm], b) for arm, b in (("stable", stable_backend), ("canary", canary_backend))}
    for arm in ("stable", "canary"):
        if stats[arm]["rows"] < t["minSamplesPerArm"]:
            refuse("insufficient-samples", f"{arm} has {stats[arm]['rows']} rows, the gate needs {t['minSamplesPerArm']}")
    if stats["stable"]["errors"]:
        refuse("stable-errors", f"the stable arm had {stats['stable']['errors']} errors {stats['stable']['errorCodes']}")

    if reasons:
        verdict = "refused"
    else:
        c, s = stats["canary"], stats["stable"]
        if c["errorRate"] > t["maxErrorRate"]:
            reasons.append({"code": "canary-error-rate",
                            "detail": f"{c['errors']}/{c['rows']} = {c['errorRate']:.4f} over {t['maxErrorRate']}"})
        bound = s["ttftP99Ms"] * t["ttftRatio"] + t["ttftSlackMs"]
        # The two predicates are recorded apart, because either alone rolls back and they mean different things:
        # relative says the canary is slower than the stable beside it, absolute only that the canary missed the SLO,
        # which a card both arms share can make true of a candidate no slower than the stable.
        relative = c["ttftP99Ms"] is not None and c["ttftP99Ms"] > bound
        absolute = c["ttftP99Ms"] is not None and c["ttftP99Ms"] > t["ttftSloMs"]
        if relative or absolute:
            reasons.append({"code": "canary-ttft-regression", "relative": relative, "absolute": absolute,
                            "detail": f"canary p99 {c['ttftP99Ms']} ms, stable p99 {s['ttftP99Ms']} ms; "
                                      f"bound {bound:.1f} ms relative, {t['ttftSloMs']} ms absolute"})
        verdict = "rollback" if reasons else "promote"

    return {
        "schema": SCHEMA,
        "verdict": verdict,
        "reasons": reasons,
        "decidedAt": decided_at,
        "window": window,
        "tenant": tenant,
        "model": model,
        "thresholds": t,
        "rowCount": len(rows),
        "arms": stats,
        "metrics": {"before": b_sum, "after": a_sum, "delta": delta},
    }
