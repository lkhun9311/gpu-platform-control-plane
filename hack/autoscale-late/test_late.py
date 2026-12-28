"""Tests of the late-autoscaling study: its plan, its phases, its scorer, its client and its observer."""
import copy
import json
import os
import subprocess
import sys
import tempfile
import threading
import time
import unittest
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)
import cells  # noqa: E402 -- found through the path set above
import client  # noqa: E402
import observe  # noqa: E402
import phases  # noqa: E402
import score  # noqa: E402

REPO = os.path.join(HERE, "..", "..")
IMAGE = "vllm/vllm-openai@sha256:" + "0a" * 32
# A whole second, so times written in Kubernetes' resolution and exact ones agree.
T0 = phases.stamp("2026-12-27T00:00:00Z")
START_S = 125


def utc(t):
    import datetime
    return datetime.datetime.fromtimestamp(round(t), datetime.UTC).strftime("%Y-%m-%dT%H:%M:%SZ")


def engine_log():
    """The first start of a real engine of the same image, with the time the container runtime put before each line."""
    with open(os.path.join(REPO, "experiments/a10g-capacity/runs/s2/run/results/engine.log"), encoding="utf-8", newline="\n") as f:
        return "".join(f.readlines()[:90])


def made_log(started, download=None, engine=25, load=20, warm=30):
    def line(t, text):
        whole = utc(int(t))
        return f"{whole[:-1]}.{int(round((t - int(t)) * 1e9)):09d}Z (EngineCore pid=84) INFO 12-27 {text}\n"
    t = started + engine
    out = line(t, "[core.py:121] Initializing a V1 LLM engine (v0.27.1) with config: x") + line(t + 1, "[model_runner.py:308] Loading model from scratch...")
    end = t + 1 + load
    if download:
        end += download
        out += line(t + 2 + download, f"[weight_utils.py:530] Time spent downloading weights for Qwen/Qwen2.5-3B-Instruct: {float(download)} seconds")
    out += line(end, "[model_runner.py:329] Model loading took 5.79 GiB and 28.3 seconds")
    return out + line(end + warm, "Application startup complete."), end + warm


def pod(name, node, created, scheduled, started, ready):
    def cond(t, at):
        return {"type": t, "status": "True", "lastTransitionTime": utc(at)}
    return {"kind": "Pod", "metadata": {"name": name, "uid": "u-" + name, "creationTimestamp": utc(created)},
            "spec": {"nodeName": node, "containers": [{"name": "server", "image": IMAGE}]},
            "status": {"podIP": "an-address", "conditions": [cond("PodScheduled", scheduled), cond("Ready", ready)],
                       "containerStatuses": [{"restartCount": 0, "state": {"running": {"startedAt": utc(started)}}}]}}


def event(p, reason, at, message):
    # As the kubelet writes them: eventTime is null and firstTimestamp holds the time.
    return {"involvedObject": {"uid": p["metadata"]["uid"]}, "reason": reason, "eventTime": None, "firstTimestamp": utc(at), "message": message}


def present(p, at):
    return [event(p, "Pulled", at, f'Container image "{IMAGE}" already present on machine and can be accessed by the pod')]


def pulled(p, a, b):
    return [event(p, "Pulling", a, f'Pulling image "{IMAGE}"'),
            event(p, "Pulled", b, f'Successfully pulled image "{IMAGE}" in {b - a}s ({b - a}s including waiting). Image size: 9110698465 bytes.')]


class Plan(unittest.TestCase):
    def test_a_burst_is_shorter_than_about_equal_to_and_longer_than_the_measured_start(self):
        self.assertEqual(cells.lengths(125), {"short": 60, "equal": 125, "long": 375})
        self.assertEqual(cells.lengths(42.4), {"short": 20, "equal": 40, "long": 125})

    def test_only_starts_from_the_disk_size_the_bursts(self):
        p = cells.make_plan({"kv_usage": [0.03]}, starts_rows())
        self.assertEqual((p["start_s"], p["burst_s"]), (125, {"short": 60, "equal": 125, "long": 375}))
        with self.assertRaises(SystemExit):
            cells.make_plan({"kv_usage": [0.03]}, starts_rows()[:-1])

    def test_a_plan_is_never_made_again(self):
        with tempfile.TemporaryDirectory() as d:
            put(d, "cal.json", {"kv_usage": [0.03]})
            with open(os.path.join(d, "starts.jsonl"), "w") as f:
                f.writelines(json.dumps(s) + "\n" for s in starts_rows())
            args = [sys.executable, "-B", os.path.join(HERE, "cells.py"), "plan", *(os.path.join(d, x) for x in ("cal.json", "starts.jsonl", "plan.json"))]
            self.assertEqual(subprocess.run(args, capture_output=True).returncode, 0)
            self.assertNotEqual(subprocess.run(args, capture_output=True).returncode, 0)

    def test_the_kv_target_is_what_one_engine_needs_at_the_rate_it_holds(self):
        self.assertEqual(cells.kv_target([0.031] * 95 + [0.09] * 5), 4)
        self.assertEqual(cells.kv_target([0.031] * 80 + [0.055] * 20), 6)
        self.assertEqual(cells.kv_target([0.0] * 10), 1)

    def test_every_arm_meets_every_burst_in_every_repetition_and_none_keeps_its_place(self):
        cs = cells.cells(cells.lengths(START_S))
        self.assertEqual(len({(c["rep"], c["length"], c["arm"]) for c in cs}), 36)
        for a in cells.ARMS:
            places = {i % 4 for i, c in enumerate(cs) if c["arm"] == a}
            self.assertGreaterEqual(len(places), 3, a)
        seeds = {}
        for c in cs:
            seeds.setdefault((c["rep"], c["length"]), set()).add(c["seed"])
        self.assertTrue(all(len(s) == 1 for s in seeds.values()))
        self.assertEqual(len(set.union(*seeds.values())), 9)

    def test_the_arms_differ_in_bounds_and_signal_and_not_in_what_reaches_a_pod(self):
        specs = {a: cells.spec(a, 5) for a in cells.ARMS}
        self.assertEqual(len({s["drainSeconds"] for s in specs.values()}), 1)
        self.assertEqual([(s["minReplicas"], s["maxReplicas"]) for s in specs.values()], [(1, 1), (2, 2), (1, 2), (1, 2)])
        # 100 is a use that cannot be exceeded, so the queue is alone there.
        self.assertEqual((specs["queue"]["targetKVCacheUsagePercent"], specs["queue-kv"]["targetKVCacheUsagePercent"]), (100, 5))

    def test_the_simulation_repeats_the_overload_that_was_recorded(self):
        # results/2026-12-26-observe-eks: 90 s at 10.5 requests a second left 178 to 200 waiting and 0.096 to 0.182 in time.
        r = cells.simulate("fixed-1", 90, START_S, tail_s=0, rates=(1.75, 10.5))
        self.assertTrue(170 <= r["queue_peak"] <= 210, r)
        self.assertTrue(0.70 <= r["missed"] <= 0.90, r)

    def test_the_predictions_are_what_the_simulation_expects(self):
        burst = cells.lengths(START_S)
        r = {(n, a): cells.simulate(a, b, START_S) for n, b in burst.items() for a in cells.ARMS}
        for a in ("queue", "queue-kv"):
            for n in ("short", "equal"):
                self.assertLessEqual(r[n, "fixed-1"]["missed"] - r[n, a]["missed"], score.ALIKE)
                self.assertGreaterEqual(r[n, a]["gpu_s"] / r[n, "fixed-1"]["gpu_s"], score.COSTS)
            self.assertGreaterEqual(r["long", "fixed-1"]["missed"] - r["long", a]["missed"], score.HELPS)
            self.assertGreaterEqual(r["long", a]["missed"], score.STILL)
        self.assertTrue(all(r[n, "fixed-2"]["missed"] <= score.HOLDS and r[n, "fixed-1"]["missed"] >= score.OVERLOADED for n in burst))

    def test_an_engine_without_what_the_study_rests_on_is_refused(self):
        good = {"spec": {"template": {"spec": {
            "containers": [{"args": ["x", "--shutdown-timeout=25"], "lifecycle": {"preStop": {"sleep": {"seconds": 60}}}}],
            "volumes": [{"name": "hf-cache", "hostPath": {"path": "/var/lib/gpuaas/hf-cache/serve-a-u"}}]}}}}
        self.assertIsNone(cells.rendered(good, False))
        for change, why in ((lambda p: p["containers"][0].update(args=["x"]), "abort its streams"), (lambda p: p["containers"][0].pop("lifecycle"), "does not drain"),
                            (lambda p: p.update(volumes=[{"name": "hf-cache", "emptyDir": {}}]), "would not stay")):
            bad = copy.deepcopy(good)
            change(bad["spec"]["template"]["spec"])
            self.assertIn(why, cells.rendered(bad, False))


class Phases(unittest.TestCase):
    def real(self):
        log = engine_log()
        m = phases.engine_marks(log)
        started = phases.stamp(log.split(" ", 1)[0]) - 10
        p = pod("p", "n2", started - 8, started - 8, started, m["serving"] + 4)
        return log, m, started, p

    def test_a_real_log_gives_every_step(self):
        m = phases.engine_marks(engine_log())
        self.assertEqual(set(m), {"engine", "load_begin", "download", "download_s", "loaded", "serving"})
        self.assertAlmostEqual(m["download_s"], 21.799052)
        self.assertLess(m["engine"], m["load_begin"])
        self.assertLess(m["loaded"], m["serving"])

    def test_the_download_lies_inside_the_load_and_the_two_are_not_added(self):
        log, m, started, p = self.real()
        burst = started - 15
        s = phases.split(burst, p, present(p, started), log, IMAGE, m["serving"] + 1, 0.0)
        self.assertEqual(s["kind"], "download")
        self.assertIn(["download", "load"], [on for _, _, on in s["pieces"]])
        self.assertAlmostEqual(s["overlap_s"], 21.8, delta=0.2)
        self.assertAlmostEqual(sum(b - a for a, b, _ in s["pieces"]), s["start_s"], delta=0.3)
        self.assertGreater(sum(b - a for a, b in s["phases"].values()), s["start_s"])

    def test_time_no_phase_covers_is_unexplained_and_not_given_to_one(self):
        log, m, started, p = self.real()
        s = phases.split(started - 15, p, present(p, started), log, IMAGE, m["serving"] + 1, 0.0)
        # The Pod was placed 8 s before its container started and its image was there.
        self.assertIn([7.0, 15.0, []], [[round(a), round(b), on] for a, b, on in s["pieces"]])
        self.assertGreaterEqual(s["unexplained_s"], 8)

    def test_an_answer_before_ready_does_not_end_the_start(self):
        log, m, started, p = self.real()
        s = phases.split(started - 15, p, present(p, started), log, IMAGE, m["serving"] + 0.5, 0.0)
        self.assertGreater(s["start_s"], s["first_token_s"])
        self.assertAlmostEqual(s["start_s"], s["ready_s"])

    def test_the_kind_of_a_start_is_what_happened(self):
        burst = T0
        for want, node_at, pull, download in (("disk", -1e5, None, None), ("download", -1e5, None, 38), ("node", 60, (100, 350), 38), ("image", -1e5, (10, 260), 38)):
            begun = 352 if want == "node" else 262 if want == "image" else 12
            log, serving = made_log(T0 + begun, download)
            p = pod("p", "n2", T0 + 6, T0 + (98 if want == "node" else 6), T0 + begun, serving + 3)
            ev = pulled(p, T0 + pull[0], T0 + pull[1]) if pull else present(p, T0 + begun)
            self.assertEqual(phases.split(burst, p, ev, log, IMAGE, serving + 1, T0 + node_at)["kind"], want)

    def test_what_cannot_be_split_is_refused(self):
        log, m, started, p = self.real()
        ev, token = present(p, started), m["serving"] + 1
        cut = "\n".join(x for x in log.splitlines() if "Model loading took" not in x)
        for args in ((started - 15, p, [], log), (started - 15, p, ev, ""), (started - 15, p, ev, cut), (started + 30, p, ev, log),
                     (started - 15, p, pulled(p, started, started + 9)[1:], log),
                     (started - 15, pod("p", "n2", started - 8, started - 8, started, m["serving"] - 3), present(p, started), log)):
            with self.assertRaises(phases.Unreadable):
                phases.split(*args, IMAGE, token, 0.0)
        other = copy.deepcopy(ev)
        other[0]["involvedObject"]["uid"] = "someone else"
        with self.assertRaises(phases.Unreadable):
            phases.split(started - 15, p, other, log, IMAGE, token, 0.0)


# ---- a whole made-up run ----

def put(d, name, value):
    with open(os.path.join(d, name), "w", encoding="utf-8") as f:
        f.write(value if isinstance(value, str) else json.dumps(value))


def jsonl(d, name, rows):
    put(d, name, "".join(json.dumps(r) + "\n" for r in rows))


def starts_rows():
    out = []
    for r, kinds in enumerate(cells.START_ORDER):
        for k in kinds:
            s = {"disk": 125, "download": 165, "node": 480}[k] + r - 1
            ph = {"trigger": [0, 8], "node": [8, 98 if k == "node" else 8]}
            if k == "node":
                ph["image"] = [100, 356]
            out.append({"id": f"start-r{r + 1}-{k}", "rep": r + 1, "kind": k, "start_s": s, "first_token_s": s - 3, "ready_s": s, "phases": ph,
                        "pieces": [[0, s, ["trigger"]]], "overlap_s": 0, "unexplained_s": 0, "rehearsal": False})
    return out


ORIGIN = T0


def make_load(d, segments, seed, missed, cut_at=None):
    """A recording of evenly spaced requests of which `missed` of those from the burst on came too late."""
    os.makedirs(os.path.join(d, "load"))
    segs, rows, trace, at = [], [], [], 0
    for part in segments.split(","):
        name, rate, dur = part.split(":")
        rate, dur = float(rate), float(dur)
        n = int(rate * dur)
        segs.append({"name": name, "rateRps": rate, "durationS": dur, "startMs": at, "endMs": at + int(dur * 1000), "planned": n})
        for i in range(n):
            rows.append((name, at + int(i * 1000 / rate)))
        at += int(dur * 1000)
    from_burst = [i for i, (n, _) in enumerate(rows) if n != "base"]
    late = set(from_burst[:round(missed * len(from_burst))])
    out = []
    for i, (name, off) in enumerate(rows):
        first = off * 10**6 + (5 * 10**9 if i in late else 10**8)
        r = {"index": i, "tenant": name, "scheduledOffsetMs": off, "replayOriginUnixNanos": int(ORIGIN * 1e9), "disposition": "completed", "httpStatus": 200,
             "streamTerminated": True, "engineUsageReported": True, "engineInputTokens": 512, "engineOutputTokens": 128, "finishReason": "length",
             "endUnixNanos": int(ORIGIN * 1e9) + first + 4 * 10**9,
             "clock": {"intendedNanos": off * 10**6, "sendNanos": off * 10**6 + 10**5, "firstContentNanos": first, "doneNanos": first + 4 * 10**9}}
        if cut_at is not None and off / 1000 >= cut_at:
            r.update(disposition="unterminated", streamTerminated=False, finishReason="", endUnixNanos=int((ORIGIN + off / 1000 + 1) * 1e9))
            cut_at = None
        out.append(r)
        trace.append({"index": i, "offsetMs": off, "tenant": name})
    load = os.path.join(d, "load")
    jsonl(load, "raw.jsonl", out)
    jsonl(load, "trace.jsonl", trace)
    put(load, "meta.json", {"segments": segs, "seed": seed, "rows": len(rows), "reconciled": True, "outputTokens": 128})
    return at / 1000


def make_cell(d, c, kv, missed, start_s=125.0, removed_s=205, cut_at=None, trigger=8, download=None, served=(0.5, 0.5)):
    os.makedirs(d)
    with open(os.path.join(REPO, "experiments/gateway-sustained-capacity/contract.json"), encoding="utf-8") as f:
        put(d, "contract.json", f.read())
    put(d, "cell.json", {**c, "spec": cells.spec(c["arm"], kv), "rehearsal": False})
    end = make_load(d, c["segments"], c["seed"], missed, cut_at)
    burst, scaled = 30, not c["arm"].startswith("fixed")
    old = {"node": "n1", "ip": "a", "created": utc(ORIGIN - 900), "deleted": None, "grace": None, "scheduled": utc(ORIGIN - 900), "ready": utc(ORIGIN - 700),
           "unschedulable": False, "restarts": 0}
    made, gone = burst + trigger, burst + removed_s + 62
    log, serving = made_log(ORIGIN + made + 2, download, engine=25, load=20, warm=start_s - trigger - 2 - 25 - 21 - 3 - (download or 0))
    ready = serving + 3
    if scaled:
        p = pod("late-new", "n2", ORIGIN + made, ORIGIN + made, ORIGIN + made + 2, ready)
        put(d, "pod-late-new.json", p)
        put(d, "events-late-new.json", {"items": present(p, ORIGIN + made + 2)})
        put(d, "log-late-new.txt", log)
    watch, seen = [], []
    for t in range(0, int(max(end, gone if scaled else 0)) + 4):
        now = ORIGIN + t
        pods = {"late-old": old}
        if c["arm"] == "fixed-2":
            pods["late-two"] = {**old, "node": "n2"}
        if scaled and made <= t < gone:
            leaving = t >= burst + removed_s
            pods["late-new"] = {**old, "node": "n2", "created": utc(ORIGIN + made), "scheduled": utc(ORIGIN + made), "ready": utc(ready) if now >= ready else None,
                                "deleted": utc(ORIGIN + burst + removed_s + 90) if leaving else None, "grace": 90 if leaving else None}
        watch.append({"t": now, "pods": pods, "nodes": {n: {"created": utc(ORIGIN - 9000), "gpus": "1"} for n in ("n1", "n2")}, "replicas": len(pods),
                      "active": "SignalsRead"})
        names = list(pods) if c["arm"] == "fixed-2" else ["late-old"] + (["late-new"] if scaled and ready <= now < ORIGIN + gone else [])
        for i, n in enumerate(names):
            # An added engine counts from zero, and the client's question is the first request it counts.
            count = round(100 * t * served[i]) if n != "late-new" else 1 + round(100 * (now - ready) * served[i])
            seen.append({"t": now, "pod": n, "running": 5, "waiting": 0, "kv": 0.031, "served": count})
    for n in ("late-old", "late-two")[:2 if c["arm"] == "fixed-2" else 1]:
        seen.append({"t": ORIGIN + 1, "pod": n, "asked": ORIGIN + 0.9, "answer": "Paris", "right": True})
    if scaled:
        seen.append({"t": serving + 1, "pod": "late-new", "asked": serving + 0.9, "answer": "Paris", "right": True})
    jsonl(d, "watch.jsonl", watch + [{"t": ORIGIN + end + 9, "end": True}])
    jsonl(d, "client.jsonl", seen + [{"t": ORIGIN + end + 9, "end": True}])


MISSED = {"short": {"fixed-1": 0.56, "fixed-2": 0.0, "queue": 0.56, "queue-kv": 0.55}, "equal": {"fixed-1": 0.78, "fixed-2": 0.0, "queue": 0.75, "queue-kv": 0.75},
          "long": {"fixed-1": 0.91, "fixed-2": 0.0, "queue": 0.58, "queue-kv": 0.57}}


def make_drain(d, ends):
    os.makedirs(d)
    at = T0 + 10
    put(d, "cell.json", {"id": "drain", "bound_s": 85})
    put(d, "long.json", [{"tokens": 1, "begun": T0, "first": T0 + 1, "ended": at + e, "chunks": 5, "finish": "length" if whole else None, "done": whole, "error": None if whole else "cut"}
                         for e, whole in ends])
    p = {"deleted": utc(at + 90), "grace": 90}
    jsonl(d, "watch.jsonl", [{"t": at + 1, "pods": {"late-two": p, "late-old": {"deleted": None, "grace": None}}}, {"t": at + 200, "end": True}])
    # The engine that stays holds one of the streams and finishes it.
    jsonl(d, "client.jsonl", [{"t": at - 1, "pod": "late-two", "running": 6}, {"t": at - 1, "pod": "late-old", "running": 1, "waiting": 0, "finished": 3},
                              {"t": at + 1, "pod": "late-old", "running": 1, "waiting": 0, "finished": 3},
                              {"t": at + 190, "pod": "late-old", "running": 0, "waiting": 0, "finished": 4}, {"t": at + 200, "end": True}])


class Study(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.run_dir = os.path.join(self.tmp.name, "run")

    def make(self, drain=((20, True), (60, True), (85.4, False), (150, True)), **special):
        """A run in which every prediction holds, but for the cells named in special, as r1_short_queue={...}."""
        run = self.run_dir
        os.makedirs(os.path.join(run, "cells"))
        put(run, "provenance.txt", "commit=x\nrehearsal=0\n")
        put(run, "calibration.json", {"kv_usage": [0.031] * 180})
        jsonl(run, "starts.jsonl", starts_rows())
        plan = json.loads(json.dumps(cells.make_plan({"kv_usage": [0.031] * 180}, starts_rows())))
        put(run, "plan.json", plan)
        for c in plan["cells"]:
            kw = {"missed": MISSED[c["length"]][c["arm"]], "removed_s": {"short": 205, "equal": 260, "long": 435}[c["length"]]}
            kw.update(special.get(c["id"].replace("-", "_"), {}))
            make_cell(os.path.join(run, "cells", c["id"]), c, plan["kv_target"], **kw)
        make_drain(os.path.join(run, "drain"), drain)
        return run

    def study(self, run):
        p = subprocess.run([sys.executable, "-B", os.path.join(HERE, "score.py"), "study", run], capture_output=True, text=True)
        self.assertEqual(p.stderr, "")
        return p.returncode, p.stdout

    def each(self, name, **values):
        return {f"r{r}_{name}": values for r in (1, 2, 3)}

    def test_a_run_as_expected_holds_in_every_prediction(self):
        code, out = self.study(self.make())
        self.assertEqual(out.count(": holds: "), 5, out)
        self.assertEqual(code, 0)
        self.assertIn("scored to the end", out)
        # 300 s of the first engine, and the second from its creation at 8 s until a second after its end, 62 s after its removal at 205 s.
        self.assertIn("r1-short-queue: missed 672 of 1200 (56.0%), 559 GPU seconds", out)
        self.assertIn("r1-short-fixed-2: missed 0 of 1200 (0.0%), 600 GPU seconds", out)

    def test_a_refuted_prediction_ends_the_study_with_1_and_a_stream_the_scale_down_cut_is_one(self):
        code, out = self.study(self.make(drain=((20, True), (60.5, False), (85.4, False), (150, True))))
        self.assertEqual(code, 1, out)
        self.assertIn("1 of them early and by the scale-down", out)
        self.assertEqual(out.count("REFUTED"), 1, out)

    def test_a_prediction_nobody_can_decide_ends_the_study_with_2(self):
        run = self.make()
        raw = os.path.join(run, "cells", "r2-long-queue", "load", "raw.jsonl")
        with open(raw, encoding="utf-8") as f:
            rows = [json.loads(x) for x in f]
        with open(os.path.join(run, "cells", "r2-long-queue", "watch.jsonl"), encoding="utf-8") as f:
            seen = [json.loads(x) for x in f]
        removed = min(w["t"] - ORIGIN for w in seen if any(p["deleted"] for p in w.get("pods", {}).values()))
        r = next(r for r in rows if r["scheduledOffsetMs"] >= 1e3 * (removed - 20))
        r.update(disposition="unterminated", streamTerminated=False, errorKind="timeout")
        os.remove(raw)
        jsonl(os.path.dirname(raw), "raw.jsonl", rows)
        code, out = self.study(run)
        self.assertEqual(code, 2, out)
        self.assertIn("prediction 4: no result: 1 broken streams", out)
        self.assertIn("scored to the end", out)

    def test_a_stream_cut_in_a_cell_does_not_say_which_engine_held_it(self):
        code, out = self.study(self.make(r2_long_queue={"missed": 0.58, "cut_at": 30 + 434.5}))
        self.assertEqual(code, 2, out)
        self.assertIn("prediction 4: no result: 1 broken streams", out)

    def test_the_drain_blames_only_what_the_engine_that_stays_cannot_account_for(self):
        def drained(held, finished, *ends, first=True, waiting=0):
            with tempfile.TemporaryDirectory() as t:
                d = os.path.join(t, "drain")
                make_drain(d, ends)
                self.rewrite(os.path.join(d, "client.jsonl"), lambda c: {**c, "running": 0, "waiting": 0, "finished": finished} if c["t"] > T0 + 20 and c.get("pod") == "late-old" else {**c, "running": held, "waiting": waiting, "finished": 0}
                             if c.get("pod") == "late-old" else c)
                if not first:
                    p = os.path.join(d, "long.json")
                    with open(p, encoding="utf-8") as f:
                        rows = json.load(f)
                    put(d, "long.json", [{**x, "first": None} for x in rows])
                got = score.drain(d)
                return got["blamed"], got["undecided"]
        cut, whole = (30, False), (60, True)
        # It held two and finished both, so the one that was cut was not among them.
        self.assertEqual(drained(2, 2, cut, whole, whole), (1, 0))
        # It finished one of its two, so the cut one may have been its own.
        self.assertEqual(drained(2, 1, cut, whole, whole), (0, 1))
        self.assertEqual(drained(2, 1, cut, cut, whole), (1, 1))
        self.assertEqual(drained(1, 1, cut, whole, whole, waiting=1), (0, 1))
        # Before its first token a request can have been on its way to either engine or to none.
        self.assertEqual(drained(2, 2, cut, whole, whole, first=False), (0, 1))
        self.assertEqual(drained(2, 2, (85.4, False), whole, whole), (0, 0))
        # Closer to the bound than the clocks agree, it is neither blamed nor passed over.
        self.assertEqual(drained(2, 2, (84, False), whole, whole), (0, 1))
        self.assertEqual(drained(2, 2, (82.9, False), whole, whole), (1, 0))

    def test_a_stream_that_reached_the_engine_that_stays_after_its_reading_does_not_hide_one_that_broke_there(self):
        # It held one, which broke, and took one more that finished, so nobody can say where the cut one ran.
        # Mutation that turns this red: count only what the reading says it held.
        at = T0 + 10
        with tempfile.TemporaryDirectory() as t:
            d = os.path.join(t, "drain")
            make_drain(d, ((30, False), (60, True), (60, True)))
            p = os.path.join(d, "long.json")
            with open(p, encoding="utf-8") as f:
                rows = json.load(f)
            put(d, "long.json", [*rows[:-1], {**rows[-1], "first": at - 0.5}])
            got = score.drain(d)
            self.assertEqual((got["blamed"], got["undecided"]), (0, 1))

    def test_a_drain_without_a_reading_of_the_engine_that_stays_is_no_result(self):
        with tempfile.TemporaryDirectory() as t:
            d = os.path.join(t, "drain")
            make_drain(d, ((20, True), (60, True)))
            kept = os.path.join(d, "watch.jsonl")
            self.rewrite(kept, lambda w: {**w, "pods": {**w["pods"], "late-third": {"deleted": None, "grace": None}}} if "pods" in w else w)
            with self.assertRaisesRegex(score.NoResult, "one engine was expected to"):
                score.drain(d)
            self.rewrite(kept, lambda w: {**w, "pods": {k: v for k, v in w["pods"].items() if k != "late-third"}} if "pods" in w else w)
            self.rewrite(os.path.join(d, "client.jsonl"), lambda c: {k: v for k, v in c.items() if k != "waiting"})
            with self.assertRaisesRegex(score.NoResult, "the engine that stays held"):
                score.drain(d)

    def test_a_drain_whose_recording_was_cut_is_no_result(self):
        # Mutation that turns this red: read either recording without looking for its last line.
        for name in ("watch.jsonl", "client.jsonl"):
            with self.subTest(name), tempfile.TemporaryDirectory() as t:
                d = os.path.join(t, "drain")
                make_drain(d, ((20, True), (60, True)))
                score.drain(d)
                p = os.path.join(d, name)
                with open(p, encoding="utf-8") as f:
                    rows = f.readlines()
                with open(p, "w", encoding="utf-8") as f:
                    f.writelines(rows[:-1])
                with self.assertRaisesRegex(score.NoResult, f"drain: {name} was cut"):
                    score.drain(d)

    def test_what_the_engine_that_stays_held_and_finished_comes_from_one_reading(self):
        # It held two before the removal and finished one of them by the next reading, so the cut stream was not its own.
        at = T0 + 10
        with tempfile.TemporaryDirectory() as t:
            d = os.path.join(t, "drain")
            make_drain(d, ((30, False), (60, True), (60, True)))
            old = {at - 1: (2, 0), at + 1: (1, 1), at + 190: (0, 2)}
            self.rewrite(os.path.join(d, "client.jsonl"), lambda c: {**c, "running": old[c["t"]][0], "finished": old[c["t"]][1]} if c.get("pod") == "late-old" else c)
            got = score.drain(d)
            self.assertEqual((got["blamed"], got["undecided"]), (1, 0))

    def test_a_count_read_while_the_engine_that_stays_still_works_is_no_result(self):
        # Its one stream would finish after the last reading, and would hide that the cut one was on the removed engine.
        at = T0 + 10
        for key in ("running", "waiting"):
            with tempfile.TemporaryDirectory() as t:
                d = os.path.join(t, "drain")
                make_drain(d, ((30, False), (60, True), (60, True)))
                old = {at - 1: (1, 0), at + 1: (1, 0), at + 190: (0, 0)}
                self.rewrite(os.path.join(d, "client.jsonl"), lambda c: {**c, "running": old[c["t"]][0], "finished": old[c["t"]][1], **({key: 1} if c["t"] == at + 190 else {})} if c.get("pod") == "late-old" else c)
                with self.assertRaisesRegex(score.NoResult, "still at work"):
                    score.drain(d)

    def test_a_stream_this_engine_dropped_right_after_the_removal_is_not_blamed_on_the_other(self):
        at = T0 + 10
        with tempfile.TemporaryDirectory() as t:
            d = os.path.join(t, "drain")
            make_drain(d, ((0.05, False), (60, True), (60, True)))
            old = {at - 1: (2, 0), at + 0.1: (1, 0), at + 1: (1, 0), at + 190: (0, 1)}
            self.rewrite(os.path.join(d, "client.jsonl"), lambda c: {**c, "running": old[c["t"]][0], "finished": old[c["t"]][1]} if c.get("pod") == "late-old" else c)
            with open(os.path.join(d, "client.jsonl"), "a", encoding="utf-8") as f:
                f.write(json.dumps({"t": at + 0.1, "pod": "late-old", "running": 1, "waiting": 0, "finished": 0}) + "\n" + json.dumps({"t": at + 200, "end": True}) + "\n")
            got = score.drain(d)
            self.assertEqual((got["blamed"], got["undecided"]), (0, 1))

    def test_a_cut_is_placed_only_with_the_finished_streams_read_from_the_removal_to_it(self):
        at = T0 + 10
        for kept in (lambda c: c["t"] < at, lambda c: c["t"] < at + 2):
            with tempfile.TemporaryDirectory() as t:
                d = os.path.join(t, "drain")
                make_drain(d, ((30, False), (60, True), (60, True)))
                self.rewrite(os.path.join(d, "client.jsonl"), lambda c: c if kept(c) or c.get("pod") != "late-old" else {k: v for k, v in c.items() if k != "finished"})
                with self.assertRaisesRegex(score.NoResult, "were not read from the removal to the last cut"):
                    score.drain(d)

    def rewrite(self, path, change):
        with open(path, encoding="utf-8") as f:
            rows = [change(json.loads(x)) for x in f]
        os.remove(path)
        jsonl(os.path.dirname(path), os.path.basename(path), rows)

    def test_each_part_of_each_prediction_can_be_refuted_alone(self):
        plan = cells.make_plan({"kv_usage": [0.031]}, starts_rows())
        drained = {"running": 9, "on_removed": 6, "cut": 1, "given_up": 0, "blamed": 0, "undecided": 0, "cut_after_s": [85.2], "bound_s": 85}

        def judged(change=lambda c: None, starts=None, as_=False, blamed=0, unplaced=0):
            got = []
            for c in plan["cells"]:
                r = {"rep": c["rep"], "length": c["length"], "arm": c["arm"], "missed_share": MISSED[c["length"]][c["arm"]], "undecided_after_removal": 0, "gpu_s": {"fixed-1": 300, "fixed-2": 600}.get(c["arm"], 560), "start": {"phases": {"trigger": [0, 8]}}}
                change(r)
                got.append(r)
            return [n for n, holds, _ in score.predictions(got, starts or starts_rows(), plan, {**drained, "blamed": blamed, "undecided": unplaced}) if holds is as_]

        def when(length, arm, **values):
            return lambda r: r.update(values) if (r["length"], r["arm"]) == (length, arm) else None

        self.assertEqual(judged(), [])
        self.assertEqual(judged(when("equal", "queue", missed_share=0.72)), [1])
        self.assertEqual(judged(when("short", "queue-kv", missed_share=0.76)), [1, 3])
        self.assertEqual(judged(lambda r: r.update(missed_share=0.76) if r["length"] == "short" and r["arm"].startswith("queue") else None), [1])
        self.assertEqual(judged(when("short", "queue-kv", gpu_s=350)), [1])
        self.assertEqual(judged(lambda r: r.update(missed_share=0.80) if r["length"] == "long" and r["arm"].startswith("queue") else None), [2])
        self.assertEqual(judged(lambda r: r.update(missed_share=0.29) if r["length"] == "long" and r["arm"].startswith("queue") else None), [2])
        self.assertEqual(judged(when("long", "queue-kv", missed_share=0.50)), [3])
        self.assertEqual(judged(when("short", "queue-kv", start={"phases": {"trigger": [0, 19]}})), [3])
        self.assertEqual(judged(blamed=1), [4])
        # One nobody can place leaves "none" unknown and refutes nothing, and it hides no stream that was cut.
        self.assertEqual((judged(when("long", "queue-kv", undecided_after_removal=1)), judged(when("long", "queue-kv", undecided_after_removal=1), as_=None)), ([], [4]))
        self.assertEqual(judged(when("long", "queue-kv", undecided_after_removal=1), blamed=1), [4])
        self.assertEqual((judged(unplaced=1), judged(unplaced=1, as_=None)), ([], [4]))
        quick = [{**s, "phases": {**s["phases"], "image": [100, 150]}} if s["kind"] == "node" else s for s in starts_rows()]
        self.assertEqual(judged(starts=quick), [5])
        # An image that was on the new node already takes nothing from the time its node took.
        there = [{**s, "phases": {"trigger": [0, 8], "node": [8, 300]}} if s["kind"] == "node" else s for s in starts_rows()]
        self.assertEqual(judged(starts=there), [])
        self.assertEqual(judged(starts=[{**s, "start_s": 100} if s["kind"] == "download" else s for s in starts_rows()]), [5])

    def test_only_a_stream_without_its_end_was_cut_by_the_drain(self):
        def drained(**row):
            with tempfile.TemporaryDirectory() as t:
                d = os.path.join(t, "drain")
                make_drain(d, ((20, True), (60, True), (150, True)))
                p = os.path.join(d, "long.json")
                with open(p, encoding="utf-8") as f:
                    rows = json.load(f)
                rows[0].update(row)
                with open(p, "w", encoding="utf-8") as f:
                    json.dump(rows, f)
                got = score.drain(d)
                return got["cut"], got["given_up"], got["cut_after_s"]
        self.assertEqual(drained(finish="stop"), (0, 0, []))
        self.assertEqual(drained(done=False, finish="length"), (1, 0, [20.0]))
        self.assertEqual(drained(error="engine died"), (1, 0, [20.0]))
        self.assertEqual(drained(done=False, finish=None, error="TimeoutError: timed out"), (0, 1, []))

    def test_a_burst_that_one_engine_holds_or_two_do_not_is_no_result(self):
        code, out = self.study(self.make(r2_equal_fixed_1={"missed": 0.1}))
        self.assertEqual(code, 2, out)
        self.assertIn("no result: r2-equal-fixed-1", out)

    def test_a_plan_that_does_not_follow_from_its_measurements_is_no_result(self):
        run = self.make()
        with open(os.path.join(run, "plan.json"), encoding="utf-8") as f:
            plan = json.load(f)
        plan["kv_target"] += 1
        put(run, "plan.json", plan)
        code, out = self.study(run)
        self.assertEqual((code, "does not follow" in out), (2, True))

    def test_a_missing_cell_is_no_result(self):
        run = self.make()
        os.rename(os.path.join(run, "cells", "r3-long-queue"), os.path.join(run, "gone"))
        code, out = self.study(run)
        self.assertEqual((code, "no result: r3-long-queue" in out), (2, True))

    def test_a_drain_check_that_tested_nothing_is_no_result(self):
        run = self.make()
        jsonl(os.path.join(run, "drain"), "client.jsonl", [{"t": T0 + 9, "pod": "late-two", "running": 0}, {"t": T0 + 99, "end": True}])
        code, out = self.study(run)
        self.assertEqual((code, "tested nothing" in out), (2, True))


class OneCell(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.plan = json.loads(json.dumps(cells.make_plan({"kv_usage": [0.031]}, starts_rows())))

    def cell(self, name, change=None, **kw):
        c = next(x for x in self.plan["cells"] if x["id"] == name)
        d = os.path.join(self.tmp.name, name)
        kw.setdefault("missed", 0.5)
        make_cell(d, c, self.plan["kv_target"], **kw)
        if change:
            change(d)
        return score.score_cell(d, self.plan)

    def rows(self, d, name, f):
        with open(os.path.join(d, name), encoding="utf-8") as g:
            rows = [json.loads(x) for x in g]
        jsonl(d, name, [r for r in (f(r) for r in rows) if r is not None])

    def refused(self, why, name, change=None, **kw):
        with self.assertRaises(score.NoResult) as e:
            self.cell(name, change, **kw)
        self.assertIn(why, str(e.exception))

    def test_a_scaled_cell_says_when_its_engine_came_and_whether_the_burst_was_over(self):
        s = self.cell("r1-short-queue")
        self.assertTrue(s["ready_after_burst"])
        self.assertAlmostEqual(s["start"]["start_s"], 125, delta=1)
        self.assertEqual((s["removed_s"], s["removed_in_burst"], s["broken_after_removal"]), (205, False, 0))
        self.assertFalse(self.cell("r1-long-queue", removed_s=300)["ready_after_burst"])

    def test_the_added_engines_share_counts_from_zero_and_without_the_clients_question(self):
        def readings(*new):
            """Only these readings of the added engine, as (seconds after the burst began, count)."""
            def change(d):
                self.rows(d, "client.jsonl", lambda r: None if r.get("pod") == "late-new" and "served" in r else r)
                with open(os.path.join(d, "client.jsonl"), encoding="utf-8") as f:
                    rows = [json.loads(x) for x in f]
                jsonl(d, "client.jsonl", [{"t": ORIGIN + 30 + t, "pod": "late-new", "served": n} for t, n in new] + rows)
            return change
        # The burst is 125 s, in which the first engine finishes 6250.
        n = "r{}-equal-queue"
        # It was Ready 2 s before the end and read once, when it had finished 250 and the question.
        self.assertEqual(self.cell(n.format(1), readings((124.5, 251)), start_s=123)["served_by_added"], round(250 / 6500, 3))
        # Its only reading near the end came a moment after it.
        self.assertEqual(self.cell(n.format(2), readings((126, 251)), start_s=123)["served_by_added"], round(250 / 6500, 3))
        # Read and idle is a zero, and so is an engine that was not Ready before the burst was over.
        self.assertEqual(self.cell(n.format(3), readings((124.5, 1)), start_s=123)["served_by_added"], 0)
        self.assertEqual(self.cell("r1-short-queue", readings())["served_by_added"], 0)

    def test_a_counter_nobody_read_is_no_result_and_not_a_zero(self):
        def without(pod, a, b):
            return lambda d: self.rows(d, "client.jsonl", lambda r: None if r.get("pod") == pod and "served" in r and a <= r["t"] - ORIGIN - 30 <= b else r)
        self.refused("nobody read the counter of engine late-new", "r1-equal-queue", without("late-new", -99, 999), start_s=115)
        # Its last reading before the hole would leave out what it served since.
        self.refused("nobody read the counter of engine late-new", "r1-long-queue", without("late-new", 300, 999), removed_s=435)
        self.refused("nobody read the counter of engine late-old", "r2-equal-queue", without("late-old", -99, 60), start_s=115)
        self.refused("nobody read the counter of engine late-two", "r1-short-fixed-2", without("late-two", -99, 999), missed=0.0)
        self.refused("no engine's counter grew", "r2-short-queue", lambda d: self.rows(d, "client.jsonl", lambda r: {**r, "served": 0} if "served" in r else r))
        self.refused("fell from", "r3-short-queue", lambda d: self.rows(d, "client.jsonl", lambda r: {**r, "served": -r["served"]} if "served" in r else r))

    def test_a_removal_or_a_state_nobody_saw_is_no_result(self):
        def pods(f):
            return lambda d: self.rows(d, "watch.jsonl", lambda r: (f(r), r)[1] if "pods" in r else r)
        self.refused("being removed and gone", "r1-short-queue", lambda d: self.rows(d, "watch.jsonl", lambda r: None if "pods" in r and r["t"] >= ORIGIN + 335 else r),
                     removed_s=310)
        self.refused("being removed and gone", "r2-short-queue", lambda d: self.rows(d, "watch.jsonl", lambda r: None if "pods" in r and r["t"] >= ORIGIN + 350 else r),
                     removed_s=310)
        self.refused("nobody saw it being removed", "r3-short-queue", pods(lambda r: [p.update(deleted=None) for p in r["pods"].values()]))
        self.refused("did not say whether it read the signals", "r1-equal-queue", pods(lambda r: r.update(active=None)))

    def test_an_engine_that_left_in_the_burst_is_counted_until_it_left(self):
        s = self.cell("r1-long-queue", removed_s=200)
        # Ready at 125 s and gone at 262 s, at the first engine's pace, against 375 s of that one.
        self.assertAlmostEqual(s["served_by_added"], 137 / (137 + 375), delta=0.005)

        def silent(idle, stop):
            def f(r):
                at = r["t"] - ORIGIN - 30
                if r.get("pod") != "late-new" or "served" not in r or at < 240:
                    return r
                return {**r, "running": 0 if idle else 5} if at < stop else None
            return lambda d: self.rows(d, "client.jsonl", f)
        # Its counter was not read for its last 6 s, which matters only when it still had something to finish.
        self.assertGreater(self.cell("r2-long-queue", silent(True, 256), removed_s=200)["served_by_added"], 0.2)
        self.refused("nobody read the counter of engine late-new", "r3-long-queue", silent(False, 256), removed_s=200)

    def test_an_engine_not_read_to_the_end_of_its_drain_has_no_final_count(self):
        # Idle in the middle of its drain, when requests could still reach it, and not read from then on.
        def stops(d):
            self.rows(d, "client.jsonl", lambda r: r if r.get("pod") != "late-new" or "served" not in r or r["t"] < ORIGIN + 30 + 240
                      else {**r, "running": 0} if r["t"] < ORIGIN + 30 + 250 else None)
        self.refused("nobody read the counter of engine late-new", "r1-long-queue", stops, removed_s=200)

    def test_a_wrong_answer_of_any_engine_is_no_result(self):
        def lie(pod):
            def change(d):
                with open(os.path.join(d, "client.jsonl"), encoding="utf-8") as f:
                    rows = [json.loads(x) for x in f]
                jsonl(d, "client.jsonl", [{"t": ORIGIN + 60, "pod": pod, "asked": ORIGIN + 59, "answer": "Lyon", "right": False}, *rows])
            return change
        self.refused("engine late-new answered 'Lyon'", "r1-short-queue", lie("late-new"))
        self.refused("engine late-old answered 'Lyon'", "r1-short-fixed-1", lie("late-old"))

    def test_a_request_refused_before_the_removal_is_not_blamed_on_it(self):
        def lose(at):
            def f(r):
                # As the sender records a refusal: no stream and no end of one, only when the call returned.
                if r["tenant"] == "tail" and r["scheduledOffsetMs"] == (30 + at) * 1000:
                    r.update(disposition="http-error", httpStatus=502, streamTerminated=False, returnedUnixNanos=int((ORIGIN + 30 + at) * 1e9))
                    del r["endUnixNanos"]
                return r
            return lambda d: self.rows(os.path.join(d, "load"), "raw.jsonl", f)
        s = self.cell("r1-short-queue", lose(100))
        self.assertEqual((s["refused"], s["broken_after_removal"]), (1, 0))
        s = self.cell("r2-short-queue", lose(210))
        # Sent while the engine was leaving, so either one can have refused it.
        self.assertEqual((s["refused"], s["broken_after_removal"], s["undecided_after_removal"], s["broken_once_gone"]), (1, 1, 1, 0))
        # Sent before the removal and refused after it, on its way to either one.
        s = self.cell("r1-equal-queue", self.end(30 + 204, disposition="http-error", httpStatus=502, streamTerminated=False, endUnixNanos=int((ORIGIN + 30 + 207) * 1e9)))
        self.assertEqual((s["refused"], s["broken_after_removal"], s["undecided_after_removal"]), (1, 1, 1))
        # The gateway's own limit is no engine's doing.
        s = self.cell("r1-long-queue", self.end(30 + 204, disposition="http-error", httpStatus=429, streamTerminated=False, endUnixNanos=int((ORIGIN + 30 + 207) * 1e9)))
        self.assertEqual((s["refused"], s["broken_after_removal"], s["undecided_after_removal"]), (1, 0, 0))
        # Sent when the removed engine had been gone for eight seconds, so nothing of it was left to refuse.
        s = self.cell("r3-short-queue", lose(210), removed_s=140)
        self.assertEqual((s["refused"], s["broken_after_removal"], s["broken_once_gone"]), (1, 0, 1))

    def test_an_engine_taken_away_during_the_burst_is_named(self):
        self.assertTrue(self.cell("r1-long-queue", removed_s=300)["removed_in_burst"])

    def test_a_late_scale_down_is_charged_past_the_end_of_the_load(self):
        early, late = self.cell("r1-short-queue", removed_s=205)["gpu_s"], self.cell("r2-short-queue", removed_s=305)["gpu_s"]
        self.assertAlmostEqual(late - early, 100, delta=1)

    def test_the_added_capacity_costs_the_same_whichever_engine_is_removed(self):
        def swap(d):
            kept = {}

            def pods(r):
                if "pods" not in r:
                    return r
                old, new = r["pods"].get("late-old"), r["pods"].get("late-new")
                if new and not new["deleted"]:
                    kept.update(new)
                elif kept:
                    # From the removal on, the old engine leaves in the added one's place and the added one stays.
                    r["pods"] = {"late-new": dict(kept), **({"late-old": {**old, "deleted": new["deleted"], "grace": new["grace"]}} if new else {})}
                return r
            self.rows(d, "watch.jsonl", pods)
        added, old = self.cell("r1-short-queue", removed_s=305), self.cell("r2-short-queue", swap, removed_s=305)
        self.assertAlmostEqual(old["gpu_s"], added["gpu_s"], delta=1)

    def test_a_stream_cut_after_the_removal_is_counted_and_one_before_is_not_blamed_on_it(self):
        s = self.cell("r1-short-queue", self.end(30 + 204, disposition="unterminated", streamTerminated=False, finishReason="", endUnixNanos=int((ORIGIN + 30 + 207) * 1e9)))
        self.assertEqual((s["cut"], s["broken_after_removal"]), (1, 1))
        s = self.cell("r3-short-queue", cut_at=30 + 210)
        self.assertEqual((s["cut"], s["broken_after_removal"], s["undecided_after_removal"]), (1, 1, 1))
        s = self.cell("r2-short-queue", cut_at=30 + 100)
        self.assertEqual((s["cut"], s["broken_after_removal"]), (1, 0))

    def end(self, at, **row):
        """The first stream due from a moment on ends as row says."""
        def change(d):
            left = [1]

            def f(r):
                if left and r["scheduledOffsetMs"] >= 1e3 * at:
                    left.clear()
                    r.update(row)
                return r
            self.rows(d, os.path.join("load", "raw.jsonl"), f)
        return change

    def test_a_whole_stream_with_the_wrong_tokens_is_a_miss_and_no_break(self):
        clean = self.cell("r1-short-queue", missed=0.0)
        s = self.cell("r2-short-queue", self.end(30 + 210, engineOutputTokens=127), missed=0.0)
        self.assertEqual((s["cut"], s["broken_after_removal"], s["missed"]), (0, 0, clean["missed"] + 1))

    def test_a_stream_its_client_gave_up_on_is_undecided_only_if_it_ran_at_the_removal(self):
        gave_up = {"disposition": "unterminated", "streamTerminated": False, "errorKind": "timeout"}
        for name, at, want in (("r1-short-queue", 200, 1), ("r2-short-queue", 100, 0), ("r3-short-queue", 210, 0)):
            s = self.cell(name, self.end(30 + at, **gave_up))
            self.assertEqual((s["broken_after_removal"], s["undecided_after_removal"]), (0, want), name)

    def test_a_client_gives_up_a_timeout_after_its_send_and_not_after_its_first_token(self):
        # Sent 65 s before the removal with its first token 50 s later, so its 60 s were over before the removal.
        sent = 30 + 140
        clock = {"intendedNanos": sent * 10**9, "sendNanos": sent * 10**9, "firstContentNanos": (sent + 50) * 10**9}
        s = self.cell("r1-short-queue", self.end(sent, disposition="unterminated", streamTerminated=False, errorKind="timeout", clock=clock))
        self.assertEqual(s["undecided_after_removal"], 0)

    def test_an_engine_that_never_answered_is_no_result_in_any_arm(self):
        for name, pod in (("r1-short-fixed-1", "late-old"), ("r1-short-fixed-2", "late-two"), ("r1-short-queue", "late-new")):
            self.refused("never gave the right answer", name, lambda d, pod=pod: self.rows(d, "client.jsonl", lambda r: None if r.get("pod") == pod and "answer" in r else r))

    def test_a_removed_engine_is_read_at_its_last_look_and_not_at_an_earlier_idle_one(self):
        def once_idle(d):
            quiet = ORIGIN + 30 + 205
            self.rows(d, "client.jsonl", lambda r: {**r, "running": 0} if r.get("pod") == "late-new" and quiet + 2 <= r["t"] < quiet + 3 else r)
        plain, late = self.cell("r1-long-queue", removed_s=205), self.cell("r2-long-queue", once_idle, removed_s=205)
        self.assertAlmostEqual(late["served_by_added"], plain["served_by_added"], delta=0.005)

    def test_two_removals_are_no_result(self):
        def both(d):
            def f(r):
                if "pods" in r and r["t"] > ORIGIN + 30 + 300:
                    r["pods"].pop("late-old", None)
                elif "pods" in r and r["t"] > ORIGIN + 30 + 280:
                    r["pods"]["late-old"].update(deleted=utc(ORIGIN + 30 + 370), grace=90)
                return r
            self.rows(d, "watch.jsonl", f)
        self.refused("2 engines were removed", "r1-long-queue", both, removed_s=205)

    def test_the_wait_counts_from_when_a_request_was_due(self):
        def slip(d):
            def f(r):
                # Sent 0.09 s late and answered 1.95 s after that: in time by its send, and not by when it was due.
                c = r["clock"]
                if r["tenant"] == "burst":
                    c["sendNanos"] = c["intendedNanos"] + 90 * 10**6
                    c["firstContentNanos"] = c["sendNanos"] + 1950 * 10**6
                return r
            self.rows(os.path.join(d, "load"), "raw.jsonl", f)
        self.assertEqual(self.cell("r1-short-fixed-1", slip, missed=0.0)["missed"], 720)

    def test_what_is_no_result(self):
        n = "r1-equal-queue"
        self.refused("started as 'download'", n, download=20)
        self.refused("bursts were sized for", "r2-equal-queue", start_s=200)
        self.refused("never gave the right answer", "r3-equal-queue", lambda d: self.rows(d, "client.jsonl", lambda r: None if "right" in r else r))
        self.refused("not one that two engines hold and one does not", "r2-long-fixed-1", missed=0.1)
        self.refused("not one that two engines hold and one does not", "r2-long-fixed-2", missed=0.1)
        self.refused("restarted", "r1-short-queue", lambda d: self.rows(d, "watch.jsonl", lambda r: (r["pods"]["late-old"].update(restarts=1), r)[1] if "pods" in r else r))
        self.refused("nobody read the cluster", "r2-short-queue", lambda d: self.rows(d, "watch.jsonl", lambda r: None if ORIGIN + 40 < r["t"] < ORIGIN + 47 else r))
        self.refused("was cut", "r3-short-queue", lambda d: self.rows(d, "client.jsonl", lambda r: None if r.get("end") else r))
        self.refused("were sent late", "r1-long-queue", lambda d: self.rows(
            os.path.join(d, "load"), "raw.jsonl", lambda r: (r["clock"].update(sendNanos=r["clock"]["intendedNanos"] + 2 * 10**8), r)[1]), removed_s=435)
        self.refused("requests were not spread", "r1-short-fixed-2", served=(0.8, 0.2))
        self.refused("not the plan's", "r2-short-fixed-1", lambda d: put(d, "cell.json", {**json.loads(score.read(d, "cell.json")), "spec": {}}))
        self.refused("not the one in the plan", "r3-short-fixed-1", lambda d: put(d, "cell.json", {**json.loads(score.read(d, "cell.json")), "burst_s": 1}))
        self.refused("engines of a fixed arm changed", "r1-equal-fixed-1", lambda d: self.rows(
            d, "watch.jsonl", lambda r: (r["pods"].update(more={**r["pods"]["late-old"], "ready": None}), r)[1] if "pods" in r else r))
        self.refused("were Ready when the burst began", "r1-equal-fixed-2", lambda d: self.rows(
            d, "watch.jsonl", lambda r: (r["pods"].pop("late-two"), r)[1] if "pods" in r else r))
        self.refused("and not what the cell asked for", "r2-equal-fixed-1", lambda d: put(
            os.path.join(d, "load"), "meta.json", {**json.loads(score.read(os.path.join(d, "load"), "meta.json")), "seed": 1}))

    def test_the_calibration_is_refused_when_one_engine_does_not_hold_its_rate(self):
        segs = "base:2:30,burst:7:180,tail:2:20"
        c = {"id": "calibration", "arm": "fixed-1", "segments": segs, "seed": 1}
        d = os.path.join(self.tmp.name, "calibration")
        make_cell(d, c, 100, 0.0)
        self.assertEqual(score.score_calibration(d)["kv_target"], 4)
        e = os.path.join(self.tmp.name, "calibration2")
        make_cell(e, {**c, "id": "calibration2"}, 100, 0.05)
        with self.assertRaises(score.NoResult):
            score.score_calibration(e)

    def test_a_start_that_was_not_the_kind_prepared_is_refused(self):
        segs = "base:2:30,burst:12:40,tail:2:60"
        for kind, download, ok in (("disk", None, True), ("download", 20, True), ("disk", 20, False), ("node", None, False)):
            d = os.path.join(self.tmp.name, f"start-{kind}-{download}")
            make_cell(d, {"id": "s", "rep": 1, "kind": kind, "arm": "queue", "segments": segs, "seed": 1}, 100, 0.2, download=download)
            if ok:
                self.assertEqual(score.score_start(d)["kind"], kind)
            else:
                with self.assertRaises(score.NoResult):
                    score.score_start(d)


class CellHeads(unittest.TestCase):
    def test_every_call_of_the_runner_writes_a_cell_head(self):
        """The last call runs after all cells, so one that fails would lose a whole paid run."""
        with open(os.path.join(HERE, "run.sh"), encoding="utf-8") as f:
            text = f.read()
        function = text[text.index("head_json() {"):]
        function = function[:function.index("\n}\n") + 3]
        calls = [line.strip() for line in text.splitlines() if line.strip().startswith("head_json ")]
        self.assertEqual(len(calls), 4, calls)
        for call in calls:
            with self.subTest(call=call), tempfile.TemporaryDirectory() as d:
                script = f"""spec() {{ echo '{{"arm": "'"$1"'"}}'; }}
{function}
one() {{ {call}
}}
one '{{"id": "a", "arm": "queue"}}'"""
                env = {**os.environ, "d": d, "id": "a", "arm": "queue", "segs": "base:2:30", "rep": "1", "kind": "short", "seed": "7", "REHEARSAL": "0"}
                r = subprocess.run(["bash", "-euc", script], env=env, capture_output=True, text=True)
                self.assertEqual(r.returncode, 0, r.stderr[-300:])
                with open(os.path.join(d, "cell.json"), encoding="utf-8") as f:
                    head = json.load(f)
                self.assertIn("id", head)
                self.assertIn("arm", head["spec"])
                self.assertIs(head["rehearsal"], False)


class Watching(unittest.TestCase):
    def test_the_observer_keeps_what_the_scorer_reads(self):
        p = pod("late-new", "n2", T0, T0, T0 + 2, T0 + 100)
        p["metadata"].update(deletionTimestamp=utc(T0 + 300), deletionGracePeriodSeconds=90)
        waiting = pod("late-wait", None, T0, T0, T0, T0)
        waiting["status"] = {"conditions": [{"type": "PodScheduled", "status": "False", "reason": "Unschedulable", "lastTransitionTime": utc(T0)}]}
        r = observe.row([p, waiting, {"kind": "Node", "metadata": {"name": "n2", "creationTimestamp": utc(T0)}, "status": {"allocatable": {"nvidia.com/gpu": "1"}}},
                         {"kind": "Deployment", "metadata": {"name": "late"}, "spec": {"replicas": 2}},
                         {"kind": "InferenceDeployment", "metadata": {"name": "late"}, "status": {"conditions": [{"type": "ScalingActive", "status": "True", "reason": "SignalsRead"}]}}])
        self.assertEqual((r["pods"]["late-new"]["deleted"], r["pods"]["late-new"]["grace"], r["replicas"], r["active"]), (utc(T0 + 300), 90, 2, "SignalsRead"))
        self.assertTrue(r["pods"]["late-wait"]["unschedulable"])
        self.assertIsNone(r["pods"]["late-wait"]["scheduled"])

    def test_the_stub_s_own_count_of_finished_requests_is_read_and_the_one_it_began_is_not(self):
        self.assertEqual(client.gauges("vllm:request_success_total 6\nstub:requests_finished_total 4\n"), {"served": 6, "finished": 4})
        self.assertNotIn("finished", client.gauges("vllm:request_success_total 6\n"))

    def test_the_client_reads_each_engine_and_asks_until_the_answer_is_right(self):
        asked = []

        class Engine(BaseHTTPRequestHandler):
            def log_message(self, *a):
                pass

            def do_GET(self):
                self.send_response(200)
                self.end_headers()
                self.wfile.write(b'# TYPE x gauge\nvllm:num_requests_waiting{engine="0",model_name="m"} 7.0\nvllm:num_requests_running{engine="0"} 3.0\n'
                                 b'vllm:kv_cache_usage_perc{engine="0"} 0.25\nvllm:request_success_total{finished_reason="stop"} 1.0\n'
                                 b'vllm:request_success_total{finished_reason="length"} 4.0\n'
                                 b'vllm:request_success_total{finished_reason="abort"} 2.0\n')

            def do_POST(self):
                self.rfile.read(int(self.headers["Content-Length"]))
                asked.append(1)
                self.send_response(503 if len(asked) == 1 else 200)
                self.end_headers()
                if len(asked) == 1:
                    return
                word = "London" if len(asked) == 2 else "Paris"
                self.wfile.write(b'data: {"choices":[{"delta":{"role":"assistant","content":""}}]}\n\n')
                self.wfile.write(b'data: {"choices":[{"delta":{"content":"%s"}}]}\n\ndata: [DONE]\n\n' % word.encode())

        srv = ThreadingHTTPServer(("127.0.0.1", 0), Engine)
        threading.Thread(target=srv.serve_forever, daemon=True).start()
        self.addCleanup(srv.server_close)
        self.addCleanup(srv.shutdown)
        with tempfile.TemporaryDirectory() as d:
            engines, out, stop = (os.path.join(d, x) for x in ("engines", "out", "stop"))
            put(d, "engines", f"p 127.0.0.1:{srv.server_port}\nhalf 127.0.0.1:1")
            t = threading.Thread(target=client.watch, args=(engines, out, stop, "m", "Paris"))
            t.start()
            t.join(3)
            put(d, "stop", "")
            t.join(5)
            with open(out, encoding="utf-8") as f:
                rows = [json.loads(x) for x in f]
        self.assertEqual([r["answer"] for r in rows if "answer" in r], ["London", "Paris"])
        self.assertEqual(len(asked), 3)
        reading = next(r for r in rows if "running" in r)
        self.assertEqual((reading["running"], reading["waiting"], reading["kv"], reading["served"], reading["finished"]), (3, 7, 0.25, 7, 5))
        # A line without its end is one still being written.
        self.assertFalse([r for r in rows if r.get("pod") == "half"])
        self.assertTrue(rows[-1]["end"])

    def test_the_first_token_of_a_stream_is_its_first_content_and_not_its_opening_chunk(self):
        sent = []

        class Gateway(BaseHTTPRequestHandler):
            def log_message(self, *a):
                pass

            def do_POST(self):
                asked = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
                self.send_response(200)
                self.end_headers()
                self.wfile.write(b'data: {"choices":[{"delta":{"role":"assistant","content":""}}]}\n\n')
                self.wfile.flush()
                time.sleep(0.3)
                if asked["max_tokens"] == 2:
                    sent.append(time.time())
                    self.wfile.write(b'data: {"choices":[{"delta":{"content":"1"},"finish_reason":"length"}]}\n\ndata: [DONE]\n\n')

        srv = ThreadingHTTPServer(("127.0.0.1", 0), Gateway)
        threading.Thread(target=srv.serve_forever, daemon=True).start()
        self.addCleanup(srv.server_close)
        self.addCleanup(srv.shutdown)
        with tempfile.TemporaryDirectory() as d:
            put(d, "key", "k")
            client.long(f"http://127.0.0.1:{srv.server_port}", "m", os.path.join(d, "key"), os.path.join(d, "out"), [2, 9])
            with open(os.path.join(d, "out"), encoding="utf-8") as f:
                whole, cut = json.load(f)
        self.assertGreaterEqual(whole["first"], sent[0])
        self.assertEqual((whole["done"], whole["finish"], whole["chunks"]), (True, "length", 2))
        # It was cut after its opening chunk, so it never had a token.
        self.assertEqual((cut["first"], cut["done"], cut["chunks"]), (None, False, 1))

    def test_only_a_missing_engine_counts_as_routed(self):
        said = []

        class Gateway(BaseHTTPRequestHandler):
            def log_message(self, *a):
                pass

            def do_POST(self):
                self.rfile.read(int(self.headers["Content-Length"]))
                code, text = said[-1]
                self.send_response(code)
                self.end_headers()
                self.wfile.write(text.encode())

        srv = ThreadingHTTPServer(("127.0.0.1", 0), Gateway)
        threading.Thread(target=srv.serve_forever, daemon=True).start()
        self.addCleanup(srv.server_close)
        self.addCleanup(srv.shutdown)
        with tempfile.TemporaryDirectory() as d:
            put(d, "key", "k")

            def routed(code, text, rehearsal="0"):
                said.append((code, text))
                return client.route(f"http://127.0.0.1:{srv.server_port}", "m", os.path.join(d, "key"), rehearsal) is None

            self.assertTrue(routed(502, client.UNREACHED))
            self.assertFalse(routed(502, "the policy could not be read"))
            self.assertFalse(routed(401, "unknown key"))
            self.assertFalse(routed(200, "{}"))
            self.assertTrue(routed(200, "{}", "1"))
        with open(os.path.join(HERE, "..", "..", "internal", "gateway", "proxy.go"), encoding="utf-8") as f:
            self.assertIn(f'"{client.UNREACHED}"', f.read())


if __name__ == "__main__":
    unittest.main()
