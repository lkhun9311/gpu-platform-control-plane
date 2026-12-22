"""A stand-in for `vllm bench serve`, for rehearse-triton-kind.sh only.

It takes the arguments triton.sh passes, sends --num-prompts streamed requests at --max-concurrency, and writes the
result file under the keys score_triton.py reads, with "stub": true, so the phase's copy and scoring steps run on kind.
A chat sends its content as a list of text parts, as `vllm bench serve --backend openai-chat` does, and a request the
server refuses is counted in "failed" rather than ending the run, as the real client reports it.
Its numbers time a stub server and describe neither product.
"""

import argparse
import hashlib
import json
import os
import time
import urllib.error
import urllib.request
from concurrent.futures import ThreadPoolExecutor


def one(url, model, tokens, input_len, i):
    """(ttft, text, error, itls, latency) of one request; error is set when the request does not count, as in the
    patched client."""
    payload = {"model": model, "stream": True, "max_tokens": tokens}
    prompt = " ".join(["w%d" % i] * input_len)
    if url.endswith("/chat/completions"):
        payload["messages"] = [{"role": "user", "content": [{"type": "text", "text": "stub"}]}]
    else:
        payload["prompt"] = prompt
    req = urllib.request.Request(url, data=json.dumps(payload).encode(), headers={"Content-Type": "application/json"})
    t0 = time.monotonic()
    first = None
    text, usage, chunks = "", None, []
    try:
        with urllib.request.urlopen(req, timeout=60) as resp:
            for line in resp:
                if not line.startswith(b"data: {"):
                    continue
                data = json.loads(line[len(b"data: "):])
                if data.get("choices"):
                    chunks.append(time.monotonic())
                    if first is None:
                        first = time.monotonic()
                    ch = data["choices"][0]
                    text += ch.get("text") or (ch.get("delta") or {}).get("content") or ""
                elif data.get("usage"):
                    usage = data["usage"]
    except urllib.error.HTTPError as e:
        return None, "", str(e), [], 0.0
    latency = time.monotonic() - t0
    itls = [b - a for a, b in zip(chunks, chunks[1:])]
    log = os.environ.get("GPUCASE_PROMPT_LOG")
    if log:
        # As in bench-client-patch.py: the result directory does not exist until the run ends.
        os.makedirs(os.path.dirname(log) or ".", exist_ok=True)
        with open(log, "a") as handle:
            handle.write(hashlib.sha256(prompt.encode()).hexdigest() + " %d\n" % input_len)
    # The same rule as bench-client-patch.py, so the rehearsal stops where a real client would.
    if not usage:
        return None, text, "no usage chunk", itls, latency
    if not url.endswith("/chat/completions") and usage.get("prompt_tokens") != input_len:
        return None, text, "prompt_tokens %s, client %d" % (usage.get("prompt_tokens"), input_len), itls, latency
    if usage.get("completion_tokens") != tokens:
        return None, text, "completion_tokens %s, asked %d" % (usage.get("completion_tokens"), tokens), itls, latency
    return (first or time.monotonic()) - t0, text, "", itls, latency


def nearest_rank(xs, q):
    xs = sorted(xs)
    return xs[max(0, min(len(xs) - 1, int(-(-q * len(xs) // 1)) - 1))]


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--base-url", required=True)
    ap.add_argument("--endpoint", default="/v1/completions")
    ap.add_argument("--model", required=True)
    ap.add_argument("--random-output-len", type=int, default=16)
    ap.add_argument("--random-input-len", type=int, default=4)
    ap.add_argument("--num-prompts", type=int, required=True)
    ap.add_argument("--max-concurrency", type=int, required=True)
    ap.add_argument("--result-dir", required=True)
    ap.add_argument("--result-filename", required=True)
    args, _ = ap.parse_known_args()
    url = args.base_url + args.endpoint
    t0 = time.monotonic()
    with ThreadPoolExecutor(args.max_concurrency) as pool:
        got = list(pool.map(lambda i: one(url, args.model, args.random_output_len, args.random_input_len, i),
                            range(args.num_prompts)))
    wall = time.monotonic() - t0
    ok = [g for g in got if g[0] is not None]
    ttfts = [g[0] for g in ok]
    lats = [g[4] for g in ok]
    n = args.num_prompts
    out = args.random_output_len
    # The same fields, computed the same way, as vllm bench serve writes, so the scorer's checks on a real result run
    # against the stub's too.
    tpots = [(g[4] - g[0]) / (out - 1) for g in ok if out > 1]
    result = {"stub": True, "completed": len(ttfts), "failed": len(got) - len(ttfts),
              "num_prompts": n, "max_concurrency": args.max_concurrency, "model_id": args.model,
              "date": time.strftime("%Y%m%d-%H%M%S"), "duration": wall, "total_output_tokens": len(ok) * out,
              "input_lens": [args.random_input_len] * n, "output_lens": [out] * n,
              "generated_texts": [g[1] for g in ok], "errors": [g[2] for g in got],
              "itls": [g[3] for g in got], "latencies": lats, "ttfts": ttfts,
              "mean_ttft_ms": 1000 * sum(ttfts) / len(ttfts) if ttfts else 0.0,
              "mean_tpot_ms": 1000 * sum(tpots) / len(tpots) if tpots else 0.0,
              "mean_e2el_ms": 1000 * sum(lats) / len(lats) if lats else 0.0,
              "p50_ttft_ms": nearest_rank(ttfts, 0.5) * 1000 if ttfts else 0.0,
              "p99_ttft_ms": nearest_rank(ttfts, 0.99) * 1000 if ttfts else 0.0,
              "output_throughput": len(ok) * out / wall}
    os.makedirs(args.result_dir, exist_ok=True)
    with open(os.path.join(args.result_dir, args.result_filename), "w") as handle:
        json.dump(result, handle)
    print(json.dumps(result))


if __name__ == "__main__":
    main()
