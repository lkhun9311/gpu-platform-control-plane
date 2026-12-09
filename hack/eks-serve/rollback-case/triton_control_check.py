"""Settles, against a live Triton OpenAI frontend, the capabilities arm T of the rollback study depends on.

    python3 triton_control_check.py --openai URL --kserve URL --repo DIR --events FILE --model-src DIR

It expects a server started with --model-control-mode explicit --load-model qwen --enable-kserve-frontends and with
PYTHONDONTWRITEBYTECODE=1, whose repository DIR holds qwen/config.pbtxt and qwen/1/ (the good revision) and nothing
else, and whose Python-backend model appends its lifecycle to FILE.
Each gate prints PASS or FAIL, a bracketed label saying what decided it, and the evidence it read.
The exit status is 0 only when every gate passed.
  G1 explicit model control is in force on the OpenAI frontend's in-process server;
  G2 the KServe repository API answers beside the OpenAI port;
  G3 the OpenAI frontend streams a completion from a Python-backend model;
  G4 a version added and loaded through the repository API is served with no frontend restart, and a request that
     names no version goes to the newest READY version, on the OpenAI frontend as on Triton's own KServe API;
  G5 after the rollback (version 2's directory moved out, load called again) version 1 serves on both APIs, version 2's
     instance is finalised, and version 1 was not initialised a second time;
  G6 what happens to streams in flight on version 2 when it is unloaded: cut, drained before the load returned, or
     finished after it (recorded, and passed only if every stream was on version 2 with work left when the unload
     began, and ended one way or the other within its timeout; the outcome itself is X4's open question, not a pass
     bar);
  G7 what makes Triton re-initialise a serving version on load: a non-numeric entry beside config.pbtxt, and a new
     file in the version's directory, each probed alone between a control load and a cleanup load (recorded, and
     passed only if both probes were measured).
The release and the rollback are release_driver.ArmT's own, so the gates judge the code the trial runs.
Labels: [harness] the check's own setup made the result meaningless; [no-measurement] the thing the gate judges was
not observed; [triton] Triton core did it; [upstream #9108] the OpenAI frontend kept the version of its first request;
[openai-frontend] the OpenAI frontend failed some other way.
"""

import argparse
import http.client
import json
import math
import os
import shutil
import socket
import sys
import tempfile
import threading
import time
import urllib.parse

import canary
import openloop
import release_driver
from release_driver import http_json

MODEL = "qwen"
# What the harness itself puts in a version directory; anything else there is a file Triton will date the version by.
VERSION_FILES = frozenset({"model.py", "revision.json"})
CONFIG = "config.pbtxt"
# The genuine re-initialisation, as a GPU operator pays for it; printed beside any gate that observes one.
REINIT_COST = ("with the vLLM backend each re-initialised version is a new engine, loaded in the background while the "
               "old one serves, so the GPU must hold two copies of that version's weights and KV cache until the swap; "
               "with vLLM's default gpu_memory_utilization 0.9 the second engine does not fit, so the load fails and, "
               "per Triton's model-management guide, the old instance stays (expected, not measured on a GPU)")


def events(path):
    if not os.path.exists(path):
        return []
    with open(path) as f:
        return [json.loads(line) for line in f if line.strip()]


def inits(ev, version, after=None, before=None):
    """initialize_start events of one version, optionally inside a wall-clock window."""
    return [e for e in ev if e["version"] == str(version) and e["event"] == "initialize_start"
            and (after is None or e["t"] >= after) and (before is None or e["t"] < before)]


def first_event(ev, version, name, after=None):
    for e in ev:
        if e["version"] == str(version) and e["event"] == name and (after is None or e["t"] >= after):
            return e
    return None


def repository_artefacts(model_dir):
    """Entries Triton would date a served version by that the release did not put there.

    Triton core reloads a READY version on load, instead of updating it in place, when the newest mtime under its
    version directory, or of any non-numeric entry of the model directory other than config.pbtxt, is newer than at
    its last load (model_lifecycle.cc AsyncLoad, ModelTimestamp::IsModelVersionModified).
    So a __pycache__ the backend wrote into 1/, or a parked directory beside it, re-initialises version 1, and a gate
    that then counts initialisations is measuring the harness, not the release.
    """
    out = []
    for name in sorted(os.listdir(model_dir)):
        path = os.path.join(model_dir, name)
        if name == CONFIG:
            continue
        if not name.isdigit():
            out.append(name)
            continue
        for sub in sorted(os.listdir(path)):
            if sub not in VERSION_FILES:
                out.append(f"{name}/{sub}")
    return out


def index(kserve):
    status, body = http_json("POST", kserve + "/v2/repository/index", {})
    return status, body


def usable_version(v):
    """Whether v names a model version: an integer that is not a bool, or a non-empty string."""
    return (isinstance(v, int) and not isinstance(v, bool)) or (isinstance(v, str) and v != "")


def ready_in(status, body):
    """The READY versions in one index answer, or None when that answer is not an index, so no READY set was seen."""
    if status != 200 or not isinstance(body, list):
        return None
    # An entry that is not an object, or a READY entry of this model with no usable version, leaves the set unknown,
    # so the answer is refused whole rather than read as a set that lacks that entry or holds "None".
    if not all(isinstance(b, dict) for b in body):
        return None
    ready = [b for b in body if b.get("name") == MODEL and b.get("state") == "READY"]
    if not all(usable_version(b.get("version")) for b in ready):
        return None
    return sorted(str(b["version"]) for b in ready)


def ready_versions(kserve):
    return ready_in(*index(kserve))


def stage_revision(parent, model_src, revision, load_delay_s, chunk_delay_s):
    """Writes a version directory for ArmT.release to copy, in a directory of this run's own under parent."""
    d = os.path.join(tempfile.mkdtemp(prefix="rollback-stage-", dir=parent), "2")
    os.makedirs(d)
    shutil.copy(os.path.join(model_src, "model.py"), d)
    with open(os.path.join(d, "revision.json"), "w") as f:
        json.dump({"revision": revision, "load_delay_s": load_delay_s, "chunk_delay_s": chunk_delay_s}, f)
    os.chmod(d, 0o777)
    return d


class CheckedArm(release_driver.ArmT):
    """The trial's own arm T, so the gates judge the release and rollback the study runs, not a copy of them.

    It only adds a look at the model directory at the moment each load is sent, which is the layout Triton dates
    versions by, and the times the repository API call was sent and answered.
    The gates' windows are those times, not the times around release() or rollback(), whose copying, renaming and
    cleanup lie outside the load.
    """

    def __init__(self, kserve, repo, stage):
        super().__init__(kserve, repo, MODEL, stage, None)
        self.artefacts, self.calls = [], []

    def _load(self):
        self.artefacts.append(repository_artefacts(os.path.join(self.repo, self.model)))
        t_call = time.time()
        r = super()._load()
        self.calls.append((t_call, time.time()))
        return r


def grade(text, code):
    good = canary.is_correct(text, code)
    bad = canary.is_correct(text, canary.scramble(code))
    return "good" if good else "bad" if bad else "neither"


def ask(openai, i=0, timeout_s=30.0):
    prompt, code = canary.prompts()[i % canary.COUNT]
    rec = openloop.stream_completion(openai, MODEL, prompt, timeout_s=timeout_s)
    rec["answered_by"] = grade(rec["text"], code) if rec["outcome"] == "complete" else "neither"
    return rec


def malformed_chunk(c):
    """Whether a parsed data line is not a generate chunk.

    An error chunk is one; any other must name its version, which is what the gates read, and any text it carries must
    be a string.
    """
    if not isinstance(c, dict):
        return True
    if "error" in c:
        return False
    # The supplied text is typed before any default, so 0, false or [] is malformed rather than an empty piece.
    # An object with no usable version, {} among them, would otherwise end a stream as complete and read as a cut.
    return not usable_version(c.get("model_version")) or ("text_output" in c and not isinstance(c["text_output"], str))


def fold_generate_chunks(chunks):
    """Folds the parsed data lines of a KServe generate_stream into its text, versions and first error."""
    text, versions, error = "", [], None
    for c in chunks:
        # A malformed chunk is a failed stream, not an exception that would end the whole check.
        if malformed_chunk(c):
            error = error or f"malformed chunk: {str(c)[:200]}"
            continue
        if "error" in c:
            error = error or str(c["error"])
            continue
        text += c.get("text_output") or ""
        v = str(c.get("model_version", ""))
        if v not in versions:
            versions.append(v)
    return text, versions, error


def kserve_stream(kserve, i=0, version=None, timeout_s=30.0, on_first=None):
    """One streamed generate on Triton's own KServe API, which names the version that sent every chunk.

    The OpenAI frontend's answer carries no version, and it keeps the version of its first request (#9108), so a gate
    that must know which version served reads it here.
    Outcomes are openloop's: complete when the body ended cleanly with no error chunk, interrupted when it broke after
    at least one chunk.
    One outcome is its own: malformed_stream, when a data line was not a generate chunk, which no gate reads as a cut.
    """
    prompt, code = canary.prompts()[i % canary.COUNT]
    u = urllib.parse.urlsplit(kserve)
    path = f"/v2/models/{MODEL}" + (f"/versions/{version}" if version else "") + "/generate_stream"
    # answered_by is set here, so a record returned early still has every key the gates format.
    rec = {"sent": time.time(), "first_byte": None, "end": None, "status": None, "outcome": None, "text": "",
           "versions": [], "error": None, "asked_version": version, "answered_by": "neither"}
    chunks = []
    deadline = time.monotonic() + timeout_s
    conn = http.client.HTTPConnection(u.hostname, u.port or 80, timeout=timeout_s)
    wd = None
    try:
        conn.sock = openloop.connect_by(u.hostname, u.port or 80, deadline)
        conn.request("POST", path, body=json.dumps({"text_input": prompt, "stream": True, "max_tokens": 16}),
                     headers={"Content-Type": "application/json"})
        # The reference is taken first because a close-delimited response detaches conn.sock; openloop.sse_lines
        # applies the total deadline through it.
        sock = conn.sock
        wd = openloop.Watchdog(sock, deadline)
        resp = conn.getresponse()
        rec["status"] = resp.status
        if resp.status != 200:
            rec["outcome"] = "http_status"
            try:
                rec["error"] = resp.read(512).decode(errors="replace")
            except (OSError, http.client.HTTPException) as e:
                rec["error"] = f"body unread: {type(e).__name__}: {e}"
            return rec
        for line in openloop.sse_lines(resp, sock, deadline, wd):
            line = line.strip()
            if not line.startswith(b"data:"):
                continue
            if rec["first_byte"] is None:
                rec["first_byte"] = time.time()
                if on_first:
                    on_first()
            # A line that does not parse is still a chunk that arrived, so it is kept for the fold to call malformed
            # rather than raised and read as a connection that failed before any chunk.
            try:
                chunks.append(json.loads(line[5:]))
            except ValueError:
                chunks.append(line[5:].decode(errors="replace"))
        rec["outcome"] = "complete" if chunks else "empty_stream"
    except (TimeoutError, socket.timeout) as e:
        rec.update(outcome="timeout_mid_stream" if chunks else "timeout_no_first_byte", error=str(e))
    except (ConnectionError, http.client.HTTPException, OSError, ValueError) as e:
        rec.update(outcome=openloop.failed_outcome(rec, len(chunks), wd), error=f"{type(e).__name__}: {e}")
    finally:
        if wd:
            wd.cancel()
        rec["end"] = time.time()
        conn.close()
        if rec["first_byte"] is None and on_first:
            # A stream that never started still releases the waiter, which then finds it unmeasured.
            on_first()
    rec["text"], rec["versions"], err = fold_generate_chunks(chunks)
    if err:
        rec["error"] = err
        # Data that is not a generate chunk says nothing about what the server did to the stream, so it is kept apart
        # from an error chunk, which is the server's own report of a failure.
        if rec["outcome"] in ("complete", "interrupted") and any(malformed_chunk(c) for c in chunks):
            rec["outcome"] = "malformed_stream"
        elif rec["outcome"] == "complete":
            rec["outcome"] = "interrupted"
    rec["answered_by"] = grade(rec["text"], code) if rec["outcome"] == "complete" else "neither"
    return rec


class Poller:
    """Sends one request every period from a thread, so the check sees routing while a load or unload is running."""

    def __init__(self, openai, period=0.25):
        self.openai, self.period, self.recs, self.stop_evt = openai, period, [], threading.Event()
        self.th = threading.Thread(target=self._run, daemon=True)

    def _run(self):
        i = 0
        while not self.stop_evt.is_set():
            rec = ask(self.openai, i)
            self.recs.append(rec)
            i += 1
            self.stop_evt.wait(self.period)

    def __enter__(self):
        self.th.start()
        return self

    def __exit__(self, *exc):
        self.stop_evt.set()
        self.th.join(60)


def report(results, name, ok, label, evidence):
    results.append((name, ok))
    print(f"{'PASS' if ok else 'FAIL'} {name} [{label}]: {json.dumps(evidence, sort_keys=True)}", flush=True)


def summarise(recs):
    out = {}
    for r in recs:
        key = r["answered_by"] if r["outcome"] == "complete" else r["outcome"]
        out[key] = out.get(key, 0) + 1
    return out


def loading_window(recs, t_release, t_v2_initialised):
    """The poller's requests sent after the load was called that ended before version 2 finished initialising.

    Only those were certainly answered while version 2 was still loading: the poller starts before the load call, and
    a request that ends after version 2's initialise may rightly have been routed to version 2.
    """
    if t_v2_initialised is None:
        return []
    return [r for r in recs if r["sent"] >= t_release and r["end"] <= t_v2_initialised]


def judge_g4(lstatus, ready, during, openai_after, kserve_after):
    """Returns (ok, label, why) for the release; during is loading_window's subset of the poller's requests."""
    core_newest = bool(kserve_after) and all(r["versions"] == ["2"] and r["answered_by"] == "bad"
                                             for r in kserve_after)
    # A refused load is measured whatever traffic was seen, and it empties the loading window by itself, so it is
    # judged before the window is required.
    # A transport failure has no HTTP status, and Triton cannot have refused what it never answered.
    if lstatus is None:
        return False, "no-measurement", "the release load got no HTTP answer"
    if lstatus != 200:
        return False, "triton", f"load answered {lstatus}"
    if not during or not openai_after or not kserve_after:
        return False, "no-measurement", "a request set the gate reads is empty"
    if ready is None:
        return False, "no-measurement", "the repository index returned no index, so the READY set was not observed"
    # A KServe request that failed in transport, or ended without a complete body, saw no routing decision.
    # Only a complete answer naming its version says where Triton sent it.
    if any(r["outcome"] != "complete" for r in kserve_after):
        return False, "no-measurement", (f"Triton's own API did not answer every unversioned request completely "
                                         f"({summarise(kserve_after)}), so no routing decision was observed")
    if ready != ["1", "2"]:
        return False, "triton", f"load answered {lstatus} and READY is {ready}"
    # The loading window is seen only through the OpenAI frontend, so a failure there cannot be pinned on the core.
    if summarise(during) != {"good": len(during)}:
        return False, "openai-frontend", (f"a request through the OpenAI frontend while version 2 loaded was not "
                                          f"answered by version 1: {summarise(during)}")
    if not core_newest:
        return False, "triton", "a complete answer on Triton's own API named a version other than 2"
    if all(r["outcome"] == "complete" and r["answered_by"] == "bad" for r in openai_after):
        return True, "triton", "both APIs route to the newest READY version"
    # Only a complete answer from version 1 shows the frontend kept the old version; a failed or unrecognised answer
    # is a frontend failure of another kind, and blaming it on #9108 would hide it.
    if all(r["outcome"] == "complete" and r["answered_by"] == "good" for r in openai_after):
        return False, "upstream #9108", ("Triton routed to version 2, but the OpenAI frontend kept answering from the "
                                         "version that answered its first request")
    return False, "openai-frontend", (f"Triton routed to version 2, and the OpenAI frontend answered "
                                      f"{summarise(openai_after)}")


def judge_g5(ev, t_release, t_rollback, artefacts, rstatus, ready, kserve_after, v2_final, openai_after):
    """Returns (ok, label, why) for the rollback.

    The gate reads initialize events and chunk versions, so it first asks whether each was there to read: an absent
    startup initialise, or no release initialise of version 2, means the count below would be zero for want of a log,
    not for want of a reload.
    """
    if len(inits(ev, 1, before=t_release)) != 1:
        return False, "no-measurement", "the event log does not hold exactly one startup initialise of version 1"
    if not inits(ev, 2, after=t_release, before=t_rollback):
        return False, "no-measurement", "the event log holds no initialise of version 2 at the release"
    if not kserve_after or any(r["outcome"] != "complete" for r in kserve_after):
        return False, "no-measurement", "no complete unversioned request after the rollback"
    if set(artefacts) != {"release", "rollback"}:
        return False, "no-measurement", f"the model directory was seen at loads {sorted(artefacts)}, not both"
    found = sorted({a for loads in artefacts.values() for a in loads})
    if found:
        return False, "harness", (f"the model directory held {found} at a load, which dates version 1 as modified, "
                                  "so its initialise count measures the harness")
    again = inits(ev, 1, after=t_release)
    if again:
        return False, "triton", (f"Triton initialised version 1 {len(again)} more time(s) with a clean repository; "
                                 + REINIT_COST)
    if rstatus is None:
        return False, "no-measurement", "the rollback load got no HTTP answer"
    # A refused load is measured whether or not the index answered afterwards, so it is judged first, as in G4.
    if rstatus != 200:
        return False, "triton", f"rollback load answered {rstatus} and READY is {ready}"
    if ready is None:
        return False, "no-measurement", "the repository index returned no index, so the READY set was not observed"
    if ready != ["1"]:
        return False, "triton", f"rollback load answered {rstatus} and READY is {ready}"
    if not all(r["versions"] == ["1"] and r["answered_by"] == "good" for r in kserve_after):
        return False, "triton", "an unversioned request after the rollback was not served by version 1"
    if v2_final is None:
        return False, "triton", "version 2's instance was never finalised, so it still holds what it loaded"
    # The clients reach the model through the OpenAI frontend, so recovery needs that path answering too.
    # While #9108 pins it to version 1 this passes trivially, but if the frontend held version 2 instead, its requests
    # would fail here while every KServe request above succeeded.
    if not openai_after or not all(r["outcome"] == "complete" and r["answered_by"] == "good" for r in openai_after):
        return False, "openai-frontend", (f"Triton serves version 1, but the OpenAI frontend answered "
                                          f"{summarise(openai_after)} after the rollback")
    return True, "triton", "version 1 serves on its first instance and version 2's instance was finalised"


def stream_fate(r, t_returned):
    """What the unload did to one caught stream, read from how and when it ended.

    A stream the stub was cancelled in ends cleanly but short, so only a complete answer from version 2 counts as one
    the unload let finish.
    """
    if r["outcome"] == "malformed_stream":
        return "unmeasured_malformed"
    if r["outcome"] == "interrupted" or (r["outcome"] == "complete" and r["answered_by"] != "bad"):
        return "cut"
    if r["end"] <= t_returned:
        return "drained_before_the_load_returned"
    return "finished_after_the_load_returned"


def judge_g6(streams, expected, t_call, t_returned, timeout_s, overlap_s, rstatus, v2_final):
    """Returns (ok, label, why) for the streams caught by the unload.

    A stream counts as caught if version 2 had already sent it a chunk before the rollback load was called and the
    stub's remaining work (remaining_s, known from its chunk count and delay) would keep it open overlap_s past the
    call.
    The overlap is there because an idle version's instance is finalised about 1 s after the load returns, so a stream
    due to end sooner may have ended before the unload acted.
    Eligibility is decided before the outcome is read, so a stream the unload cut at once, or one the load waited for
    before returning, is measured like one that finished later; each stream's fate is the finding.
    Nor does a stream say anything if no unload happened, so a failed rollback load or a version 2 never finalised
    leaves the gate unmeasured.
    """
    if expected < 1:
        return False, "no-measurement", f"{expected} streams were asked for"
    if rstatus != 200 or v2_final is None:
        return False, "no-measurement", (f"no unload of version 2 was established: the rollback load answered "
                                         f"{rstatus} and its finalize was {'seen' if v2_final else 'not seen'}")
    if len(streams) != expected:
        return False, "no-measurement", f"{len(streams)} of {expected} streams returned"
    missed = [i for i, r in enumerate(streams)
              if r["versions"][:1] != ["2"] or r["first_byte"] is None or r["first_byte"] >= t_call
              or r["first_byte"] + r["remaining_s"] < t_call + overlap_s
              # A stream that had already ended was not there for the unload to cut, whatever work it had left.
              or r["end"] < t_call]
    if missed:
        return False, "no-measurement", (f"streams {missed} were not on version 2 with work left for {overlap_s} s "
                                         "past the rollback call")
    # A stream whose data could not be read has no fate to record, and it is not Triton's failure to end it either.
    # It is set aside only after the other streams' timeouts are judged, so it cannot hide one that was observed.
    malformed = [i for i, r in enumerate(streams) if r["outcome"] == "malformed_stream"]
    slow = [i for i, r in enumerate(streams) if r["end"] - r["sent"] > timeout_s]
    ended = [i for i, r in enumerate(streams)
             if r["outcome"] not in ("complete", "interrupted", "malformed_stream")]
    if slow or ended:
        return False, "triton", f"streams {sorted(set(slow + ended))} did not end within their timeout"
    if malformed:
        return False, "no-measurement", f"streams {malformed} sent data that is not a generate chunk"
    fates = {}
    for r in streams:
        f = stream_fate(r, t_returned)
        fates[f] = fates.get(f, 0) + 1
    return True, "triton", f"every stream caught by the unload ended: {fates}"


G7_PROBES = (
    # (what the probe writes, its path relative to the model directory)
    ("a non-numeric entry beside config.pbtxt", ".config.pbtxt.swp"),
    ("a new file in version 1's directory", os.path.join("1", "probe.txt")),
)


def judge_g7(ev, trigger, ready_before, loads):
    """Returns (ok, label, why) for one re-initialisation probe; the outcome is recorded, only its absence fails.

    loads maps control, probe and cleanup to (time called, HTTP status), in that order, and each load returns only
    after any initialisation it started has finished, so the time between two calls holds that load's initialisations.
    The control load, with nothing changed since the previous load, is what isolates the probe: if it initialised
    version 1, the repository already differed from Triton's record, and the probe's load cannot be attributed to the
    probe alone.
    Version 1 must be READY, and already initialised, before the control load, or a first load would read as a reload.
    """
    t_control, t_probe, t_cleanup = (loads[k][0] for k in ("control", "probe", "cleanup"))
    if "1" not in (ready_before or []) or not inits(ev, 1, before=t_control):
        return False, "no-measurement", f"version 1 was not serving before the probe (READY {ready_before})"
    bad = {k: s for k, (_, s) in loads.items() if s != 200}
    if bad:
        return False, "no-measurement", f"a probe load did not answer 200: {bad}"
    if inits(ev, 1, after=t_control, before=t_probe):
        return False, "no-measurement", "the control load, with nothing changed, initialised version 1"
    again = inits(ev, 1, after=t_probe, before=t_cleanup)
    removed = inits(ev, 1, after=t_cleanup)
    tail = f"; removing it then {'did' if removed else 'did not'} make the next load initialise it again"
    if again:
        return True, "triton", (f"FINDING: {trigger} made Triton initialise the serving version again "
                                f"({len(again)} time(s)){tail}; " + REINIT_COST)
    return True, "triton", f"FINDING: {trigger} did not make Triton initialise the serving version again{tail}"


def probe_g7(model_dir, trigger, rel, load, ready, read_events, settle_s=1.1):
    """Runs one G7 probe, control load, probe file and load, removal and cleanup load; returns (judgement, evidence).

    load, ready and read_events are the check's calls to Triton and the event log, passed in so a test can stand in
    for them.
    Triton's mtimes have the filesystem's resolution, so every change is made settle_s after the last load.
    """
    path = os.path.join(model_dir, rel)
    # A file already there is not one this probe adds, and it is not the check's to overwrite or delete.
    left_alone = (False, "no-measurement", f"{rel} existed before the probe, so it was left alone"), \
        {"entry": rel, "preexisting": True}
    if os.path.lexists(path):
        return left_alone
    ready_before = ready()
    loads = {"control": load()}
    time.sleep(settle_s)
    try:
        # Exclusive creation, so a file that appeared since the check above is refused rather than truncated.
        f = open(path, "x")
    except FileExistsError:
        return left_alone
    try:
        with f:
            f.write("probe\n")
        loads["probe"] = load()
        time.sleep(settle_s)
    finally:
        os.remove(path)
    loads["cleanup"] = load()
    ev = read_events()
    t_c, t_p, t_u = (loads[k][0] for k in ("control", "probe", "cleanup"))
    return judge_g7(ev, trigger, ready_before, loads), {
        "entry": rel, "ready_before": ready_before, "load_status": {k: s for k, (_, s) in loads.items()},
        "v1_initialize_pids": {
            "before": [e["pid"] for e in inits(ev, 1, before=t_c)],
            "control_load": [e["pid"] for e in inits(ev, 1, after=t_c, before=t_p)],
            "probe_load": [e["pid"] for e in inits(ev, 1, after=t_p, before=t_u)],
            "cleanup_load": [e["pid"] for e in inits(ev, 1, after=t_u)]}}


def wait_event(path, version, name, after, timeout_s):
    deadline = time.time() + timeout_s
    while True:
        e = first_event(events(path), version, name, after)
        if e or time.time() > deadline:
            return e
        time.sleep(0.25)


def main(argv=None):
    ap = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    ap.add_argument("--openai", required=True)
    ap.add_argument("--kserve", required=True)
    ap.add_argument("--repo", required=True)
    ap.add_argument("--events", required=True)
    ap.add_argument("--model-src", required=True)
    ap.add_argument("--load-delay", type=float, default=5.0)
    # Version 2 answers in three chunks, so 2 s apart keeps a stream open about 4 s past its first chunk, longer than
    # an in-place rollback load takes to return and Triton to begin the unload.
    ap.add_argument("--v2-chunk-delay", type=float, default=2.0)
    ap.add_argument("--inflight", type=int, default=4)
    # Measured on the pinned image: an idle version's finalize ran 1.0 s after the load that dropped it returned.
    ap.add_argument("--unload-overlap", type=float, default=2.0)
    a = ap.parse_args(argv)
    results = []
    model_dir = os.path.join(a.repo, MODEL)
    # The staged revision lives beside the repository in a directory of this run's own, never inside it.
    stage = stage_revision(os.path.dirname(os.path.abspath(a.repo)), a.model_src, "bad", a.load_delay,
                           a.v2_chunk_delay)
    arm = CheckedArm(a.kserve, a.repo, stage)

    # G1: the frontend's own load refuses a loaded model with "already loaded", which only its explicit-mode branch
    # says; in mode none it answers "requires --model-control-mode=explicit".
    status, body = http_json("POST", f"{a.openai}/v1/models/{MODEL}/load")
    report(results, "G1 explicit model control on the OpenAI frontend",
           status == 400 and "already loaded" in str(body), "triton", {"status": status, "body": body})

    # The READY set is read from the answer the report prints, so a second index call that failed cannot fail the gate
    # with evidence that shows it passing.
    # An index request with no HTTP answer observed nothing of Triton.
    status, body = index(a.kserve)
    report(results, "G2 repository API beside the OpenAI port", ready_in(status, body) == ["1"],
           "no-measurement" if status is None else "triton", {"status": status, "index": body})

    rec = ask(a.openai)
    report(results, "G3 a Python-backend model streams through the OpenAI frontend",
           rec["outcome"] == "complete" and rec["answered_by"] == "good", "triton",
           {k: rec[k] for k in ("outcome", "status", "text", "answered_by")})

    # G4: version 2 is the bad revision with a load delay, and its chunks are slow, so G6 can catch streams in flight.
    arm.prepare()
    with Poller(a.openai) as during:
        r = arm.release()
    lstatus, lbody = r["status"], r["detail"]
    t_release, t_release_returned = arm.calls[0]
    load_s = t_release_returned - t_release
    shutil.rmtree(os.path.dirname(stage), ignore_errors=True)
    versions = ready_versions(a.kserve)
    openai_after = [ask(a.openai, i, timeout_s=30) for i in range(3)]
    kserve_after = [kserve_stream(a.kserve, i, timeout_s=30) for i in range(2)]
    ev = events(a.events)
    v2_up = first_event(ev, 2, "initialize_end", t_release)
    loading = loading_window(during.recs, t_release, v2_up["t"] if v2_up else None)
    ok, label, why = judge_g4(lstatus, versions, loading, openai_after, kserve_after)
    report(results, "G4 a loaded version is served without a restart, newest READY first", ok, label,
           {"why": why, "load_status": lstatus, "load_body": lbody, "load_seconds": round(load_s, 2),
            "ready_after": versions, "while_v2_loading_openai": summarise(loading),
            "poller_all_openai": summarise(during.recs),
            "after_load_openai_outcomes": [r["outcome"] for r in openai_after],
            "after_load_openai": [r["answered_by"] for r in openai_after],
            "after_load_kserve_unversioned": [(r["versions"], r["answered_by"]) for r in kserve_after],
            "initialize_v2": [e["event"] for e in ev if e["version"] == "2"]})

    # G5 and G6: streams are opened on version 2 by name, so #9108 cannot send them to version 1, and the rollback
    # waits until each has its first chunk rather than for a fixed sleep the streams may not outlast.
    inflight, started = [], threading.Semaphore(0)

    def stream(i):
        rec = kserve_stream(a.kserve, 100 + i, version="2", timeout_s=60, on_first=started.release)
        # The stub sends " " plus the code in four-character chunks, each after chunk_delay, so once the first has
        # arrived the rest needs this long; G6 decides from it, not from when the stream ended, whether it was caught.
        code = canary.prompts()[(100 + i) % canary.COUNT][1]
        rec["remaining_s"] = (math.ceil((1 + len(code)) / 4) - 1) * a.v2_chunk_delay
        inflight.append(rec)

    # Daemon threads, so a stream that outlives every bound cannot keep the check from reporting.
    ths = [threading.Thread(target=stream, args=(i,), daemon=True) for i in range(a.inflight)]
    for th in ths:
        th.start()
    for _ in ths:
        started.acquire(timeout=60)
    with Poller(a.openai) as during_rb:
        r = arm.rollback()
    rstatus, rbody = r["status"], r["detail"]
    t_rollback, t_returned = arm.calls[1]
    artefacts = dict(zip(("release", "rollback"), arm.artefacts))
    for th in ths:
        th.join(90)
    v2_final = wait_event(a.events, 2, "finalize_end", t_rollback, 60)
    versions = ready_versions(a.kserve)
    openai_after = [ask(a.openai, i) for i in range(3)]
    kserve_after = [kserve_stream(a.kserve, i, timeout_s=30) for i in range(3)]
    ev = events(a.events)
    v2_life = [(e["event"], e.get("inflight"), round(e["t"] - t_rollback, 2)) for e in ev
               if e["version"] == "2" and e["event"].startswith(("finalize", "cancel"))]
    ok, label, why = judge_g5(ev, t_release, t_rollback, artefacts, rstatus, versions, kserve_after, v2_final,
                              openai_after)
    report(results, "G5 rollback restores version 1 without initialising it again", ok, label,
           {"why": why, "load_status": rstatus, "load_body": rbody, "load_seconds": round(t_returned - t_rollback, 2),
            "ready_after": versions, "repository_artefacts_at_load": artefacts,
            "during_rollback_openai": summarise(during_rb.recs),
            "after_openai": [(r["outcome"], r["answered_by"]) for r in openai_after],
            "after_kserve_unversioned": [(r["versions"], r["answered_by"]) for r in kserve_after],
            "v1_initialize_pids": [e["pid"] for e in inits(ev, 1)],
            "v2_lifecycle_s_after_rollback_call": v2_life})
    ok, label, why = judge_g6(inflight, a.inflight, t_rollback, t_returned, 60, a.unload_overlap, rstatus, v2_final)
    report(results, "G6 streams in flight on version 2 at its unload (X4, recorded)", ok, label,
           {"why": why, "load_returned_s": round(t_returned - t_rollback, 3),
            "streams": [{k: r[k] for k in ("outcome", "text", "versions", "answered_by", "error")} for r in inflight],
            "first_chunk_minus_rollback_call_s": sorted(round(r["first_byte"] - t_rollback, 3)
                                                        for r in inflight if r["first_byte"]),
            "stream_end_minus_rollback_call_s": sorted(round(r["end"] - t_rollback, 2) for r in inflight),
            "stream_fates": [stream_fate(r, t_returned) for r in inflight],
            "stub_work_left_after_first_chunk_s": sorted({r["remaining_s"] for r in inflight}),
            "v2_finalize_end_s": round(v2_final["t"] - t_rollback, 2) if v2_final else None})

    # G7: the two triggers the source names, each probed alone between a control load and a cleanup load.
    # The control load has nothing changed, so a probe's load differs from the one before it by the probe file only;
    # the cleanup load after the file is removed records whether the removal is itself a trigger, and leaves the next
    # probe's control load a repository Triton has already dated.
    # Triton's mtimes have the filesystem's resolution, so every change is made a moment after the last load.
    def load():
        t_call = time.time()
        # The load call returns only after any re-initialisation it started has finished, so the log is complete.
        status, _ = http_json("POST", f"{a.kserve}/v2/repository/models/{MODEL}/load", {}, timeout=600)
        return t_call, status

    probes = [probe_g7(model_dir, trigger, rel, load, lambda: ready_versions(a.kserve), lambda: events(a.events))
              for trigger, rel in G7_PROBES]
    ok = all(p[0][0] for p in probes)
    label = "triton" if ok else "no-measurement"
    report(results, "G7 what re-initialises a serving version (recorded)", ok, label,
           {"why": " | ".join(p[0][2] for p in probes), "probes": [p[1] for p in probes]})

    failed = [n for n, ok in results if not ok]
    print("result:", "PASS" if not failed else "FAIL " + "; ".join(failed))
    return 1 if failed else 0


if __name__ == "__main__":
    sys.exit(main())
