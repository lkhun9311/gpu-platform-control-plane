# Records which SGLang source files each server process actually imported, for hack/sglang-51541/state.sh.
# The state script puts this directory first on PYTHONPATH of the two servers only, so Python's site step loads it in every server process.
# It changes nothing SGLang does: one daemon thread rewrites a list of module files every few seconds, and nothing else runs.
# The list is what the state script hashes against the commit's blobs after the servers stop.
# SGLang starts its schedulers with multiprocessing, so a forked child restarts the thread and a spawned one runs this file again.
import os
import sys
import threading
import time

_ROOT = os.environ.get("SGL51541_PROBE_ROOT", "/sgl-workspace/sglang/python/")
_OUT = os.environ.get("SGL51541_PROBE_OUT")
_ROLE = os.environ.get("SGL51541_ROLE", "unknown")
# Every half second for the first minute, when a server imports most of what it will, then every three seconds.
_FAST_S = 0.5
_FAST_FOR_S = 60
_PERIOD_S = 3


def _dump():
    pid = os.getpid()
    files = set()
    for mod in list(sys.modules.values()):
        f = getattr(mod, "__file__", None)
        if f and os.path.abspath(f).startswith(_ROOT):
            files.add(os.path.abspath(f))
    try:
        with open(f"/proc/{pid}/cmdline", "rb") as fh:
            title = fh.read().replace(b"\0", b" ").decode(errors="replace").strip()
    except OSError:
        title = "unread"
    path = os.path.join(_OUT, f"{_ROLE}-{pid}.txt")
    # A rename is atomic, so a reader never sees half a list.
    with open(path + ".tmp", "w") as fh:
        fh.write(f"# role={_ROLE} pid={pid} title={title}\n")
        for f in sorted(files):
            fh.write(f + "\n")
    os.replace(path + ".tmp", path)


def _safe_dump():
    try:
        _dump()
    except Exception as e:  # noqa: BLE001
        # A failed write must not reach the server; the state script reads a missing list as unproven.
        sys.stderr.write(f"sgl51541 probe: {type(e).__name__}: {e}\n")


def _loop():
    start = time.monotonic()
    while True:
        _safe_dump()
        time.sleep(_FAST_S if time.monotonic() - start < _FAST_FOR_S else _PERIOD_S)


def _start():
    threading.Thread(target=_loop, name="sgl51541-probe", daemon=True).start()


if _OUT:
    os.makedirs(_OUT, exist_ok=True)
    _start()
    os.register_at_fork(after_in_child=_start)
    # A process that exits normally leaves its final list too.
    import atexit

    atexit.register(_safe_dump)

# Run 4 also records, per bootstrap room, what the prefill's KV sender sends, when SGL51541_TRANSFER_OUT names a directory.
# SGLang logs a request's transfer size and time natively (--enable-request-time-stats-logging), but not the decode prefix length the send starts at.
# So CommonKVSender.pop_decode_prefix_len and get_transfer_metric are wrapped once their module is imported.
# Each wrapper calls the original, appends one JSON line, and returns the original's value unchanged.
# A failed write is reported on stderr and never reaches SGLang.
_TOUT = os.environ.get("SGL51541_TRANSFER_OUT")
_TARGET = "sglang.srt.disaggregation.common.conn"


def _record(rec):
    try:
        import json

        rec = dict(rec, t=time.time(), pid=os.getpid(), role=_ROLE)
        with open(os.path.join(_TOUT, f"{_ROLE}-{os.getpid()}.jsonl"), "a") as fh:
            fh.write(json.dumps(rec) + "\n")
    except Exception as e:  # noqa: BLE001
        sys.stderr.write(f"sgl51541 probe: transfer record: {type(e).__name__}: {e}\n")


def _wrap(mod):
    cls = getattr(mod, "CommonKVSender", None)
    if cls is None or not hasattr(cls, "pop_decode_prefix_len") or not hasattr(cls, "get_transfer_metric"):
        # The verdict reads a missing hook as missing per-request fields, never as zero.
        _record({"event": "hook-missing"})
        return
    if getattr(cls, "_sgl51541_wrapped", False):
        return
    orig_pop = cls.pop_decode_prefix_len
    orig_metric = cls.get_transfer_metric

    def pop_decode_prefix_len(self):
        v = orig_pop(self)
        _record({"event": "decode_prefix_len", "room": getattr(self, "bootstrap_room", None), "decode_prefix_len": v})
        return v

    def get_transfer_metric(self):
        m = orig_metric(self)
        _record({
            "event": "transfer",
            "room": getattr(self, "bootstrap_room", None),
            "kv_indices": getattr(self, "_transfer_num_kv_indices", None),
            "state_indices": getattr(self, "_transfer_num_state_indices", None),
            "total_bytes": getattr(m, "transfer_total_bytes", None),
        })
        return m

    cls.pop_decode_prefix_len = pop_decode_prefix_len
    cls.get_transfer_metric = get_transfer_metric
    cls._sgl51541_wrapped = True
    _record({"event": "hooked", "class": f"{cls.__module__}.{cls.__qualname__}"})


# Run 4 step 0b also records every decode preallocation admission attempt, because arm C's E2E stalled with requests waiting in pre-allocation.
# DecodePreallocQueue._required_admission_tokens computes a request's admission demand, and _prealloc_reservation_fits (or _admit_preallocation) decides it against the budget.
# The first wrapper keeps the demand's inputs and result, the second adds the budget, the decision and the queue and pool counts at that moment, and one JSON line is written.
# Both return the original's value unchanged.
# The counts are read after the original returns and only outside a capacity decision, where SGLang allows an availability read.
# A stalled queue retries every scheduler step, so an attempt identical to the last one written is counted, not written, for up to _ADMIT_EVERY_S.
_ADMIT_TARGET = "sglang.srt.disaggregation.decode"
_ADMIT_EVERY_S = 5.0
_admit = {"pending": None, "last_key": None, "last_t": 0.0, "repeats": 0}


def _read(fn):
    """One read for an admission record, or the error's name in its place, so a read that fails costs one field and never the server."""
    try:
        return fn()
    except Exception as e:  # noqa: BLE001
        return f"unread: {type(e).__name__}"


def _n(x):
    try:
        return len(x)
    except TypeError:
        return len(list(x.items()))


def _admission_context(q):
    """The queue and pool counts an admission attempt saw, read after its decision."""
    try:
        from sglang.srt.mem_cache import capacity

        depth = capacity._decision_scope.depth
    except Exception:  # noqa: BLE001
        depth = 0
    if depth:
        return {"context": "unread: inside a capacity decision"}
    alloc = q.token_to_kv_pool_allocator
    return {
        "prealloc_queue": _read(lambda: _n(q.queue)),
        "transfer_queue": _read(lambda: _n(q.transfer_queue.queue)),
        "running": _read(lambda: len(q.scheduler.running_batch.reqs)),
        "waiting_queue": _read(lambda: _n(q.scheduler.waiting_queue)),
        "free_tokens": _read(alloc.available_size),
        "free_window_tokens": _read(lambda: {n: alloc.window_available_size(n) for n in alloc.window_pool_names()}),
        "tree_evictable": _read(q.tree_cache.evictable_size),
        "tree_protected": _read(q.tree_cache.protected_size),
        "credited_evictable": _read(q._radix_full_evictable),
        "uses_swa_reservation": _read(q._uses_swa_reservation),
        "allocator": type(alloc).__name__,
        "tree_cache": type(q.tree_cache).__name__,
    }


def _admission_record(q, site, demand, fits, full_budget, window_budget):
    pending, _admit["pending"] = _admit["pending"], None
    rec = {
        "event": "admission",
        "site": site,
        "fits": bool(fits),
        "demand_full_tokens": _read(lambda: int(demand.full_tokens)),
        "demand_window_tokens": _read(lambda: {k: int(v) for k, v in demand.window_tokens.items()}),
        "full_budget_tokens": _read(lambda: int(full_budget)),
        "window_budget_tokens": _read(lambda: None if window_budget is None else {k: int(v) for k, v in window_budget.items()}),
    }
    rec.update(pending or {"demand": "unrecorded"})
    rec.update(_admission_context(q))
    key = json.dumps({k: v for k, v in rec.items() if k != "site"}, sort_keys=True, default=str)
    now = time.monotonic()
    if key == _admit["last_key"] and now - _admit["last_t"] < _ADMIT_EVERY_S:
        _admit["repeats"] += 1
        return
    # The attempts left unwritten since the last line, identical to it; a final run of repeats after the last line is not counted.
    rec["repeats_before"] = _admit["repeats"]
    _admit.update(last_key=key, last_t=now, repeats=0)
    _record(rec)


def _wrap_admission(mod):
    cls = getattr(mod, "DecodePreallocQueue", None)
    names = ("_required_admission_tokens", "_prealloc_reservation_fits", "_admit_preallocation")
    if cls is None or not all(hasattr(cls, n) for n in names):
        # The verdict reads a missing hook as missing admission records, never as an admission that did not happen.
        _record({"event": "admission-hook-missing"})
        return
    if getattr(cls, "_sgl51541_admission_wrapped", False):
        return
    orig_required, orig_fits, orig_admit = (getattr(cls, n) for n in names)

    def _required_admission_tokens(self, req, allocated_tokens, prefix_len, retractable_tokens):
        v = orig_required(self, req, allocated_tokens, prefix_len, retractable_tokens)
        try:
            _admit["pending"] = {
                "room": getattr(req, "bootstrap_room", None),
                "input_len": _read(lambda: len(req.origin_input_ids)),
                "max_new_tokens": _read(lambda: req.sampling_params.max_new_tokens),
                "allocated_tokens": allocated_tokens,
                "prefix_len": prefix_len,
                "retractable_tokens": retractable_tokens,
                "demand": v,
            }
        except Exception as e:  # noqa: BLE001
            sys.stderr.write(f"sgl51541 probe: admission demand: {type(e).__name__}: {e}\n")
        return v

    def _prealloc_reservation_fits(self, demand, *, full_allocatable_tokens, window_allocatable_tokens):
        v = orig_fits(self, demand, full_allocatable_tokens=full_allocatable_tokens, window_allocatable_tokens=window_allocatable_tokens)
        try:
            _admission_record(self, "reservation_fits", demand, v, full_allocatable_tokens, window_allocatable_tokens)
        except Exception as e:  # noqa: BLE001
            sys.stderr.write(f"sgl51541 probe: admission record: {type(e).__name__}: {e}\n")
        return v

    def _admit_preallocation(self, req, admission, *, state_slots, full_allocatable_tokens, window_allocatable_tokens):
        v = orig_admit(self, req, admission, state_slots=state_slots, full_allocatable_tokens=full_allocatable_tokens,
                       window_allocatable_tokens=window_allocatable_tokens)
        try:
            if _admit["pending"] is None:
                _admit["pending"] = {"room": getattr(req, "bootstrap_room", None), "demand": "unrecorded"}
            _admission_record(self, "admit_preallocation", admission, v, full_allocatable_tokens, window_allocatable_tokens)
        except Exception as e:  # noqa: BLE001
            sys.stderr.write(f"sgl51541 probe: admission record: {type(e).__name__}: {e}\n")
        return v

    cls._required_admission_tokens = _required_admission_tokens
    cls._prealloc_reservation_fits = _prealloc_reservation_fits
    cls._admit_preallocation = _admit_preallocation
    cls._sgl51541_admission_wrapped = True
    _record({"event": "admission-hooked", "class": f"{cls.__module__}.{cls.__qualname__}"})


if _TOUT:
    try:
        import importlib.abc
        import importlib.machinery
        import json

        os.makedirs(_TOUT, exist_ok=True)
        # The process's own copy of the one variable the arms differ in, so the verdict reads what the server saw rather than what the script meant.
        _record({"event": "env", "SGLANG_SWA_EVICTION_INTERVAL": os.environ.get("SGLANG_SWA_EVICTION_INTERVAL")})
        _HOOKS = {_TARGET: _wrap, _ADMIT_TARGET: _wrap_admission}

        class _TransferFinder(importlib.abc.MetaPathFinder):
            def find_spec(self, name, path, target=None):
                hook = _HOOKS.get(name)
                if hook is None:
                    return None
                spec = importlib.machinery.PathFinder.find_spec(name, path)
                if spec is None or spec.loader is None:
                    return spec
                orig_exec = spec.loader.exec_module

                def exec_module(module):
                    orig_exec(module)
                    try:
                        hook(module)
                    except Exception as e:  # noqa: BLE001
                        sys.stderr.write(f"sgl51541 probe: transfer hook: {type(e).__name__}: {e}\n")

                spec.loader.exec_module = exec_module
                return spec

        sys.meta_path.insert(0, _TransferFinder())
    except Exception as e:  # noqa: BLE001
        sys.stderr.write(f"sgl51541 probe: transfer hook not installed: {type(e).__name__}: {e}\n")

# A sitecustomize the image itself ships would be shadowed by this one, so it is found further down the path and run.
_here = os.path.dirname(os.path.abspath(__file__))
try:
    import importlib.machinery
    import importlib.util

    _spec = importlib.machinery.PathFinder.find_spec(
        "sitecustomize", [p for p in sys.path if os.path.abspath(p or ".") != _here]
    )
    if _spec is not None and _spec.origin and os.path.abspath(_spec.origin) != os.path.abspath(__file__):
        _mod = importlib.util.module_from_spec(_spec)
        _spec.loader.exec_module(_mod)
except Exception as e:  # noqa: BLE001
    sys.stderr.write(f"sgl51541 probe: the image's own sitecustomize failed: {type(e).__name__}: {e}\n")
