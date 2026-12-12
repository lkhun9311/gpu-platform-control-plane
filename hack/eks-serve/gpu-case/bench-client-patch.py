#!/usr/bin/env python3
"""Patches `vllm bench serve`'s completions client for the Triton phase: no repetition_penalty to Triton, and a token check.

  python3 bench-client-patch.py [endpoint_request_func.py]

1. vLLM 0.31.0's client puts "repetition_penalty": 1.0 into every /v1/completions request
   (vllm/benchmarks/lib/endpoint_request_func.py, async_request_openai_completions).
   Triton 26.10's OpenAI frontend validates the body with extra="forbid" and has no such field, so it answers every
   request HTTP 422 extra_forbidden.
   That was found on the paid cluster on 2026-12-08, minutes before the rerun's first Triton cell, and patched by hand.
   A request to vLLM keeps the field unchanged, so the vLLM rows measure what the unpatched client sent.
2. A request counts as completed only if the server sent its usage chunk, its prompt_tokens equals the client's own
   count of the prompt it sent, and its completion_tokens equals the max_tokens it asked for.
   The phase sends --ignore-eos, so a server that generates the work it was asked for always reports exactly that.
   Unpatched, the client takes the server's prompt count when one arrives and keeps its own when none does, and counts
   output tokens by re-tokenizing the text, so a result file cannot show whether a server tokenized the same work.
   On 2026-12-09 that left Triton's input tokens unchecked in all 18 Triton cells.
   A failed check marks the request failed with the reason in its error, so the cell's completed count falls short
   and triton.sh stops the phase.
   The check runs after the stream has ended and touches no timing field.
3. With GPUCASE_PROMPT_LOG set, each request appends its prompt's sha256 and the client's token count to that file, after
   its timing is taken, so the scorer can show both arms were sent the same prompts and not only prompts of one length.
   The client would otherwise rewrite prompts per server when a server's /tokenize disagrees with it
   (vllm/benchmarks/serve.py, _align_prompts_to_server_tokenizer), and Triton has no /tokenize, so the two arms could
   be sent different text of the same length unseen.

With no argument the file is found by importing the module, as triton.sh runs it inside the client Pod.
Every edit must find its text exactly once inside the completions function, or nothing is written.
Running it twice is harmless: a fully patched file is reported and left alone, and a half-patched one is refused.
"""

import importlib
import sys

FUNC = "async def async_request_openai_completions("
MARK = "# gpu-case token check"
# Each pair is replaced inside the completions function only, because the chat function has lines of the same shape.
EDITS = [
    (
        '        "repetition_penalty": 1.0,\n',
        '        **({} if "//triton." in api_url else {"repetition_penalty": 1.0}),\n',
    ),
    (
        '    generated_text = ""\n',
        '    generated_text = ""\n'
        "    usage_seen = None  " + MARK + "\n",
    ),
    (
        '                            elif usage := data.get("usage"):\n',
        '                            elif usage := data.get("usage"):\n'
        "                                usage_seen = usage  " + MARK + "\n",
    ),
    (
        "                if first_chunk_received:\n"
        "                    output.success = True\n",
        "                if first_chunk_received:\n"
        "                    output.success = True\n"
        "                    if refusal := _gpu_case_token_refusal(usage_seen, request_func_input):  " + MARK + "\n"
        "                        output.success = False\n"
        "                        output.error = refusal\n",
    ),
    (
        "    if pbar:\n"
        "        pbar.update(1)\n"
        "    return output\n",
        "    _gpu_case_log_prompt(request_func_input)  " + MARK + "\n"
        "    if pbar:\n"
        "        pbar.update(1)\n"
        "    return output\n",
    ),
]
HELPER = '''

''' + MARK + r'''
def _gpu_case_token_refusal(usage, request_func_input):
    """Why a finished request does not count, or None when the server reported the work the client sent."""
    if not usage:
        return "no usage chunk: the server did not report its token counts"
    pt, ct = usage.get("prompt_tokens"), usage.get("completion_tokens")
    if pt != request_func_input.prompt_len:
        return f"prompt_tokens {pt} from the server, {request_func_input.prompt_len} counted by the client"
    if ct != request_func_input.output_len:
        return f"completion_tokens {ct} from the server, {request_func_input.output_len} asked for"
    return None


def _gpu_case_log_prompt(request_func_input):
    """Appends the sent prompt's sha256 and the client's token count to GPUCASE_PROMPT_LOG, when it is set."""
    import hashlib
    import os

    path = os.environ.get("GPUCASE_PROMPT_LOG")
    if path:
        digest = hashlib.sha256(str(request_func_input.prompt).encode()).hexdigest()
        # The client makes --result-dir only after the benchmark returns, and the log lives there, so a fresh client
        # Pod has no directory for the first request's line.
        os.makedirs(os.path.dirname(path) or ".", exist_ok=True)
        with open(path, "a") as handle:
            handle.write(f"{digest} {request_func_input.prompt_len}\n")
'''


def span(src):
    """The start and end offsets of the completions function in src, or None."""
    start = src.find(FUNC)
    if start < 0:
        return None
    end = src.find("\nasync def ", start + 1)
    return start, (len(src) if end < 0 else end)


def main(argv):
    if len(argv) > 1:
        path = argv[1]
    else:
        path = importlib.import_module("vllm.benchmarks.lib.endpoint_request_func").__file__
    src = open(path).read()
    where = span(src)
    if where is None:
        print(f"{path} has no async_request_openai_completions", file=sys.stderr)
        return 1
    start, end = where
    body = src[start:end]
    if MARK in src:
        # Patched before: every new text must be there once, or this is some other version's patch.
        if all(body.count(new) == 1 for _, new in EDITS) and src.count("def _gpu_case_token_refusal(") == 1:
            print(f"already patched: {path}")
            return 0
        print(f"{path} carries part of this patch only; refusing to patch it again", file=sys.stderr)
        return 1
    for old, _ in EDITS:
        if body.count(old) != 1:
            print(
                f"expected {old.strip()!r} once inside async_request_openai_completions in {path}, "
                f"found it {body.count(old)} times",
                file=sys.stderr,
            )
            return 1
    # The first edit reads api_url, so the function has to define it before the payload, or every request would raise.
    if "api_url = request_func_input.api_url" not in body[: body.find(EDITS[0][0])]:
        print(f"async_request_openai_completions in {path} does not name api_url before its payload", file=sys.stderr)
        return 1
    for old, new in EDITS:
        body = body.replace(old, new)
    patched = src[:start] + body + src[end:] + HELPER
    compile(patched, path, "exec")
    with open(path, "w") as handle:
        handle.write(patched)
    print(f"patched: {path}")
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))
