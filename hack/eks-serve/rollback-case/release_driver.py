"""The rollback study's release driver: one trial of one arm, from baseline traffic to sustained recovery.

    python3 release_driver.py trial --arm T|K --out DIR --url http://engine:8000 --model NAME [arm options] [timings]
    python3 release_driver.py calibrate --url URL --model NAME --out FILE --rounds 3
    python3 release_driver.py annotate --trial-dir DIR --container-restarts N --oom-killed false

The client, the detector, the release, the rollback and the readiness sampler run in this one process, on the cluster
network beside the engine, so every timestamp in a trial comes from one clock and no request crosses a port-forward.
Its files are written for score_rollback.py, which recomputes every endpoint and refuses a trial whose files disagree.

Arm T (Triton, explicit model control): the release copies the staged bad revision into <repo>/<model>/2 and calls the
KServe repository API's load; the rollback moves that directory out of the model directory and calls load again.
The OpenAI frontend's own /v1/models/<model>/load refuses a model that is already loaded (engine/triton_engine.py,
load_model), so a version change can only go through the repository API.
Arm K (Kubernetes): the release replaces the Deployment with the bad revision's container args, and the rollback
replaces it with the last known good object saved before the release, as `kubectl replace` does.
"""

import argparse
import json
import os
import shutil
import ssl
import sys
import tempfile
import threading
import time
import urllib.error
import urllib.request

import canary
import detector
import openloop

SA = "/var/run/secrets/kubernetes.io/serviceaccount"
REGISTERED = {"rate": 2.0, "baseline_s": 120.0, "window_s": 60.0, "post_s": 300.0, "max_after_rb_s": 1200.0,
              "detect_timeout_s": 300.0, "never_bad_s": 900.0, "k": 5, "timeout_s": 30.0, "max_tokens": 16}


def now():
    return time.time()


def http_json(method, url, body=None, headers=None, timeout=10.0, context=None):
    """Returns (status, parsed body or text); a transport failure returns (None, the error) instead of raising."""
    data = None if body is None else json.dumps(body).encode()
    req = urllib.request.Request(url, data=data, method=method, headers=dict(headers or {}))
    if data is not None:
        req.add_header("Content-Type", "application/json")
    try:
        with urllib.request.urlopen(req, timeout=timeout, context=context) as r:
            raw = r.read().decode()
            status = r.status
    except urllib.error.HTTPError as e:
        raw, status = e.read().decode(errors="replace"), e.code
    except (urllib.error.URLError, OSError) as e:
        return None, f"{type(e).__name__}: {e}"
    try:
        return status, json.loads(raw) if raw else None
    except ValueError:
        return status, raw


class Kube:
    """The few Kubernetes API calls arm K needs, with the Pod's service account or a test server's plain URL."""

    def __init__(self, api=None):
        if api:
            self.base, self.headers, self.ctx = api.rstrip("/"), {}, None
        else:
            host, port = os.environ["KUBERNETES_SERVICE_HOST"], os.environ["KUBERNETES_SERVICE_PORT"]
            self.base = f"https://{host}:{port}"
            with open(f"{SA}/token") as f:
                self.headers = {"Authorization": "Bearer " + f.read().strip()}
            self.ctx = ssl.create_default_context(cafile=f"{SA}/ca.crt")

    def call(self, method, path, body=None):
        return http_json(method, self.base + path, body, self.headers, context=self.ctx)


class ArmK:
    def __init__(self, kube, ns, deployment, service, bad_args, out):
        self.kube, self.ns, self.name, self.service, self.bad_args, self.out = kube, ns, deployment, service, bad_args, out
        self.path = f"/apis/apps/v1/namespaces/{ns}/deployments/{deployment}"
        self.lkg = None

    def _get(self):
        status, obj = self.kube.call("GET", self.path)
        if status != 200:
            raise RuntimeError(f"GET deployment {self.name}: {status} {obj}")
        return obj

    def prepare(self):
        obj = self._get()
        # The last known good object is what the rollback puts back, so it is saved before anything changes.
        for k in ("status",):
            obj.pop(k, None)
        for k in ("managedFields", "creationTimestamp", "uid", "generation"):
            obj["metadata"].pop(k, None)
        self.lkg = obj
        with open(os.path.join(self.out, "lkg-deployment.json"), "w") as f:
            json.dump(obj, f, indent=1)

    def release(self):
        obj = self._get()
        obj["spec"]["template"]["spec"]["containers"][0]["args"] = list(self.bad_args)
        status, body = self.kube.call("PUT", self.path, obj)
        return {"status": status, "detail": None if status == 200 else str(body)[:500]}

    def rollback(self):
        cur = self._get()
        obj = json.loads(json.dumps(self.lkg))
        obj["metadata"]["resourceVersion"] = cur["metadata"]["resourceVersion"]
        status, body = self.kube.call("PUT", self.path, obj)
        return {"status": status, "detail": None if status == 200 else str(body)[:500]}

    def sample(self):
        path = (f"/apis/discovery.k8s.io/v1/namespaces/{self.ns}/endpointslices"
                f"?labelSelector=kubernetes.io/service-name%3D{self.service}")
        status, body = self.kube.call("GET", path)
        if status != 200:
            return {"ok": False, "error": str(body)[:200]}
        ready = []
        for s in body.get("items") or []:
            for ep in s.get("endpoints") or []:
                if (ep.get("conditions") or {}).get("ready"):
                    ready.append((ep.get("targetRef") or {}).get("name") or ",".join(ep.get("addresses") or []))
        return {"ok": True, "ready": sorted(ready), "serving": bool(ready)}

    def reset_ok(self):
        obj = self._get()
        st = obj.get("status") or {}
        args = obj["spec"]["template"]["spec"]["containers"][0].get("args")
        want = self.lkg["spec"]["template"]["spec"]["containers"][0].get("args")
        ok = (args == want and st.get("observedGeneration") == obj["metadata"].get("generation")
              and st.get("readyReplicas") == 1 and st.get("updatedReplicas") == 1 and not st.get("unavailableReplicas"))
        return ok, {"args_restored": args == want, "status": {k: st.get(k) for k in (
            "observedGeneration", "readyReplicas", "updatedReplicas", "unavailableReplicas")}}


class ArmT:
    def __init__(self, kserve, repo, model, stage, out):
        self.kserve, self.repo, self.model, self.stage, self.out = kserve.rstrip("/"), repo, model, stage, out
        self.vdir = os.path.join(repo, model, "2")

    def prepare(self):
        if os.path.exists(self.vdir):
            raise RuntimeError(f"{self.vdir} exists before the release; the previous trial was not reset")
        if not os.path.isdir(self.stage):
            raise RuntimeError(f"no staged bad revision at {self.stage}")

    def _load(self):
        status, body = http_json("POST", f"{self.kserve}/v2/repository/models/{self.model}/load", {}, timeout=1800)
        return {"status": status, "detail": None if status == 200 else str(body)[:500]}

    def release(self):
        # The copy is made elsewhere and renamed in, so Triton never sees a half-written version.
        # It is made in a directory of this call's own in the repository root: the root is on the model's filesystem,
        # so the rename is atomic, and it is outside the model directory, where any non-numeric entry would make the
        # load initialise version 1 again (triton_control_check.repository_artefacts, gate G7).
        tmp = tempfile.mkdtemp(prefix=".staging-", dir=self.repo)
        try:
            staged = os.path.join(tmp, "2")
            shutil.copytree(self.stage, staged)
            os.rename(staged, self.vdir)
        finally:
            shutil.rmtree(tmp, ignore_errors=True)
        return self._load()

    def rollback(self):
        # Parked where release stages, for the same reason: beside config.pbtxt it would cost version 1 a second engine.
        park = tempfile.mkdtemp(prefix=".rolled-back-", dir=self.repo)
        # The rename is inside the cleanup, because a release that failed before creating version 2 makes it raise,
        # and every such trial would otherwise leave an empty park behind.
        try:
            os.rename(self.vdir, os.path.join(park, "2"))
            return self._load()
        finally:
            shutil.rmtree(park, ignore_errors=True)

    def index(self):
        status, body = http_json("POST", f"{self.kserve}/v2/repository/index", {})
        if status != 200 or not isinstance(body, list):
            return None, f"{status} {str(body)[:200]}"
        return [b for b in body if b.get("name") == self.model], None

    def sample(self):
        idx, err = self.index()
        if idx is None:
            return {"ok": False, "error": err}
        health, _ = http_json("GET", f"{self.kserve}/v2/health/ready")
        ready = sorted(str(b.get("version")) for b in idx if b.get("state") == "READY")
        return {"ok": True, "ready": ready, "health": health, "serving": bool(ready) and health == 200}

    def reset_ok(self):
        idx, err = self.index()
        if idx is None:
            return False, {"error": err}
        ready = sorted(str(b.get("version")) for b in idx if b.get("state") == "READY")
        return ready == ["1"] and not os.path.exists(self.vdir), {"ready_versions": ready}


class Sampler:
    """Samples the arm's readiness once a second into readiness.jsonl until stopped."""

    def __init__(self, arm, out):
        self.arm, self.out, self.stop_evt, self.count = arm, out, threading.Event(), 0
        self.lock, self.closed = threading.Lock(), False
        self.th = threading.Thread(target=self._run, daemon=True)

    def _run(self):
        while not self.stop_evt.is_set():
            t = now()
            try:
                rec = self.arm.sample()
            except Exception as e:  # noqa: BLE001 - a failed sample is recorded as one, never dropped.
                rec = {"ok": False, "error": f"{type(e).__name__}: {e}"}
            rec["t"] = t
            with self.lock:
                # A sample still in flight when stop() gave up is dropped, not written after the trailer.
                if self.closed:
                    return
                self.out.write(json.dumps(rec) + "\n")
                self.out.flush()
                self.count += 1
            self.stop_evt.wait(max(0.0, 1.0 - (now() - t)))

    def start(self):
        self.th.start()

    def stop(self, join_s=25.0):
        """Stops sampling and returns whether the writer exited; after it returns nothing more is written.

        An arm T sample is two calls with 10 s timeouts, so the join outlasts one whole sample.
        """
        self.stop_evt.set()
        self.th.join(join_s)
        with self.lock:
            self.closed = True
        return not self.th.is_alive()


def boot_id():
    try:
        with open("/proc/sys/kernel/random/boot_id") as f:
            return f.read().strip()
    except OSError:
        return None


def run_trial(arm, a, out_dir):
    cfg = {k: getattr(a, k) for k in REGISTERED}
    if cfg["post_s"] < cfg["window_s"] + cfg["timeout_s"]:
        raise SystemExit("post_s must cover the window and one request timeout, or t_sus is never observed")
    trial = {"arm": a.arm, "trial": a.trial, "seed": a.seed, "config": cfg, "node_start": os.environ.get("NODE_NAME"),
             "boot_id_start": boot_id(), "url": a.url, "model": a.model, "events": []}

    def ev(name, **kw):
        trial["events"].append(dict(kw, name=name, t=now()))

    arm.prepare()
    records, lock = [], threading.Lock()
    det = detector.Detector(cfg["k"])
    armed = threading.Event()
    fired = threading.Event()
    first_bad = {}

    def on_record(rec):
        with lock:
            records.append(rec)
            # t_rel is set before armed, by the release worker just before it calls the arm, so a baseline record that
            # ended before the release was issued can neither start the detection timeout nor feed the detector.
            if (armed.is_set() and rec["end"] >= trial["t_rel"] and rec["outcome"] == "complete"
                    and not rec["correct"] and "end" not in first_bad):
                first_bad.update(end=rec["end"], id=rec["id"])
            if armed.is_set() and rec["end"] >= trial["t_rel"] and det.feed(rec):
                trial["t_det"] = rec["end"]
                trial["detector_fired_on"] = det.fired_on
                fired.set()

    req_f = open(os.path.join(out_dir, "requests.jsonl"), "w")
    rdy_f = open(os.path.join(out_dir, "readiness.jsonl"), "w")
    sampler = Sampler(arm, rdy_f)
    late = [int(x) for x in a.late_ids.split(",")] if a.late_ids else []
    # The schedule outlasts the longest trial the timings allow, so traffic never stops before the driver does.
    horizon = (cfg["baseline_s"] + 2 * cfg["never_bad_s"] + cfg["detect_timeout_s"] + cfg["max_after_rb_s"]
               + cfg["post_s"] + 60)
    loop = openloop.OpenLoop(a.url, a.model, cfg["rate"], a.seed, req_f, cfg["timeout_s"], cfg["max_tokens"],
                             on_record=on_record, late_ids=late, late_by=a.late_by, horizon_s=horizon)
    sampler.start()
    trial["t_base"] = now()
    client = threading.Thread(target=loop.run, args=(trial["t_base"],), daemon=True)
    client.start()
    time.sleep(cfg["baseline_s"])

    rel = {}

    def do(name, fn, into, issued=None, before=None):
        # issued is stamped here, in the worker, just before the arm is called, so a worker that starts late does not
        # move the stamp earlier than the call it describes.
        into["issued"] = now()
        if before is not None:
            before(into["issued"])
        if issued is not None:
            issued.set()
        try:
            into.update(fn())
        except Exception as e:  # noqa: BLE001 - the failure is the trial's record, the scorer decides what it voids.
            into.update(status=None, detail=f"{type(e).__name__}: {e}")
        into["ack"] = now()
        ev(name + "_ack", status=into.get("status"))

    def arm_detector(t):
        trial["t_rel"] = t
        armed.set()

    rel_issued = threading.Event()
    rel_th = threading.Thread(target=do, args=("release", arm.release, rel, rel_issued, arm_detector), daemon=True)
    rel_th.start()
    rel_issued.wait()
    reason = None
    while True:
        if fired.wait(0.2):
            reason = "detector"
            break
        t = now()
        with lock:
            fb = first_bad.get("end")
        if fb is None and t >= trial["t_rel"] + cfg["never_bad_s"]:
            reason = "no_bad_response"
            break
        if fb is not None and t >= fb + cfg["detect_timeout_s"]:
            reason = "detector_timeout"
            break
    trial["t_trigger"] = now()
    trial["rollback_reason"] = reason
    trial["t_first_bad_end"] = first_bad.get("end")
    rel_th.join(cfg["never_bad_s"])
    trial["release"] = rel
    if rel_th.is_alive():
        # A rollback now would race the release: it could find no version 2 to move, and the release could then
        # rename one in and load it afterwards, so the trial is recorded as unresolved and no rollback is issued.
        trial["unresolved"] = f"the release was still running {cfg['never_bad_s']} s after the trigger"
        # The worker may still write into rel, so the trial keeps a copy that cannot change while it is saved.
        trial["release"] = dict(rel)
        return finish_trial(trial, arm, loop, sampler, lock, records, cfg, req_f, rdy_f, out_dir, None)
    # t_rb is the moment the rollback is issued, not the trigger: the join above can wait for a release still in flight,
    # and a t_rb stamped before it would put pre-rollback traffic in the recovery window and spend its budget waiting.
    # It is the worker's own stamp, read once the worker has set it.
    rb, rb_issued = {}, threading.Event()
    rb_th = threading.Thread(target=do, args=("rollback", arm.rollback, rb, rb_issued), daemon=True)
    rb_th.start()
    rb_issued.wait()
    trial["t_rb"] = rb["issued"]

    t_sus = None
    while True:
        time.sleep(1.0)
        t = now()
        with lock:
            snap = list(records)
        if t_sus is None:
            t_sus = detector.sustained_from(snap, trial["t_rb"], cfg["window_s"], observed_until=t - cfg["timeout_s"])
            if t_sus is not None:
                ev("sustained_seen", t_sus=t_sus)
        if t_sus is not None and t >= t_sus + cfg["post_s"]:
            break
        if t >= trial["t_rb"] + cfg["max_after_rb_s"]:
            break
    # The rollback gets what is left of its budget, not a fresh one, while traffic is still running.
    rb_th.join(max(0.0, trial["t_rb"] + cfg["max_after_rb_s"] - now()))
    # A copy, for the same reason as the release's: a rollback still running may write into rb while it is saved.
    trial["rollback"] = dict(rb)
    if rb_th.is_alive():
        trial["unresolved"] = f"the rollback was still running {cfg['max_after_rb_s']} s after it was issued"
    return finish_trial(trial, arm, loop, sampler, lock, records, cfg, req_f, rdy_f, out_dir, t_sus)


def finish_trial(trial, arm, loop, sampler, lock, records, cfg, req_f, rdy_f, out_dir, t_sus):
    """Stops the client and the sampler and writes every file, whatever state the trial ended in."""
    trial.setdefault("t_rb", None)
    trial["t_stop"] = now()
    stuck = loop.stop()
    trial["t_end"] = now()
    trial["sampler_exited"] = sampler.stop()
    trial["t_sus_driver"] = t_sus
    trial["requests_still_open"] = stuck
    if trial["t_rb"] is not None:
        # The live check saw only the records delivered by then, and a finished response can wait behind a slow flush,
        # so the window is judged again on every record; a disagreement is recorded, not resolved here.
        # That includes a live result of none, since a window that closed in the last timeout before the cap is only
        # visible once the client has drained.
        with lock:
            final = detector.sustained_from(list(records), trial["t_rb"], cfg["window_s"],
                                            observed_until=trial["t_stop"])
        trial["t_sus_all_records"] = final
        trial["t_sus_disagrees"] = final != t_sus
    try:
        ok, detail = arm.reset_ok()
    except Exception as e:  # noqa: BLE001 - an unverifiable reset is a failed one, and the trial's files are kept.
        ok, detail = False, {"error": f"{type(e).__name__}: {e}"}
    trial["reset_ok"], trial["reset_detail"] = ok, detail
    trial["node_end"] = os.environ.get("NODE_NAME")
    trial["boot_id_end"] = boot_id()
    # Each record file ends with a trailer naming the trial's release and rollback times and its own line count, so the
    # scorer can refuse a truncated file or one that belongs to another trial.
    trailer = {"trailer": {"t_rel": trial["t_rel"], "t_rb": trial["t_rb"]}}
    # The client writes its records under its own lock, so the trailer takes that one to follow the last of them.
    with loop.lock:
        trailer["trailer"]["count"] = loop.count
        req_f.write(json.dumps(trailer) + "\n")
    req_f.close()
    rdy_trailer = {"trailer": {"t_rel": trial["t_rel"], "t_rb": trial["t_rb"], "count": sampler.count}}
    rdy_f.write(json.dumps(rdy_trailer) + "\n")
    rdy_f.close()
    with open(os.path.join(out_dir, "trial.json"), "w") as f:
        json.dump(trial, f, indent=1)
    return trial


def calibrate(a):
    """Sends every canary prompt rounds times, one at a time, and writes each answer and the totals."""
    rows, correct = [], 0
    for rnd in range(a.rounds):
        for i, (prompt, code) in enumerate(canary.prompts()):
            rec = openloop.stream_completion(a.url, a.model, prompt)
            ok = rec["outcome"] == "complete" and canary.is_correct(rec["text"], code)
            correct += ok
            rows.append(dict(rec, round=rnd, id=i, code=code, correct=ok))
    total = len(rows)
    with open(a.out, "w") as f:
        for r in rows:
            f.write(json.dumps(r) + "\n")
        f.write(json.dumps({"trailer": {"correct": correct, "total": total, "label": a.label}}) + "\n")
    print(f"calibration {a.label}: {correct} of {total} correct")
    return 0


def annotate(a):
    """Adds what only the launcher can see, the containers' restarts and OOM kills, to a finished trial."""
    p = os.path.join(a.trial_dir, "trial.json")
    with open(p) as f:
        trial = json.load(f)
    trial["container_restarts"] = a.container_restarts
    trial["oom_killed"] = a.oom_killed == "true"
    with open(p, "w") as f:
        json.dump(trial, f, indent=1)
    return 0


def main(argv=None):
    ap = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    sub = ap.add_subparsers(dest="cmd", required=True)
    t = sub.add_parser("trial")
    t.add_argument("--arm", choices=("T", "K"), required=True)
    t.add_argument("--trial", type=int, required=True)
    t.add_argument("--out", required=True)
    t.add_argument("--url", required=True)
    t.add_argument("--model", required=True)
    t.add_argument("--seed", type=int, default=None)
    for k, v in REGISTERED.items():
        t.add_argument("--" + k.replace("_", "-"), dest=k, type=type(v), default=v)
    t.add_argument("--kserve", help="arm T: the KServe HTTP base URL of the Triton Pod")
    t.add_argument("--repo", help="arm T: the model repository directory shared with the Triton Pod")
    t.add_argument("--stage", help="arm T: the staged bad revision's version directory")
    t.add_argument("--namespace", help="arm K")
    t.add_argument("--deployment", help="arm K")
    t.add_argument("--service", help="arm K")
    t.add_argument("--bad-args-json", help="arm K: a file holding the bad revision's container args")
    t.add_argument("--k8s-api", help="arm K: a plain API URL, for tests; the Pod's service account otherwise")
    t.add_argument("--late-ids", default="", help="rehearsal only: request ids the client sends late")
    t.add_argument("--late-by", type=float, default=0.0)
    c = sub.add_parser("calibrate")
    c.add_argument("--url", required=True)
    c.add_argument("--model", required=True)
    c.add_argument("--out", required=True)
    c.add_argument("--rounds", type=int, default=3)
    c.add_argument("--label", required=True)
    n = sub.add_parser("annotate")
    n.add_argument("--trial-dir", required=True)
    n.add_argument("--container-restarts", type=int, required=True)
    n.add_argument("--oom-killed", choices=("true", "false"), required=True)
    a = ap.parse_args(argv)
    if a.cmd == "calibrate":
        return calibrate(a)
    if a.cmd == "annotate":
        return annotate(a)
    if a.seed is None:
        a.seed = canary.SEED + a.trial
    os.makedirs(a.out, exist_ok=True)
    if a.arm == "T":
        if not (a.kserve and a.repo and a.stage):
            ap.error("arm T needs --kserve, --repo and --stage")
        arm = ArmT(a.kserve, a.repo, a.model, a.stage, a.out)
    else:
        if not (a.namespace and a.deployment and a.service and a.bad_args_json):
            ap.error("arm K needs --namespace, --deployment, --service and --bad-args-json")
        with open(a.bad_args_json) as f:
            bad_args = json.load(f)
        arm = ArmK(Kube(a.k8s_api), a.namespace, a.deployment, a.service, bad_args, a.out)
    trial = run_trial(arm, a, a.out)
    print(json.dumps({k: trial.get(k) for k in ("arm", "trial", "rollback_reason", "t_rel", "t_det", "t_rb",
                                                  "t_sus_driver", "reset_ok")}))
    if trial.get("unresolved") or trial.get("t_sus_disagrees") or not trial.get("sampler_exited"):
        return 4
    return 0 if trial["reset_ok"] else 3


if __name__ == "__main__":
    sys.exit(main())
