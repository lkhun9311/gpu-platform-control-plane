#!/usr/bin/env bash
# What a vLLM engine does to its running streams when the kubelet stops it, on the CPU build of the release the study runs.
#
# Usage: hack/autoscale-late/sigterm-cpu.sh OUT        needs docker, the image and the model below in the local caches; no GPU and no network
#
# Each case starts one engine, opens three long streams, sends SIGTERM a second after their first tokens and counts how they ended.
# "whole" is a stream that carried its finish_reason "length" and its [DONE]; anything else was cut.
# The two cases differ in one argument, so a difference is that argument's.
set -euo pipefail
OUT=${1:?name a directory for the record}
IMAGE=vllm/vllm-openai-cpu:v0.27.1-x86_64
MODEL=Qwen/Qwen2.5-0.5B-Instruct
PORT=${PORT:-18765}
mkdir -p "$OUT"
name=autoscale-sigterm-$$
trap 'docker rm -f "$name" >/dev/null 2>&1 || true' EXIT
case_run() { # NAME [ARGS...]
  local label=$1
  shift
  docker rm -f "$name" >/dev/null 2>&1 || true
  # The port is published on loopback only, and the engine is told that the hub is offline.
  docker run -d --name "$name" --cpus 6 --memory 12g --shm-size 1g -p "127.0.0.1:$PORT:8000" -e HF_HUB_OFFLINE=1 -e VLLM_CPU_KVCACHE_SPACE=1 \
    -v "$HOME/.cache/huggingface:/root/.cache/huggingface:ro" "$IMAGE" "$MODEL" --max-model-len 4096 --max-num-seqs 8 "$@" >/dev/null
  local up=""
  for _ in $(seq 120); do
    curl -fsS -o /dev/null "http://127.0.0.1:$PORT/health" 2>/dev/null && { up=1; break; }
    sleep 2
  done
  [[ -n "$up" ]] || { docker logs "$name" 2>&1 | tail -20 >&2; echo "sigterm-cpu.sh: $label never became healthy" >&2; exit 2; }
  python3 -I - "$label" "$PORT" "$MODEL" "$name" <<'PY' | tee "$OUT/$label.json"
import json, subprocess, sys, threading, time, urllib.request
label, port, model, name = sys.argv[1:]
N, TOKENS = 3, 300
first, out = [None] * N, [None] * N

def stream(i):
    body = {"model": model, "prompt": f"{i}. Once upon a time", "max_tokens": TOKENS, "min_tokens": TOKENS, "ignore_eos": True, "temperature": 0, "stream": True}
    r = {"chunks": 0, "finish": None, "done": False, "error": None}
    out[i] = r
    try:
        req = urllib.request.Request(f"http://127.0.0.1:{port}/v1/completions", json.dumps(body).encode(), {"Content-Type": "application/json"})
        with urllib.request.urlopen(req, timeout=120) as resp:
            for line in resp:
                if not line.startswith(b"data: "):
                    continue
                if line.strip() == b"data: [DONE]":
                    r["done"] = True
                    break
                first[i] = first[i] or time.time()
                r["chunks"] += 1
                d = json.loads(line[6:])
                r["finish"] = (d.get("choices") or [{}])[0].get("finish_reason") or r["finish"]
                r["error"] = d.get("error") or r["error"]
    except Exception as e:
        r["error"] = f"{type(e).__name__}: {e}"
    r["end"] = time.time()

ts = [threading.Thread(target=stream, args=(i,)) for i in range(N)]
[t.start() for t in ts]
while not all(first):
    if any("end" in r for r in out):
        sys.exit(f"a stream ended before every stream had a token: {[r['error'] for r in out if 'end' in r]}")
    time.sleep(0.05)
time.sleep(1)
if any("end" in r for r in out):
    sys.exit("a stream had ended before the signal, so the case shows nothing")
sent = time.time()
subprocess.run(["docker", "kill", "--signal=TERM", name], check=True, stdout=subprocess.DEVNULL)
[t.join() for t in ts]
for r in out:
    r["ended_after_signal_s"] = round(r.pop("end") - sent, 1)
code = subprocess.run(["docker", "wait", name], capture_output=True, text=True, timeout=60).stdout.strip()
whole = sum(r["done"] and r["finish"] == "length" for r in out)
print(json.dumps({"case": label, "streams": N, "whole": whole, "cut": N - whole, "exit_code": code, "each": out}, indent=1))
PY
  docker logs "$name" 2>&1 | grep -F '[shutdown]' >"$OUT/$label.log" || true
}
case_run default
case_run shutdown-timeout-25 --shutdown-timeout=25
