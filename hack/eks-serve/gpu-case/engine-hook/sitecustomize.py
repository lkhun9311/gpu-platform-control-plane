"""Prints each vLLM engine's resolved configuration once, as JSON on one line, for the Triton phase's identity gate.

triton.sh mounts this directory into both engine Pods and puts it on PYTHONPATH, so every Python process there imports
it at start: `vllm serve` and its engine core in one arm, the Triton Python backend's stub and its engine core in the
other.
It does nothing until vllm.v1.engine.core is imported, then wraps EngineCore.__init__: it calls the original unchanged,
then prints the configuration the engine ended with.

Why: the "Initializing a V1 LLM engine ... with config:" line vLLM logs omits max_num_seqs, async_scheduling and
gpu_memory_utilization (vllm/config/vllm.py builds that string from a chosen subset), so two engines can log the same
line while scheduling differently.
The constructor itself fills in settings such as the KV cache's block size and block count while it profiles the
card, and it changes the configuration object in place, so the record is made after it returns; the configuration as
given is printed too, under its own mark, for diagnosis only.
It runs once per engine, before the first request, so it is outside every measured interval.
"""

import importlib.abc
import importlib.util
import json
import os
import sys

MARK = "GPUCASE-RESOLVED-CONFIG "
GIVEN = "GPUCASE-GIVEN-CONFIG "
TARGET = "vllm.v1.engine.core"
SECTIONS = ("model_config", "scheduler_config", "cache_config", "parallel_config", "compilation_config")


def _plain(v):
    """A JSON value for v: simple types as they are, containers element by element, anything else as its str."""
    if v is None or isinstance(v, (bool, int, float, str)):
        return v
    if isinstance(v, (list, tuple)):
        return [_plain(x) for x in v]
    if isinstance(v, dict):
        return {str(k): _plain(x) for k, x in v.items()}
    return str(v)


def resolved(vllm_config, log_stats):
    out = {"log_stats": log_stats, "env": {k: v for k, v in sorted(os.environ.items()) if k.startswith("VLLM_")}}
    for name in SECTIONS:
        section = getattr(vllm_config, name, None)
        fields = getattr(section, "__dict__", {}) if section is not None else {}
        out[name] = {k: _plain(v) for k, v in sorted(fields.items()) if not k.startswith("_")}
    return out


def _wrap(module):
    engine_core = getattr(module, "EngineCore", None)
    if engine_core is None or getattr(engine_core.__init__, "_gpucase", False):
        return
    original = engine_core.__init__

    def record(mark, vllm_config, log_stats):
        try:
            line = mark + json.dumps(resolved(vllm_config, log_stats), sort_keys=True)
        except Exception as e:  # The measurement must not fail because the record could not be made; the gate will.
            line = mark + json.dumps({"error": repr(e)})
        print(line, file=sys.stderr, flush=True)

    def __init__(self, vllm_config, executor_class, log_stats, *args, **kwargs):
        record(GIVEN, vllm_config, log_stats)
        result = original(self, vllm_config, executor_class, log_stats, *args, **kwargs)
        record(MARK, vllm_config, log_stats)
        return result

    __init__._gpucase = True
    engine_core.__init__ = __init__


class _Finder(importlib.abc.MetaPathFinder):
    def find_spec(self, name, path=None, target=None):
        if name != TARGET:
            return None
        # Found once: the finder steps aside so the normal machinery locates the module, then wraps its loader.
        sys.meta_path.remove(self)
        spec = importlib.util.find_spec(name)
        if spec is None or spec.loader is None:
            return spec
        exec_module = spec.loader.exec_module

        def exec_and_wrap(module):
            exec_module(module)
            _wrap(module)

        spec.loader.exec_module = exec_and_wrap
        return spec


if TARGET in sys.modules:
    _wrap(sys.modules[TARGET])
else:
    sys.meta_path.insert(0, _Finder())
