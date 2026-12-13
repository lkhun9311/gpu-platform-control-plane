"""The reliability verdict of the HoldCap reproduction across its independent sessions.

    python3 hack/eks-serve/holdcap-study/reliability.py <session directory> ...

Each session is one fresh g5.xlarge Spot instance running the six registered cells
(docs/superpowers/specs/2026-12-13-holdcap-reproduce-registration.md, "Reliability across sessions").
Requests inside one session share one card, one queue and one day, so they are not independent replications; the
session is the unit here, and every session launched under the registration must be passed, the failed ones included,
so none can be left out after the fact.

Exit 0 only on "reliable".
"""

from __future__ import annotations

import math
import os
import statistics
import sys
from statistics import NormalDist

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import score  # noqa: E402
import score_reproduce  # noqa: E402
from score import Unscorable  # noqa: E402

# Registered before any session: thirty-five sessions, at least thirty of them complete for a verdict.
SESSIONS_REGISTERED = 35
COMPLETE_MIN = 30
# Each of the two one-sided normal tolerance bounds, on the worst-block p99 and on the worst-block ratio, takes half the
# tail and half the risk: 99.5% coverage at 97.5% confidence each, so by the union bound at least 99% of sessions are
# under both lines with at least 95% confidence; two bounds at 99% and 95% each would establish only 98% jointly.
COVERAGE = 0.995
CONFIDENCE = 0.975


def chi2_pdf(u: float, nu: int) -> float:
    if u <= 0:
        return 0.0
    return math.exp((nu / 2 - 1) * math.log(u) - u / 2 - (nu / 2) * math.log(2) - math.lgamma(nu / 2))


def noncentral_t_cdf(t: float, nu: int, delta: float) -> float:
    """P(T <= t) for a noncentral t with nu degrees of freedom and noncentrality delta, by integrating over chi-square.

    T = (Z + delta) / sqrt(V / nu), so P(T <= t) = E[Phi(t sqrt(V / nu) - delta)] over V ~ chi-square(nu).
    """
    phi = NormalDist().cdf
    hi = nu + 40 * math.sqrt(2 * nu) + 40
    steps = 4000
    h = hi / steps
    total = 0.0
    for i in range(steps + 1):
        u = i * h
        w = 1 if i in (0, steps) else (4 if i % 2 else 2)
        total += w * phi(t * math.sqrt(u / nu) - delta) * chi2_pdf(u, nu)
    return total * h / 3


def tolerance_factor(n: int, coverage: float = COVERAGE, confidence: float = CONFIDENCE) -> float:
    """The exact one-sided normal tolerance factor k: mean + k * sd bounds `coverage` of the population.

    k is the `confidence` quantile of a noncentral t with n - 1 degrees of freedom and noncentrality z_coverage sqrt(n),
    divided by sqrt(n); the quantile is found by bisection on the integrated distribution.
    """
    if n < 2:
        raise ValueError("a tolerance bound needs at least two sessions")
    delta = NormalDist().inv_cdf(coverage) * math.sqrt(n)
    lo, hi = delta, delta * 4 + 20
    for _ in range(80):
        mid = (lo + hi) / 2
        if noncentral_t_cdf(mid, n - 1, delta) < confidence:
            lo = mid
        else:
            hi = mid
    return (lo + hi) / 2 / math.sqrt(n)


def binomial_upper(failures: int, n: int, confidence: float = 0.95) -> float:
    """The one-sided Clopper-Pearson upper bound on a failure probability after `failures` of `n`."""
    if failures >= n:
        return 1.0
    lo, hi = failures / n, 1.0
    for _ in range(80):
        p = (lo + hi) / 2
        tail = sum(math.comb(n, i) * p ** i * (1 - p) ** (n - i) for i in range(failures + 1))
        if tail > 1 - confidence:
            lo = p
        else:
            hi = p
    return (lo + hi) / 2


def session_figures(session: str, traces: str) -> dict:
    """One session's verdict, and its worst block's HoldCap premium p99 and HoldCap / Off ratio when all blocks are valid."""
    run = os.path.join(session, "holdcap-study")
    run = run if os.path.isdir(run) else session
    verdict, lines = score_reproduce.score_run(run, traces)
    out = {"session": os.path.basename(os.path.normpath(session)), "verdict": verdict, "p99": None, "ratio": None,
           "cards": cards(run), "instance": None}
    try:
        identity = read_identity(run)
    except Unscorable:
        return out
    if not isinstance(identity, dict):
        return out
    out["instance"] = identity.get("node") or None
    p99s, ratios = [], []
    for seed in score_reproduce.SEEDS:
        try:
            hc = score_reproduce.cell(run, seed, "HoldCap", traces)
            off = score_reproduce.cell(run, seed, "Off", traces)
            if hc.validity(identity) or off.validity(identity):
                return out
            hc_p99, _ = score_reproduce.premium(hc)
            off_p99, _ = score_reproduce.premium(off)
        except (Unscorable, KeyError, OSError):
            return out
        p99s.append(hc_p99)
        ratios.append(hc_p99 / off_p99 if off_p99 > 0 else math.inf)
    if all(math.isfinite(x) for x in p99s + ratios):
        out["p99"], out["ratio"] = max(p99s), max(ratios)
    return out


def cards(run: str) -> list[str]:
    """The card UUIDs the session's cells recorded from the engine container, each once."""
    out = set()
    cells = os.path.join(run, "cells")
    for name in os.listdir(cells) if os.path.isdir(cells) else []:
        try:
            with open(os.path.join(cells, name, "gpu.txt")) as f:
                first = f.readline().split(",")[0].strip()
        except OSError:
            continue
        if first:
            out.add(first)
    return sorted(out)


def read_identity(run: str) -> dict:
    return score.read_json(os.path.join(run, "identity-start.json"))


def judge(figures: list[dict]) -> tuple[str, list[str]]:
    """("reliable" | "not reliable" | "inconclusive", lines) over every session launched under the registration."""
    lines = []
    complete = [f for f in figures if f["p99"] is not None and f["verdict"] in ("reproduced", "not reproduced")]
    refuted = [f for f in figures if f["verdict"] == "not reproduced"]
    for f in figures:
        lines.append(f"session {f['session']}: {f['verdict']}"
                     + (f", worst block HoldCap p99 {f['p99']:.1f} ms, worst HoldCap / Off {f['ratio']:.3f}"
                        if f["p99"] is not None else ", not complete"))
    # The instance is the unit of replication, so two sessions that name one instance, or one run passed twice, are
    # one observation and the set cannot be read.
    instances = [f.get("instance") for f in figures if f.get("instance")]
    if len(set(instances)) != len(instances):
        return "inconclusive", lines + ["two sessions name the same instance; each session must be its own instance"]
    n, launched = len(complete), len(figures)
    lines.append(f"sessions: {launched} launched of {SESSIONS_REGISTERED} registered, {n} complete")
    # The distribution-free reading counts every launched session that did not reproduce, incomplete ones included.
    failed_any = launched - sum(f["verdict"] == "reproduced" for f in figures)
    lines.append(f"per-session failure probability, every launched session counted, an incomplete one as a failure: "
                 f"{failed_any} of {launched}, 95% upper bound {binomial_upper(failed_any, launched):.3f}"
                 if launched else "per-session failure probability: no session")
    # Spot may hand one physical card to two sessions, so the count of different cards is said beside the verdict.
    lines.append(f"distinct card UUIDs across the sessions: {len({c for f in figures for c in f.get('cards') or []})}")
    if launched != SESSIONS_REGISTERED:
        lines.append(f"inconclusive: {SESSIONS_REGISTERED} sessions are registered and {launched} were given")
        return ("not reliable" if refuted else "inconclusive"), lines
    if refuted:
        return "not reliable", lines + [f"{len(refuted)} session(s) did not reproduce"]
    if n < COMPLETE_MIN:
        return "inconclusive", lines + [f"{n} complete sessions, fewer than the registered {COMPLETE_MIN}"]
    k = tolerance_factor(n)
    ok = True
    for key, line, unit, fmt in (("p99", score_reproduce.TOLERANCE_MS, " ms", ".1f"),
                                 ("ratio", score_reproduce.RELATIVE_MAX, "", ".3f")):
        values = [f[key] for f in complete]
        mean, sd = statistics.mean(values), statistics.stdev(values)
        bound = mean + k * sd
        held = bound <= line
        ok = ok and held
        lines.append(f"{'ok ' if held else 'BAD'} worst-block {key} tolerance bound (97.5% confidence, 99.5% of sessions): "
                     f"mean {mean:{fmt}}{unit} + {k:.3f} x sd {sd:{fmt}}{unit} = {bound:{fmt}}{unit} "
                     f"against {line}{unit}")
    return ("reliable" if ok else "not reliable"), lines


def resolve_runs(paths: list[str]) -> list[str]:
    """The study directory of each path given, refusing any given twice, as itself or as its session directory."""
    seen, out = set(), []
    for p in paths:
        run = os.path.join(p, "holdcap-study")
        canonical_run = os.path.realpath(run if os.path.isdir(run) else p)
        if canonical_run in seen:
            raise SystemExit(f"reliability.py: {p} is a run already given; each session counts once")
        seen.add(canonical_run)
        out.append(p)
    return out


def main(argv: list[str]) -> int:
    if len(argv) < 2:
        print(__doc__)
        return 2
    figures = [session_figures(s, score.DEFAULT_TRACES) for s in resolve_runs(argv[1:])]
    verdict, lines = judge(figures)
    print(f"verdict: {verdict}")
    for line in lines:
        print(f"  {line}")
    return 0 if verdict == "reliable" else 1


if __name__ == "__main__":
    sys.exit(main(sys.argv))
