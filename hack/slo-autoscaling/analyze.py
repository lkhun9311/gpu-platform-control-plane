"""Score one SLO autoscaling lab run against the criteria registered in docs/20_SLO_AUTOSCALING.md.

Every number printed is computed here from the run's raw files, and a criterion whose evidence is missing
is reported as NO EVIDENCE rather than passed.
The stub engines sleep instead of computing, so the first-byte wait below is the stub's queue wait, not a
time to first token of any model.
"""

import json
import os
import re
import sys

SLO_FIRST_BYTE_S = 1.0  # the registered bar on the stub's first-byte wait
SCALE_UP_BUDGET_S = 20.0  # registered: first scale-up decision within this of the step
SCALE_DOWN_COOLDOWN_S = 60.0  # the workload's scaleDownCooldown
SCALE_DOWN_SLACK_S = 30.0  # registered: the scale-down lands within cooldown + this of the drop
CONTROL_REPLICAS = 1  # registered: the control runs one fixed replica
CONTROL_EDGE_S = 5.0  # the timeline samples about once a second, so its ends lie within this of the load's and no gap in it is longer


def load(run):
    phases, reqs, end = [], [], None
    with open(os.path.join(run, "requests.jsonl")) as f:
        for line in f:
            line = line.strip()
            if not line:
                continue
            obj = json.loads(line)
            if "phase" in obj and "id" not in obj:
                phases.append(obj)
            elif "id" in obj:
                reqs.append(obj)
            elif "end" in obj:
                end = obj
    if end is None:
        sys.exit("requests.jsonl has no end record: the load generator did not finish, refusing to score")
    if end["requests"] != len(reqs):
        sys.exit(f"{end['requests']} requests sent but {len(reqs)} recorded, refusing to score")
    return phases, reqs


def decisions(run):
    """The scaling decisions in the reconciler log, how many lines it holds, and how many name a decision this cannot read.

    A line that mentions Autoscaling and does not match is a decision written in another shape, such as another log encoder's.
    Skipping it would count as no decision, which is what the control and the outage criteria pass on.
    """
    from datetime import datetime

    out, lines, unread, stamps = [], 0, 0, []
    pat = re.compile(r"^(\S+)\s+INFO\s+Autoscaling\s+(\{.*\})")
    with open(os.path.join(run, "reconciler.log")) as f:
        for line in f:
            lines += 1
            try:
                stamps.append(datetime.fromisoformat(line.split(None, 1)[0].replace("Z", "+00:00")).timestamp())
            except (ValueError, IndexError):
                pass
            m = pat.match(line)
            if not m:
                unread += "autoscaling" in line.lower()
                continue
            fields = json.loads(m.group(2))
            ts = m.group(1)
            # zap's development encoder prints an ISO time with a zone offset.
            t = datetime.fromisoformat(ts.replace("Z", "+00:00")).timestamp()
            out.append((t, fields["from"], fields["to"]))
    return out, lines, unread, ((min(stamps), max(stamps)) if stamps else None)


def timeline(run):
    rows = []
    with open(os.path.join(run, "timeline.tsv")) as f:
        next(f)
        for line in f:
            parts = line.rstrip("\n").split("\t")
            if len(parts) < 6 or not parts[1]:
                continue
            rows.append(
                {
                    "t": float(parts[0]),
                    "spec": int(parts[1]),
                    "ready": int(parts[2] or 0),
                    "pods": int(parts[3] or 0),
                    "terminating": int(parts[4] or 0),
                    "reason": parts[5],
                }
            )
    return rows


def broken(r):
    return r["status"] != 200 or not r["done"] or bool(r.get("err"))


def verdict(ok):
    return "PASS" if ok else "FAIL"


def main(run):
    name = os.path.basename(run.rstrip("/")).split("-", 1)[-1]
    # The same test picks the criteria below, so a name that passes here always has some.
    if not (name.startswith("step") or name in ("outage", "control")):
        sys.exit(f"{run}: the run name ends in {name!r}, which is not step, outage or control, so no criterion applies")
    phases, reqs = load(run)
    tl = timeline(run)
    dec, log_lines, unread, log_span = decisions(run)
    # No decision is a reading of the log, so a log with no line, or with decisions in a shape this cannot read, is no evidence of it.
    log_gap = ""
    if unread:
        log_gap = f"reconciler.log holds {unread} Autoscaling line(s) this scorer cannot read"
    elif not log_lines:
        log_gap = "reconciler.log holds no line"
    print(f"run {os.path.basename(run)}")
    print(f"requests {len(reqs)}, broken {sum(broken(r) for r in reqs)}")
    for i, p in enumerate(phases):
        rs = [r for r in reqs if r["phase"] == i]
        ok = [r for r in rs if not broken(r)]
        viol = [r for r in rs if broken(r) or r["first_byte_s"] > SLO_FIRST_BYTE_S]
        fb = sorted(r["first_byte_s"] for r in ok)
        p95 = fb[int(0.95 * (len(fb) - 1))] if fb else float("nan")
        rate = f"{len(viol) / len(rs):.3f}" if rs else "n/a"
        print(
            f"phase {i} rate {p['rate']}/s {p['dur_s']:.0f}s: requests {len(rs)}, broken {len(rs) - len(ok)}, "
            f"first-byte wait > {SLO_FIRST_BYTE_S}s or broken {len(viol)} ({rate}), stub first-byte wait p95 {p95:.3f}s"
        )
    print("decisions " + ", ".join(f"+{t - phases[0]['start']:.1f}s {a}->{b}" for t, a, b in dec))
    print(f"max terminating pods seen at once {max((r['terminating'] for r in tl), default=0)}")

    total_broken = sum(broken(r) for r in reqs)
    if name.startswith("step"):
        step, drop = phases[1]["start"], phases[2]["start"]
        ups = [(t, a, b) for t, a, b in dec if t >= step and b > a]
        if log_gap:
            print(f"A1 NO EVIDENCE: {log_gap}")
        elif ups:
            first_up = ups[0][0] - step
            print(f"A1 first scale-up decision {first_up:.1f}s after the step (budget {SCALE_UP_BUDGET_S:.0f}s): {verdict(first_up <= SCALE_UP_BUDGET_S)}")
            peak = max(b for _, _, b in ups)
            ready = [r["t"] for r in tl if r["t"] >= step and r["ready"] >= peak]
            if ready:
                print(f"   {peak} replicas ready {ready[0] - step:.1f}s after the step (report only)")
        else:
            print("A1 no scale-up decision after the step: FAIL")
        downs = [(t, a, b) for t, a, b in dec if t >= drop and b < a]
        if log_gap:
            print(f"A2 NO EVIDENCE: {log_gap}")
        elif downs:
            first_down = downs[0][0] - drop
            ok = SCALE_DOWN_COOLDOWN_S <= first_down <= SCALE_DOWN_COOLDOWN_S + SCALE_DOWN_SLACK_S
            print(f"A2 first scale-down decision {first_down:.1f}s after the drop (window [{SCALE_DOWN_COOLDOWN_S:.0f}, {SCALE_DOWN_COOLDOWN_S + SCALE_DOWN_SLACK_S:.0f}]s): {verdict(ok)}")
        else:
            print("A2 no scale-down decision after the drop: FAIL")
        early = [(t, a, b) for t, a, b in dec if step <= t < drop and b < a]
        print(f"   scale-downs during the step {len(early)} (report only)")
        print(f"A3 broken streams over the whole run {total_broken}: {verdict(total_broken == 0)}")
    elif name == "outage":
        down = float(open(os.path.join(run, "metrics_down_at")).read())
        up = float(open(os.path.join(run, "metrics_up_at")).read())
        window = [r for r in tl if down + 10 <= r["t"] <= up]
        before = [r for r in tl if r["t"] < down]
        if not window or not before:
            print("B1 NO EVIDENCE: the timeline does not cover the outage")
        elif max(b - a for a, b in zip([down + 10] + [r["t"] for r in window], [r["t"] for r in window] + [up])) > CONTROL_EDGE_S:
            print(f"B1 NO EVIDENCE: the timeline leaves more than {CONTROL_EDGE_S:.0f}s of the outage without a sample of the replica count")
        elif log_gap:
            print(f"B1 NO EVIDENCE: {log_gap}, so the decisions during the outage cannot be counted")
        elif log_span is None or log_span[0] > down or log_span[1] < up:
            # A log that ends before the outage does, or starts after it began, is silent about part of it.
            print("B1 NO EVIDENCE: the timestamped lines of reconciler.log do not span the outage, so the decisions during it cannot be counted")
        else:
            held = before[-1]["spec"]
            specs = {r["spec"] for r in window}
            reasons = {r["reason"] for r in window}
            in_window = [(t, a, b) for t, a, b in dec if down <= t <= up]
            print(f"B1 replicas {held} at the outage, seen during it {sorted(specs)}, decisions during it {len(in_window)}, reasons {sorted(reasons)} "
                  f"over {up - down:.0f}s: {verdict(specs == {held} and not in_window and 'MetricsUnavailable' in reasons)}")
            after = [(t, a, b) for t, a, b in dec if t > up and b < a]
            if after:
                print(f"B2 first scale-down {after[0][0] - up:.1f}s after the metrics returned (report only)")
            else:
                print("B2 no scale-down after the metrics returned (report only)")
        print(f"B3 broken streams over the whole run {total_broken}: {verdict(total_broken == 0)}")
    elif name == "control":
        # With autoscaling off the reconciler may log nothing, so an empty log is expected here and proves nothing by itself.
        # The replica count sampled over the run is the positive evidence, and the log can only contradict it.
        specs = sorted({r["spec"] for r in tl})
        start, end = phases[0]["start"], phases[-1]["start"] + phases[-1]["dur_s"]
        if not tl:
            print("control NO EVIDENCE: the timeline holds no sample of the replica count")
        elif tl[0]["t"] > start + CONTROL_EDGE_S or tl[-1]["t"] < end - CONTROL_EDGE_S:
            print(f"control NO EVIDENCE: the timeline's {len(tl)} sample(s) do not span the load, so the count is not shown fixed over it")
        elif max(b["t"] - a["t"] for a, b in zip(tl, tl[1:])) > CONTROL_EDGE_S:
            print(f"control NO EVIDENCE: the timeline's {len(tl)} sample(s) leave a gap of more than {CONTROL_EDGE_S:.0f}s, in which the count was not seen")
        elif unread:
            print(f"control NO EVIDENCE: {log_gap}")
        else:
            print(f"control: fixed replicas, spec replicas seen {specs} over {len(tl)} timeline samples, "
                  f"decisions {len(dec)} in {log_lines} log line(s) (want {CONTROL_REPLICAS} replica throughout and 0 decisions): {verdict(specs == [CONTROL_REPLICAS] and not dec)}")


def run_main(run):
    """Print the score and return the exit status: 1 when any criterion printed FAIL or NO EVIDENCE."""
    import contextlib
    import io

    buf = io.StringIO()
    try:
        with contextlib.redirect_stdout(buf):
            main(run)
    finally:
        sys.stdout.write(buf.getvalue())
    out = buf.getvalue()
    return 1 if ": FAIL" in out or "NO EVIDENCE" in out else 0


if __name__ == "__main__":
    sys.exit(run_main(sys.argv[1]))
