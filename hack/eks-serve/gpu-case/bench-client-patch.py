#!/usr/bin/env python3
"""Makes `vllm bench serve`'s completions client leave repetition_penalty out of a request sent to Triton.

  python3 bench-client-patch.py [endpoint_request_func.py]

vLLM 0.31.0's client puts "repetition_penalty": 1.0 into every /v1/completions request
(vllm/benchmarks/lib/endpoint_request_func.py, async_request_openai_completions).
Triton 26.10's OpenAI frontend validates the body with extra="forbid" and has no such field, so it answers every request
HTTP 422 extra_forbidden.
That was found on the paid cluster on 2026-12-08, minutes before the rerun's first Triton cell, and patched by hand.
A request to vLLM keeps the field unchanged, so the vLLM rows measure what the unpatched client sent.

With no argument the file is found by importing the module, as triton.sh runs it inside the client Pod.
It refuses, and changes nothing, unless the line occurs exactly once and inside the completions function.
Running it twice is harmless: a patched file is reported and left alone.
"""

import importlib
import sys

OLD = '        "repetition_penalty": 1.0,\n'
NEW = '        **({} if "//triton." in api_url else {"repetition_penalty": 1.0}),\n'
FUNC = "async def async_request_openai_completions("


def main(argv):
    if len(argv) > 1:
        path = argv[1]
    else:
        path = importlib.import_module(
            "vllm.benchmarks.lib.endpoint_request_func"
        ).__file__
    src = open(path).read()
    if OLD not in src and src.count(NEW) == 1:
        print(f"already patched: {path}")
        return 0
    if src.count(OLD) != 1:
        print(
            f"expected the repetition_penalty line once in {path}, found it {src.count(OLD)} times",
            file=sys.stderr,
        )
        return 1
    start = src.find(FUNC)
    end = src.find("\nasync def ", start + 1)
    at = src.find(OLD)
    if start < 0 or not (start < at and (end < 0 or at < end)):
        print(
            f"the repetition_penalty line in {path} is not inside async_request_openai_completions",
            file=sys.stderr,
        )
        return 1
    # The function also has to define api_url before the payload, or the new line would raise NameError per request.
    if "api_url = request_func_input.api_url" not in src[start:at]:
        print(
            f"async_request_openai_completions in {path} does not name api_url before its payload",
            file=sys.stderr,
        )
        return 1
    patched = src.replace(OLD, NEW)
    compile(patched, path, "exec")
    with open(path, "w") as handle:
        handle.write(patched)
    print(f"patched: {path}")
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))
