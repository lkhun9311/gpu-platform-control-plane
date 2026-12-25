"""Scores the hold-cap product transfer study against its registration.

The registration is docs/superpowers/specs/2026-10-15-holdcap-on-the-product-path-design.md; every constant and rule
here is copied from it, and a rule it does not state is not applied.

    python3 hack/eks-serve/holdcap-study/score.py <run dir> [--traces <dir>]

Exits 0 only on "observed on these traces"; 1 on "not met" or "inconclusive"; 2 on a usage error.
"""

from __future__ import annotations

import gzip
import hashlib
import json
import math
import os
import re
import sys

STUDY = "holdcap-product-transfer-2026-10-15"
# The registered runs of this one registration, in order. A run directory names its own in study-id.txt; the first
# run predates that file and is read as STUDY. Rules are identical across them but for the rows' stamp and, in the
# bound-Off run, the priority Off is expected to carry.
BOUND_OFF = "holdcap-product-transfer-bound-off-2026-10-21"
# The repeat runs run 3's registration three times in one session; each repetition is a run directory of its own.
REPEAT = "holdcap-product-repeat-2026-12-06"
# The split repeat runs one repetition per session, each session under its own ID and scored as a run of its own.
# Session 4 replaces session 3 under the plan's "Amendment, 2026-12-09"; all four are reported.
SPLIT = tuple(f"holdcap-product-split-2026-12-07-r{k}" for k in (1, 2, 3, 4))
STUDIES = (STUDY, "holdcap-product-transfer-r2-2026-10-15", BOUND_OFF, REPEAT) + SPLIT
SEEDS = (851, 852, 853)
ARMS = ("Off", "HoldCap")
PREMIUM, CONTENDER = "premium-1", "standard-noisy"
OUTPUT_TOKENS = {PREMIUM: 64, CONTENDER: 16}
TIMEOUT_NS = 30_000_000_000
SENDER_POOL = 600
MODEL = "Qwen/Qwen2.5-3B-Instruct"
# The namespace both study tenants' policies target (tenants.yaml).
SERVE_NS = "serve-a"
SAMPLE_GAP_NS = 15_000_000_000
DISPATCH_MAX_NS = 50_000_000
DISPATCH_L_NS = 13_000_000
PREMIUM_OVER_L_MAX = 0.001
PREMIUM_LOSS_MAX = 0.005
OFF_COMPLETION_MIN = 0.95
TTFT_RATIO_MAX = 0.85
COMPLETION_MIN = 0.95
P50_RATIO_MAX = 1.5
P95_MAX_MS = 25_000
GAP_RATIO_MAX = 1.25
CAP_ARG = "'long_prefill_token_threshold': 384"
# The threshold read as a number, because a substring match took 3840 for the registered 384.
CAP_VALUE = re.compile(r"'long_prefill_token_threshold':\s*(\d+)")
BACKEND_MODE = {"Off": "gateway", "HoldCap": "hold-cap"}
# The gateway's X-Admission-Reason on an answered row, which is the only per-request witness that the arm's rule ran.
# Under the bound Off the engine priorities match HoldCap's, so without it a contender that skipped the hold looks treated.
ADMISSION_REASONS = {"Off": {PREMIUM: {"admission_off"}, CONTENDER: {"admission_off"}},
                     "HoldCap": {PREMIUM: {"premium_unreserved"},
                                 CONTENDER: {"serial_prefill_free", "serial_prefill_waited"}}}
PRIORITY = {"Off": {PREMIUM: "", CONTENDER: ""}, "HoldCap": {PREMIUM: "0", CONTENDER: "1"}}
# After #365 the gateway binds the tier on a rendered engine in Off too, so the bound-Off run's Off carries the same
# priorities as HoldCap; the first two runs measured the Off that bound nothing.
BOUND = {"Off": {PREMIUM: "0", CONTENDER: "1"}, "HoldCap": {PREMIUM: "0", CONTENDER: "1"}}
# The GPU-hours-saved study (score_saved.py) builds its cells with this class on the same bound product, so its rows
# carry the same priorities; it is not one of this registration's runs and is not in STUDIES.
SAVED = "gpu-hours-saved-2026-12-12"
# The capacity study (score_capacity.py) builds its HoldCap and Off cells with this class on the same bound product too.
CAPACITY = "holdcap-capacity-2026-12-12"
# The reproduction study (score_reproduce.py) runs the capacity study's two shared arms at 1x on the same bound product.
REPRODUCE = "holdcap-reproduce-2026-12-13"
PRIORITY_BY_STUDY = {BOUND_OFF: BOUND, REPEAT: BOUND, SAVED: BOUND, CAPACITY: BOUND, REPRODUCE: BOUND,
                     **{s: BOUND for s in SPLIT}}


def expected_priority(study: str, arm: str, tenant: str) -> str:
    return PRIORITY_BY_STUDY.get(study, PRIORITY)[arm][tenant]
PREEMPTIONS = "vllm:num_preemptions_total"
ENGINE_SERIES = (PREEMPTIONS, "vllm:num_requests_running", "vllm:num_requests_waiting")
GATEWAY_SERIES = ("gpuaas_gateway_admission_mode_active", "gpuaas_gateway_backend_admission_mode")
DEFAULT_TRACES = os.path.join(os.path.dirname(os.path.abspath(__file__)), "diagnostic")


class Unscorable(Exception):
    """Evidence that is missing, malformed or does not correspond to the trace; it makes the block inconclusive."""


def registered_order(seed: int) -> list[str]:
    """The block's arm order, sha256("<seed>/<arm>") ascending, as the registration fixes it."""
    return sorted(ARMS, key=lambda a: hashlib.sha256(f"{seed}/{a}".encode()).hexdigest())


def cell_name(seed: int, arm: str) -> str:
    return f"{seed}-{arm}"


def nearest_rank(values: list[float], q: float) -> float:
    if not values:
        raise Unscorable("a quantile of nothing")
    ordered = sorted(values)
    return ordered[max(0, math.ceil(q * len(ordered)) - 1)]


def read_json(path: str):
    try:
        with open(path) as handle:
            return json.load(handle)
    except (OSError, ValueError) as exc:
        raise Unscorable(f"{os.path.basename(path)}: {exc}") from exc


def read_text(path: str) -> str:
    try:
        with open(path) as handle:
            return handle.read().strip()
    except OSError as exc:
        raise Unscorable(f"{os.path.basename(path)}: {exc}") from exc


def read_jsonl(path: str) -> list[dict]:
    """A JSONL file, or its .gz beside it when only that exists: the committed evidence keeps raw rows compressed."""
    try:
        if not os.path.exists(path) and os.path.exists(path + ".gz"):
            with gzip.open(path + ".gz", "rt") as handle:
                lines = handle.read().splitlines()
        else:
            with open(path) as handle:
                lines = handle.read().splitlines()
    except OSError as exc:
        raise Unscorable(f"{os.path.basename(path)}: {exc}") from exc
    rows = []
    for n, line in enumerate(lines, 1):
        try:
            rows.append(json.loads(line))
        except ValueError as exc:
            raise Unscorable(f"{os.path.basename(path)} line {n} does not parse") from exc
    return rows


PROM_LINE = re.compile(r"^([a-zA-Z_:][a-zA-Z0-9_:]*)(\{[^}]*\})?\s+(\S+)")


def read_prom(path: str, required: tuple[str, ...]) -> dict[str, list[tuple[str, float]]]:
    """Series name to its (labels, value) pairs; every required series must be present."""
    out: dict[str, list[tuple[str, float]]] = {}
    try:
        with open(path) as handle:
            for line in handle:
                if line.startswith("#") or not line.strip():
                    continue
                m = PROM_LINE.match(line)
                try:
                    value = float(m.group(3)) if m else None
                except ValueError:
                    value = None
                if value is None:
                    raise Unscorable(f"{os.path.basename(path)}: unparsable line {line.strip()[:80]!r}")
                out.setdefault(m.group(1), []).append((m.group(2) or "", value))
    except OSError as exc:
        raise Unscorable(f"{os.path.basename(path)}: {exc}") from exc
    missing = [s for s in required if s not in out]
    if missing:
        raise Unscorable(f"{os.path.basename(path)} lacks {missing}")
    return out


def scheduled(row: dict) -> int:
    return row.get("replayOriginUnixNanos", 0) + row["scheduledOffsetMs"] * 1_000_000


def succeeded(row: dict) -> bool:
    """HTTP 200, no error, [DONE], output exactly at its limit, and one gap fewer than its tokens."""
    want = OUTPUT_TOKENS.get(row.get("tenant"))
    gaps = row.get("contentGapsMicros")
    return (
        row.get("httpStatus") == 200
        and not row.get("errorKind")
        and not row.get("streamError")
        and row.get("streamTerminated") is True
        and row.get("outputTokens") == want
        and bool(row.get("firstTokenUnixNanos"))
        and gaps is not None
        and len(gaps) == want - 1
    )


def refused(row: dict) -> bool:
    """A response the gateway or engine sent as a refusal: any HTTP status of 400 or above."""
    return (row.get("httpStatus") or 0) >= 400


def keys_identity() -> tuple[str, ...]:
    """The sample fields that name the engine and gateway Pods a cell was measured on."""
    return ("engineUID", "engineRestarts", "gatewayUID", "gatewayRestarts")


class Cell:
    """One cell's evidence, checked for completeness on construction."""

    def __init__(self, run: str, seed: int, arm: str, trace_dir: str, study: str = STUDY,
                 name: str | None = None, trace_file: str | None = None,
                 tolerated_refusals: dict[str, frozenset[str]] | None = None, monotonic: bool = False):
        # arm is the engine's admission mode, which every validity check reads; name and trace_file let another
        # study's cell run in a mode under a name of its own and replay a trace other than the block's full one.
        # tolerated_refusals names, per tenant, the refusal reasons a study registers as its treatment's own outcome
        # rather than as a sign the arm did not run; none is tolerated unless a study names it.
        self.seed, self.arm, self.study = seed, arm, study
        self.tolerated_refusals = tolerated_refusals or {}
        # monotonic reads each dispatch lag from the replay's monotonic clock, which a wall-clock step cannot move;
        # the studies registered before that clock existed keep the wall-clock reading they were scored with.
        self.monotonic = monotonic
        self.name = name or cell_name(seed, arm)
        self.dir = os.path.join(run, "cells", self.name)
        if not os.path.isdir(self.dir):
            raise Unscorable(f"cell {self.name} is missing")
        trace_path = os.path.join(trace_dir, trace_file or f"trace-off-{seed - 850}.jsonl")
        with open(trace_path, "rb") as handle:
            self.trace_sum = hashlib.sha256(handle.read()).hexdigest()
        self.trace = read_jsonl(trace_path)
        self.meta = read_json(os.path.join(self.dir, "cell.json"))
        self.rows = read_jsonl(os.path.join(self.dir, "raw.jsonl"))
        self.sender = read_json(os.path.join(self.dir, "raw.jsonl.sender.json"))
        self.samples = read_jsonl(os.path.join(self.dir, "samples.jsonl"))
        # One malformed sample voids this cell and must not stop the other cells from being scored.
        if not all(isinstance(x, dict) and isinstance(x.get("t"), (int, float)) for x in self.samples):
            raise Unscorable(f"cell {self.name}: a sample has no time")
        self.engine_before = read_prom(os.path.join(self.dir, "metrics-engine-before.prom"), ENGINE_SERIES)
        self.engine_after = read_prom(os.path.join(self.dir, "metrics-engine-after.prom"), ENGINE_SERIES)
        self.gateway_reads = [read_prom(os.path.join(self.dir, f"metrics-gateway-{side}.prom"), GATEWAY_SERIES)
                              for side in ("before", "after")]
        self.identity = read_json(os.path.join(self.dir, "identity-after.json"))
        self.manifest = read_json(os.path.join(self.dir, "manifest.json"))
        self.harness = read_text(os.path.join(run, "benchharness.sha256"))
        self._check_sums()
        self._complete()

    def _check_sums(self) -> None:
        """Every file the runner hashed still matches, so the rows scored are the rows the run copied off the collector."""
        try:
            with open(os.path.join(self.dir, "SHA256SUMS")) as handle:
                listed = [line.split(None, 1) for line in handle.read().splitlines() if line.strip()]
        except OSError as exc:
            raise Unscorable(f"cell {self.name}: SHA256SUMS: {exc}") from exc
        # A truncated line is evidence that cannot be checked, which makes the cell unscorable rather than the scorer crash.
        for n, entry in enumerate(listed, 1):
            if len(entry) != 2 or not re.fullmatch(r"[0-9a-f]{64}", entry[0]):
                raise Unscorable(f"cell {self.name}: SHA256SUMS line {n} is not a sum and a file name")
        names = {name.strip() for _, name in listed}
        if not {"raw.jsonl", "raw.jsonl.sender.json", "samples.jsonl", "cell.json"} <= names:
            raise Unscorable(f"cell {self.name}: SHA256SUMS does not list the cell's rows, sender, samples and record")
        for want, name in listed:
            name = name.strip()
            path = os.path.join(self.dir, name)
            try:
                # The committed evidence keeps raw rows gzipped, and the sum is of the uncompressed rows.
                if not os.path.exists(path) and os.path.exists(path + ".gz"):
                    with gzip.open(path + ".gz", "rb") as handle:
                        got = hashlib.sha256(handle.read()).hexdigest()
                else:
                    with open(path, "rb") as handle:
                        got = hashlib.sha256(handle.read()).hexdigest()
            except OSError as exc:
                raise Unscorable(f"cell {self.name}: SHA256SUMS lists {name}: {exc}") from exc
            if got != want:
                raise Unscorable(f"cell {self.name}: {name} does not match its SHA256SUMS entry")

    def _complete(self) -> None:
        if self.meta.get("cell") != self.name or self.meta.get("outcome") != "complete":
            raise Unscorable(f"cell {self.name}: outcome {self.meta.get('outcome')!r}")
        # One row per trace request, matched by index, tenant and scheduled offset: nothing missing, doubled or extra.
        if len(self.rows) != len(self.trace):
            raise Unscorable(f"cell {self.name}: {len(self.rows)} rows for {len(self.trace)} trace requests")
        by_index = {}
        for row in self.rows:
            if row.get("index") in by_index:
                raise Unscorable(f"cell {self.name}: row index {row.get('index')} appears twice")
            by_index[row.get("index")] = row
        for t in self.trace:
            row = by_index.get(t["index"])
            if row is None or row.get("tenant") != t["tenant"] or row.get("scheduledOffsetMs") != t["offsetMs"]:
                raise Unscorable(f"cell {self.name}: trace request {t['index']} has no matching row")
        for row in self.rows:
            stamp = (row.get("study"), row.get("arm"), row.get("traceChecksum"))
            if stamp != (self.study, self.arm, self.trace_sum):
                raise Unscorable(f"cell {self.name}: row {row.get('index')} is stamped {stamp}")
            if row.get("priority") is not None:
                raise Unscorable(f"cell {self.name}: row {row.get('index')} sent a client priority")
            # The return time bounds the window the samples must cover.
            # Without it the window ended at 0, before it began, and an empty samples file passed coverage (#783).
            if not row.get("replayOriginUnixNanos") or not row.get("sendUnixNanos") or not row.get("returnedUnixNanos"):
                raise Unscorable(f"cell {self.name}: row {row.get('index')} lacks its replay timing")
        s = self.sender
        # The sender must also be the harness the run built, aimed at the gateway the manifest names, with the model
        # and connection handling the study registers; a copied stamp alone does not show that.
        if (s.get("study"), s.get("arm"), s.get("connMode"), s.get("maxIdleConnsPerHost"), s.get("timeoutMs"),
                s.get("drainForReuse"), s.get("model"), s.get("target"), s.get("binarySha256")) != (
                self.study, self.arm, "pooled", SENDER_POOL, TIMEOUT_NS // 1_000_000,
                True, MODEL, self.manifest.get("gatewayURL"), self.harness) or s.get("priorities") or not self.harness:
            raise Unscorable(f"cell {self.name}: sender configuration {s}")
        # Samples must cover the replay with no gap over 15 s, counting the replay's own start and end as edges.
        start = min(r["replayOriginUnixNanos"] for r in self.rows)
        end = max(r["returnedUnixNanos"] for r in self.rows)
        times = sorted(x["t"] for x in self.samples if start <= x["t"] <= end)
        edges = [start] + times + [end]
        worst = max(b - a for a, b in zip(edges, edges[1:]))
        if worst > SAMPLE_GAP_NS:
            raise Unscorable(f"cell {self.name}: a {worst / 1e9:.1f} s gap between samples during the replay")
        self.window = (start, end)

    def drained(self) -> bool:
        """Whether the after read found nothing running or waiting, as the registration's drain requires."""
        return sum(v for s in ENGINE_SERIES[1:] for _, v in self.engine_after[s]) == 0

    def preemptions(self) -> float:
        """The preemptions across the cell; Unscorable when the reads cannot establish that number."""
        def total(prom):
            return sum(v for _, v in prom[PREEMPTIONS])
        delta = total(self.engine_after) - total(self.engine_before)
        # A counter only falls when it is reset, so the cell's own count is unknown, not a negative number of harms.
        if delta < 0:
            raise Unscorable(f"cell {self.name}: the preemption counter fell by {-delta:.0f} across the cell")
        # A preemption already counted is a harm whenever it was read.
        # A zero read before the drain is not evidence of none, because requests still running can be preempted after.
        if delta == 0 and not self.drained():
            raise Unscorable(f"cell {self.name}: the engine was not drained when its preemptions were read after the replay")
        return delta

    def dispatch_lag(self, row: dict) -> int:
        """How long after its scheduled instant the replay dispatched the row, in nanoseconds."""
        if not self.monotonic:
            return row["sendUnixNanos"] - scheduled(row)
        c = row.get("clock")
        ok = isinstance(c, dict) and c.get("originUnixNanos") == row.get("replayOriginUnixNanos")
        if not ok or c.get("intendedNanos") != row["scheduledOffsetMs"] * 1_000_000 or not isinstance(c.get("sendNanos"), int):
            raise Unscorable(f"cell {self.name}: row {row.get('index')} has no monotonic dispatch time")
        return c["sendNanos"] - c["intendedNanos"]

    def validity(self, identity_start: dict) -> list[str]:
        problems = []
        start, end = self.window
        during = [x for x in self.samples if start <= x["t"] <= end]
        first = during[0] if during else None
        # Every check below reads these samples, so none of them must not read as nothing wrong.
        if not during:
            problems.append("no sample falls inside the replay")
        for x in during:
            if x.get("statusMode") != self.arm or x.get("backendMode") != BACKEND_MODE[self.arm] or x.get("processMode") != "off":
                problems.append(f"a sample shows status {x.get('statusMode')!r}, backend {x.get('backendMode')!r}, process {x.get('processMode')!r}")
                break
            # A status written for an earlier generation reports the mode before the change, not the one in force.
            if x.get("statusObservedGeneration") != x.get("generation") or x.get("generation") in (None, "-"):
                problems.append(f"a sample's status is for generation {x.get('statusObservedGeneration')!r} of {x.get('generation')!r}")
                break
            keys = keys_identity()
            if first and any(x.get(k) != first.get(k) for k in keys):
                problems.append("the engine or gateway Pod changed during the replay")
                break
        if first and first.get("engineUID") != self.meta.get("enginePodUID"):
            problems.append("the sampled engine is not the cell's")
        # A field the sampler could never read is "-" in every sample, which equals itself, so the change check above
        # cannot see it; an unreadable field is no evidence that the Pod held, so it voids the cell.
        unreadable = [k for k in keys_identity() if any(x.get(k) in (None, "", "-") for x in during)]
        if unreadable:
            problems.append(f"samples during the replay leave {', '.join(unreadable)} unreadable")
        # The sampled gateway must be the one the run froze at its start, restarts included, or a constant wrong answer
        # (another Pod, a stale list) would pass as an unchanged gateway.
        gateway = ((identity_start or {}).get("pods") or {}).get("gateway") if isinstance(identity_start, dict) else None
        if gateway and any(x.get("gatewayUID") != gateway.get("uid")
                           or str(x.get("gatewayRestarts")) != str(gateway.get("restarts")) for x in during
                           if x.get("gatewayUID") not in (None, "", "-")):
            problems.append("a sample's gateway Pod or restart count is not the frozen gateway's")
        # HoldCap must run exactly the registered cap and Off none at all, since any cap changes Off's prefill.
        caps = CAP_VALUE.findall(self.meta.get("engineNonDefaultArgs") or "")
        if caps != (["384"] if self.arm == "HoldCap" else []):
            problems.append(f"the cap is {caps or 'absent'} in the engine's non-default args")
        # Every row the gateway answered, failures included, as the registration says; a row with no status was never answered.
        # A refusal the study registers as its treatment's own was decided before any priority was bound, so it carries
        # neither the priority nor an admission reason of an admitted row, and is judged as not served instead.
        answered = [row for row in self.rows if (row.get("httpStatus") or 0) > 0 and not self.tolerated(row)]
        for row in answered:
            if row.get("enginePriority", "") != expected_priority(self.study, self.arm, row["tenant"]):
                problems.append(f"row {row['index']} carries engine priority {row.get('enginePriority', '')!r}")
                break
        for row in answered:
            if row.get("admissionReason") not in ADMISSION_REASONS[self.arm][row["tenant"]]:
                problems.append(f"row {row['index']} carries admission reason {row.get('admissionReason')!r}")
                break
        # The registration drains every cell, Off too, before its after metrics are read.
        if not self.drained():
            problems.append("the engine was not drained when the after metrics were read")
        lags = [(row["tenant"], self.dispatch_lag(row)) for row in self.rows]
        if any(lag > DISPATCH_MAX_NS for _, lag in lags):
            problems.append("a request was dispatched more than 50 ms late")
        premium = [lag for tenant, lag in lags if tenant == PREMIUM]
        if sum(lag > DISPATCH_L_NS for lag in premium) > PREMIUM_OVER_L_MAX * len(premium):
            problems.append("more than 0.1% of premium requests were dispatched over 13 ms late")
        # The registration allows one InferenceDeployment for the model in the study's namespace, since the gateway may
        # route it to any of them there and to none elsewhere (backendsFor lists only the policy's target namespace).
        # The gauge carries no model label, so any second one in that namespace counts.
        for prom in self.gateway_reads:
            backends = {labels for labels, _ in prom[GATEWAY_SERIES[1]] if f'namespace="{SERVE_NS}"' in labels}
            if len(backends) != 1:
                problems.append(f"the gateway knows {len(backends)} InferenceDeployments in {SERVE_NS}, not the study's one")
                break
        if self.identity != identity_start:
            problems.append("the frozen identity changed")
        return problems

    def tolerated(self, row: dict) -> bool:
        """Whether a row is a refusal whose reason the study registers for the row's tenant."""
        return refused(row) and row.get("admissionReason") in self.tolerated_refusals.get(row.get("tenant"), ())

    def premium_ttft_p99_ms(self) -> float:
        values = [(r["firstTokenUnixNanos"] - scheduled(r)) / 1e6 if succeeded(r) else math.inf
                  for r in self.rows if r["tenant"] == PREMIUM]
        return nearest_rank(values, 0.99)

    def premium_loss(self) -> float:
        premium = [r for r in self.rows if r["tenant"] == PREMIUM]
        return sum(not succeeded(r) for r in premium) / len(premium)

    def contender(self) -> tuple[float, float, float]:
        """(completion, p50 ms, p95 ms), failures at +inf."""
        lat = []
        for r in self.rows:
            if r["tenant"] != CONTENDER:
                continue
            if succeeded(r):
                gaps = r["contentGapsMicros"]
                end = r["firstTokenUnixNanos"] + (sum(gaps) + len(gaps)) * 1000
                latency = end - scheduled(r)
                lat.append(latency / 1e6 if latency <= TIMEOUT_NS else math.inf)
            else:
                lat.append(math.inf)
        done = sum(not math.isinf(x) for x in lat) / len(lat)
        return done, nearest_rank(lat, 0.5), nearest_rank(lat, 0.95)

    def premium_gap_p99_us(self) -> float:
        """+inf when no premium request succeeded: there are no gaps to rank, and none is not a short gap."""
        gaps = [g for r in self.rows if r["tenant"] == PREMIUM and succeeded(r) for g in r["contentGapsMicros"]]
        return nearest_rank(gaps, 0.99) if gaps else math.inf

    def refusals(self) -> int:
        return sum(refused(r) for r in self.rows)

    def write_lateness(self) -> list[tuple[str, int]]:
        """Each row's (tenant, ns from its scheduled instant to net/http's WroteRequest callback for the request).

        net/http's HTTP/1 transport fires that callback after writing the request into its buffered writer and before
        its final flush, so some bytes may already have reached the socket and others not.
        It records the client's progress, not when the request left the host or reached the gateway.
        Unscorable when a row lacks the callback time, because a missing stamp read as zero would look punctual.
        """
        out = []
        for row in self.rows:
            clock = row.get("clock")
            wrote = clock.get("transportWriteNanos") if isinstance(clock, dict) else None
            if not isinstance(wrote, int) or isinstance(wrote, bool):
                raise Unscorable(f"row {row.get('index')} has no WroteRequest callback time")
            # The callback time counts from the clock's own origin, so an origin other than the replay's would shift it.
            if clock.get("originUnixNanos") != row.get("replayOriginUnixNanos"):
                raise Unscorable(f"row {row.get('index')} times its WroteRequest callback from another origin than the replay's")
            # The order internal/bench/disposition.go's validateClockOrder requires: the callback cannot precede the send,
            # and the terminal is taken after Send returns, so a callback outside that span is a broken clock, not a lateness.
            sent, terminal = clock.get("sendNanos"), clock.get("terminalNanos")
            if not all(isinstance(v, int) and not isinstance(v, bool) for v in (sent, terminal)):
                raise Unscorable(f"row {row.get('index')} has no send or terminal time to order its WroteRequest callback against")
            if not sent <= wrote <= terminal:
                raise Unscorable(f"row {row.get('index')} has its WroteRequest callback at {wrote} ns, "
                                 f"not between its send at {sent} ns and its terminal at {terminal} ns")
            out.append((row["tenant"], wrote - row["scheduledOffsetMs"] * 1_000_000))
        return out


WRITE_LATENESS = "HTTP write-callback lateness (net/http WroteRequest, reported, not a registered validity check)"


def write_lateness_lines(cells: list[Cell]) -> list[str]:
    """One reported line per cell; no verdict reads any of it.

    The registered dispatch check reads sendUnixNanos, which the replay stamps before it calls the sender.
    Time spent after that in the client, taking a connection and handing the request to net/http, is invisible to it.
    This line shows that time, next to the registered figure, without judging it.
    The callback precedes net/http's final flush, so it is not when the request left the host or reached the gateway.
    """
    lines = []
    for c in cells:
        # score_saved.py builds these lines before its verdict returns, so a crash here would lose the verdict too.
        try:
            lags = c.write_lateness()
            dispatch = max(row["sendUnixNanos"] - scheduled(row) for row in c.rows)
        except (Unscorable, KeyError, TypeError, ValueError) as exc:
            lines.append(f"{c.name} {WRITE_LATENESS}: refused, {exc}")
            continue
        premium = [lag for tenant, lag in lags if tenant == PREMIUM]
        lines.append(f"{c.name} {WRITE_LATENESS}: max {max(lag for _, lag in lags) / 1e6:.1f} ms, "
                     f"premium over 13 ms {sum(lag > DISPATCH_L_NS for lag in premium)} of {len(premium)}, "
                     f"over 50 ms {sum(lag > DISPATCH_MAX_NS for _, lag in lags)} of {len(lags)}; "
                     f"registered scheduler dispatch lateness max {dispatch / 1e6:.1f} ms")
    return lines


def off_validity(off: Cell) -> list[str]:
    problems = []
    if off.premium_loss() >= PREMIUM_LOSS_MAX:
        problems.append(f"Off premium loss {off.premium_loss():.4f}")
    done, p50, p95 = off.contender()
    if done < OFF_COMPLETION_MIN:
        problems.append(f"Off contender completion {done:.3f}")
    gap = off.premium_gap_p99_us()
    if any(math.isinf(v) for v in (off.premium_ttft_p99_ms(), p50, p95, gap)) or gap <= 0:
        problems.append("an Off denominator is not finite and positive")
    return problems


def acceptance(off: Cell, hc: Cell) -> list[tuple[str, bool, str]]:
    ttft_ratio = hc.premium_ttft_p99_ms() / off.premium_ttft_p99_ms()
    done, p50, p95 = hc.contender()
    _, off_p50, _ = off.contender()
    gap_ratio = hc.premium_gap_p99_us() / off.premium_gap_p99_us()
    return [
        ("1 premium TTFT p99 ratio", ttft_ratio <= TTFT_RATIO_MAX,
         f"{hc.premium_ttft_p99_ms():.1f} / {off.premium_ttft_p99_ms():.1f} ms = {ttft_ratio:.3f}"),
        ("2 contender completion", done >= COMPLETION_MIN, f"{done:.4f}"),
        ("3 contender p50 ratio and p95", p50 <= P50_RATIO_MAX * off_p50 and p95 <= P95_MAX_MS,
         f"p50 {p50:.0f} against {off_p50:.0f} ms, p95 {p95:.0f} ms"),
        ("4 refusals", hc.refusals() == 0, f"{hc.refusals()}"),
        ("5 premium content-event gap p99 ratio", gap_ratio <= GAP_RATIO_MAX,
         f"{hc.premium_gap_p99_us():.0f} / {off.premium_gap_p99_us():.0f} us = {gap_ratio:.3f}"),
        ("6 preemptions", hc.preemptions() == 0, f"{hc.preemptions():.0f}"),
    ]


def score(run: str, trace_dir: str = DEFAULT_TRACES) -> tuple[str, list[str]]:
    verdict, lines, _ = score_and_report(run, trace_dir)
    return verdict, lines


def score_and_report(run: str, trace_dir: str = DEFAULT_TRACES) -> tuple[str, list[str], list[str]]:
    """The verdict, its lines, and the reported lines, which are kept apart from the verdict's.

    The verdict is decided before the reported lines are built, so nothing they compute or refuse can change it.
    """
    cells: dict[str, Cell] = {}
    verdict, lines = _verdict(run, trace_dir, cells)
    return verdict, lines, write_lateness_lines(list(cells.values()))


def _verdict(run: str, trace_dir: str, cells: dict[str, Cell]) -> tuple[str, list[str]]:
    """The registered verdict; every cell it builds is left in cells for the reported lines."""
    lines: list[str] = []
    try:
        identity_start = read_json(os.path.join(run, "identity-start.json"))
    except Unscorable as exc:
        return "inconclusive", [f"no starting identity: {exc}"]
    # Equality of two empty records freezes nothing, so the identity must name a node and the gateway's Pods.
    # It is reported with the other invalidity, after the direct harms the registration counts first.
    identity_named = (isinstance(identity_start, dict) and "argo" in identity_start
                      and bool(identity_start.get("node")) and bool(identity_start.get("pods")))
    study = STUDY
    if os.path.exists(os.path.join(run, "study-id.txt")):
        with open(os.path.join(run, "study-id.txt")) as handle:
            study = handle.read().strip()
    if study not in STUDIES:
        return "inconclusive", [f"study-id.txt names {study!r}, which is not a registered run of this study"]
    # Exactly the registered cells, each once, in the registered order; anything else is an attempt the run kept.
    present = sorted(os.listdir(os.path.join(run, "cells"))) if os.path.isdir(os.path.join(run, "cells")) else []
    expected = [cell_name(s, a) for s in SEEDS for a in registered_order(s)]
    extra = sorted(set(present) - set(expected))

    unscorable: dict[str, str] = {}
    for seed in SEEDS:
        for arm in ARMS:
            try:
                cells[cell_name(seed, arm)] = Cell(run, seed, arm, trace_dir, study)
            except Unscorable as exc:
                unscorable[cell_name(seed, arm)] = str(exc)
    started = sorted((c.meta.get("startedUnixNanos", 0), name) for name, c in cells.items())

    # 1. Direct harms in a HoldCap cell with complete evidence count whatever any comparison's validity.
    for seed in SEEDS:
        hc = cells.get(cell_name(seed, "HoldCap"))
        if not hc:
            continue
        # A refusal still counts when the preemption reads cannot be scored; the cell is then unscorable as well.
        try:
            preempted = hc.preemptions()
        except Unscorable as exc:
            preempted = 0
            unscorable[hc.name] = str(exc)
        if hc.refusals() or preempted:
            lines.append(f"block {seed}: {hc.refusals()} refusal(s), {preempted:.0f} preemption(s) under HoldCap")
            return "not met", lines

    # 2. Any unscorable or invalid block makes the study inconclusive.
    # An extra attempt or a wrong order comes after the direct harms, which the registration counts whatever else.
    if extra:
        return "inconclusive", [f"cells outside the registration: {extra}"]
    if [n for _, n in started] != [n for n in expected if n in cells]:
        return "inconclusive", [f"cells ran in the order {[n for _, n in started]}, not the registered {expected}"]
    problems = []
    if not identity_named:
        problems.append("the starting identity does not name the Argo revisions, the node and the Pods it freezes")
    for seed in SEEDS:
        off, hc = cells.get(cell_name(seed, "Off")), cells.get(cell_name(seed, "HoldCap"))
        for arm in ARMS:
            if cell_name(seed, arm) in unscorable:
                problems.append(f"block {seed} {arm} unscorable: {unscorable[cell_name(seed, arm)]}")
        if off and hc:
            try:
                for c in (off, hc):
                    for p in c.validity(identity_start):
                        problems.append(f"block {seed} {c.arm} invalid: {p}")
                for p in off_validity(off):
                    problems.append(f"block {seed} invalid: {p}")
            except Unscorable as exc:
                problems.append(f"block {seed} unscorable: {exc}")
    if problems:
        return "inconclusive", problems

    # 3. Comparative lines, block by block.
    failed = None
    for seed in SEEDS:
        for label, ok, detail in acceptance(cells[cell_name(seed, "Off")], cells[cell_name(seed, "HoldCap")]):
            lines.append(f"block {seed} {'ok ' if ok else 'BAD'} {label}: {detail}")
            if not ok and failed is None:
                failed = f"block {seed}, line {label}"
    if failed:
        return "not met", [f"first failing: {failed}"] + lines
    return "observed on these traces", lines


def main(argv: list[str]) -> int:
    if len(argv) not in (2, 4) or (len(argv) == 4 and argv[2] != "--traces"):
        print(__doc__)
        return 2
    verdict, lines, report = score_and_report(argv[1], argv[3] if len(argv) == 4 else DEFAULT_TRACES)
    print(f"verdict: {verdict}")
    for line in lines:
        print(f"  {line}")
    print("reported, not judged:")
    for line in report:
        print(f"  {line}")
    return 0 if verdict == "observed on these traces" else 1


if __name__ == "__main__":
    sys.exit(main(sys.argv))
