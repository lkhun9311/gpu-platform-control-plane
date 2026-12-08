"""A stand-in for `vllm bench serve`, for rehearse-triton-kind.sh only.

It takes the arguments triton.sh passes, sends --num-prompts streamed requests at --max-concurrency, and writes the
result file under the keys score_triton.py reads, with "stub": true, so the phase's copy and scoring steps run on kind.
A chat sends its content as a list of text parts, as `vllm bench serve --backend openai-chat` does, and a request the
server refuses is counted in "failed" rather than ending the run, as the real client reports it.
Its numbers time a stub server and describe neither product.
"""

import argparse
import json
import os
import time
import urllib.error
import urllib.request
from concurrent.futures import ThreadPoolExecutor


def one(url, model, tokens):
    payload = {"model": model, "stream": True, "max_tokens": tokens}
    if url.endswith("/chat/completions"):
        payload["messages"] = [{"role": "user", "content": [{"type": "text", "text": "stub"}]}]
    else:
        payload["prompt"] = "stub"
    req = urllib.request.Request(url, data=json.dumps(payload).encode(), headers={"Content-Type": "application/json"})
    t0 = time.monotonic()
    first = None
    try:
        with urllib.request.urlopen(req, timeout=60) as resp:
            for line in resp:
                if first is None and line.startswith(b"data: {\"choices\": [{"):
                    first = time.monotonic()
    except urllib.error.HTTPError:
        return None
    return (first or time.monotonic()) - t0


def nearest_rank(xs, q):
    xs = sorted(xs)
    return xs[max(0, min(len(xs) - 1, int(-(-q * len(xs) // 1)) - 1))]


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--base-url", required=True)
    ap.add_argument("--endpoint", default="/v1/completions")
    ap.add_argument("--model", required=True)
    ap.add_argument("--random-output-len", type=int, default=16)
    ap.add_argument("--num-prompts", type=int, required=True)
    ap.add_argument("--max-concurrency", type=int, required=True)
    ap.add_argument("--result-dir", required=True)
    ap.add_argument("--result-filename", required=True)
    args, _ = ap.parse_known_args()
    url = args.base_url + args.endpoint
    t0 = time.monotonic()
    with ThreadPoolExecutor(args.max_concurrency) as pool:
        got = list(pool.map(lambda _: one(url, args.model, args.random_output_len), range(args.num_prompts)))
    wall = time.monotonic() - t0
    ttfts = [t for t in got if t is not None]
    result = {"stub": True, "completed": len(ttfts), "failed": len(got) - len(ttfts),
              "p50_ttft_ms": nearest_rank(ttfts, 0.5) * 1000 if ttfts else 0.0,
              "p99_ttft_ms": nearest_rank(ttfts, 0.99) * 1000 if ttfts else 0.0,
              "output_throughput": len(ttfts) * args.random_output_len / wall}
    os.makedirs(args.result_dir, exist_ok=True)
    with open(os.path.join(args.result_dir, args.result_filename), "w") as handle:
        json.dump(result, handle)
    print(json.dumps(result))


if __name__ == "__main__":
    main()
