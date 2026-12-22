#!/usr/bin/env bash
# Phase (b) of the GPU case: Triton Inference Server's OpenAI frontend over its vLLM backend against vLLM's own OpenAI
# server, both from the one Triton image, with the same model, engine settings, client and sweep, on the two GPU nodes
# the session qualified.
#
# Called by run.sh after the routing cells have released both cards.
# It buys nothing and destroys nothing.
#
# Why both arms run the Triton image: the 2026-12-09 run compared vllm/vllm-openai v0.31.0 (upstream db9527a4, CUDA
# 13.0.2) with Triton 26.10, whose vLLM is NVIDIA's build 0.31.0+88641915.nv26.10 (CUDA 13.4.3, numpy pinned below 2),
# so its 1.8% could not be split between the serving path and the build.
# No upstream vllm-openai image carries that build, and NGC's vllm:26.10 differs from the Triton image in numpy, scipy,
# openai and httpx, so the only vLLM server with the same bits is `vllm serve` inside the Triton image itself.
#
# Fairness, by construction:
#   - both arms run TRITON_IMAGE, pinned by digest: `vllm serve` for one, Triton's OpenAI frontend for the other, and
#     the scorer refuses a round whose two Pods report different image IDs or different engine configuration lines;
#   - the engine settings are one list, rendered as vLLM flags for one and as model.json for the other;
#   - one client, `vllm bench serve` from the stock vLLM image, sends the same random dataset (seed fixed) to both
#     OpenAI-compatible endpoints, at concurrency 1, 4 and 16, for each shape in SHAPES;
#   - the client's tokenizer is the model's files at REVISION, the revision both engines load, and its patch fails any
#     request whose server-reported prompt or completion tokens differ from what it sent and asked for;
#   - the client runs in its own Pod on the node of the engine not being measured, so it never shares a node with its
#     target and always crosses the same network hop; the idle engine's CPU time during each cell is recorded, because
#     the client shares its node, and that idle engine is the other arm;
#   - every round deploys both engines afresh, odd rounds with vLLM on the first node and even rounds swapped, and the
#     engine measured first alternates by pairs of rounds, so with four rounds each node assignment runs once with each
#     engine first, and the rounds are the independent replicates the scorer's intervals count;
#   - before a round's cells, an unscored warm-up of 16 requests runs against each engine, with the token check on, so a
#     server that misreports tokens stops the phase in its first minutes;
#   - both servers decode greedily with vLLM's own sampling defaults, not the model's generation_config.json.
# What it records as operational cost: image size, Pod creation to Ready, resident memory, and the files each needs.
#
# Environment: CONTEXT, OUT (this phase's directory), DEADLINE (epoch seconds this phase must end by),
# TRITON_ROUNDS (fresh deployments, 2, 4 or 6, default 4) and TRITON_SWEEPS (sweeps per round, 1 to 5, default 1).
set -uo pipefail
: "${CONTEXT:?}" "${OUT:?}" "${DEADLINE:?}"
ROUNDS="${TRITON_ROUNDS:-4}"
SWEEPS="${TRITON_SWEEPS:-1}"
# One sweep is both engines at every cell of SHAPES.
# The 1,024/128 shape took 1,233s of client time for both engines on 2026-12-09 (round*-s*-*-c*.json durations).
# The rest is estimated from that run's tok/s of 60, 197 and 495 at concurrency 1, 4 and 16: the 256/512 shape about
# 200, 250 and 200s per engine, and the output-length series about 70, 140 and 270s per engine.
# So a sweep is about 3,400s, budgeted 4,000s; eks-gitops-session.sh and run.sh read this line.
SWEEP_BUDGET=4000
# Before a round's cells: the client Pods, the patch, the tokenizer download and the two warm-ups.
# On 2026-12-09 the clients were ready 295 s after the engines, with the image pull (triton.log); the clients are now
# created with the engines, so their pull overlaps the engines' start, and 600 s leaves room for the rest.
ROUND_SETUP=600
# The longest cell is about 430 s (200 prompts of 128 tokens at concurrency 1 and 60 tok/s on 2026-12-09); a cell is cut
# at 1,200 s, so a stalled stream or exec stops the phase in twenty minutes, not at the phase's deadline.
CELL_CAP=1200
NS=gpu-case-engines
MODEL=Qwen/Qwen2.5-3B-Instruct
REVISION=aa8e72537993ba99e69dfaafa59ed015b17504d1
# The client only, which is not under test; it is the image the 2026-12-09 client ran.
CLIENT_IMAGE=vllm/vllm-openai@sha256:c1c9f6fd5c109ba7f0546a59f5b2f15fb87f64c77782e90a27b648b42a8e67c3
TRITON_IMAGE=nvcr.io/nvidia/tritonserver@sha256:3f35350e228d03398df05b61aa16562d50de02e8b626c7ab210663364e80ad7b
# name:input tokens:output tokens:concurrency=prompts,...; score_triton_isolate.py's SHAPES mirrors this list.
# i1024o128 is 2026-12-09's shape, and its concurrency 16 cell is the registered primary comparison, given 600 prompts
# (about 155 s per engine) because it decides the result; its concurrency 1 cell is cut to 96, where greedy decoding
# varies little from request to request.
# i256o512 is a second shape at the same three concurrencies; its prompt counts are cut at concurrency 1 and 4, where
# 200 prompts of 512 tokens would take about 27 and 9 minutes per engine.
# At concurrency 1 greedy decoding varies little from request to request (2026-12-09: 0.04% across six sweeps of 200),
# so fewer prompts there cost precision in the tail, which is reported only descriptively, not in the mean.
# len128, len256 and len512 are the output-length series: the same 32 prompts of 1,024 tokens at concurrency 1 (the
# same seed and count give the same prompts), so only the output length changes and Triton's extra time can be split
# into a part per request and a part per output token.
SHAPES="i1024o128:1024:128:1=96,4=200,16=600 i256o512:256:512:1=24,4=96,16=192 len128:1024:128:1=32 len256:1024:256:1=32 len512:1024:512:1=32"
SEED=2026
# The slowest start on 2026-12-09 was Triton's 481 s from Pod creation to Ready, with the image pull (round*-ready-seconds.txt).
# Four rounds wait four times, so the wait is cut from 1,500 to 900 s, which keeps the session's TTL inside one credential.
WAIT_READY=900
# The readiness wait reads the Pod this often, so a container that exits is seen within one period, not at WAIT_READY.
POLL=10
GPU_LIMIT='"resources":{"limits":{"nvidia.com/gpu":1}}'
BENCH=(vllm bench serve)
# TRITON_STUB_IMAGE is set only by rehearse-triton-kind.sh: a Python image stands in for both servers and the client,
# with the scripts in triton-stub/, on the kind nodes named by TRITON_NODES, and without a GPU.
# Every other line of the phase runs as on the paid cluster, which is what the rehearsal is for.
STUB_IMAGE="${TRITON_STUB_IMAGE:-}"
if [[ -n "$STUB_IMAGE" ]]; then
  : "${TRITON_NODES:?a stub run names its two nodes}"
  GPU_LIMIT='"resources":{}'
  BENCH=(python3 /stub/bench.py)
fi
mkdir -p "$OUT"
[[ "$SWEEPS" =~ ^[1-5]$ ]] || { echo "TRITON_SWEEPS must be 1 to 5, not '$SWEEPS'" | tee "$OUT/STOPPED" >&2; exit 1; }
# An odd count would leave one node assignment with an extra round, so the node effect would not cancel in the mean.
[[ "$ROUNDS" =~ ^[246]$ ]] || { echo "TRITON_ROUNDS must be 2, 4 or 6, not '$ROUNDS'" | tee "$OUT/STOPPED" >&2; exit 1; }
# CALL_END is the wall-clock second no cluster call may run past, and K_CAP the longest one call may take.
# kubectl's --request-timeout bounds one request, not a stalled exec, cp or watch stream, so k kills the call itself.
# The phase's work ends by DEADLINE, and a stop's release of the cards may take one bounded deletion past it.
CALL_END=$DEADLINE
K_CAP=300
export CALL_END K_CAP
k() {
  local b=$((CALL_END - $(date +%s)))
  ((b > K_CAP)) && b=$K_CAP
  if ((b <= 0)); then
    echo "k: no time left before $CALL_END for: $*" >&2
    return 124
  fi
  # The one timeout that owns kubectl: in the caller's process group, and killed 3 s after a TERM it ignores.
  # --request-timeout, measured with kubectl v1.36.3 on kind at 5 s: it does not cut an exec, busy or silent, or a
  # port-forward, and wait --for=condition and --for=delete keep their own --timeout, but logs -f is cut at it.
  # So nothing follows logs through k, and check-bounded-calls.sh refuses a call that would.
  timeout --foreground -k 3 "$b" kubectl --context "$CONTEXT" --request-timeout=30s "$@"
}
log() { printf '%s  %s\n' "$(date -u +%Y-%m-%dT%H:%M:%SZ)" "$*" | tee -a "$OUT/triton.log"; }
# RELEASE_S is the release's own window, which may run past DEADLINE: the next phase needs the cards.
RELEASE_S=330
# release_cards deletes every Pod of the phase and succeeds only once a read finds none left, all within RELEASE_S.
# A deletion that fails or times out says nothing about the cards, so only the read that finds no Pod counts.
release_cards() {
  local pods
  CALL_END=$(($(date +%s) + RELEASE_S))
  K_CAP=$RELEASE_S k -n "$NS" delete pod --all --wait=true --timeout=300s >>"$OUT/triton.log" 2>&1
  while :; do
    if pods="$(K_CAP=30 k -n "$NS" get pod -o name 2>>"$OUT/triton.log")" && [[ -z "$pods" ]]; then
      return 0
    fi
    (($(date +%s) + 5 < CALL_END)) || return 1
    sleep 5
  done
}
# A stop releases both cards first, because run.sh goes on to the Open WebUI phase, whose engines need them.
# A release already confirmed is not repeated, since it would open a second RELEASE_S window past DEADLINE for nothing.
CARDS_RELEASED=""
stop() {
  log "STOP: $*"
  printf '%s\n' "$*" >"$OUT/STOPPED"
  [[ -n "$CARDS_RELEASED" ]] || release_cards ||
    printf '%s\n' "and the phase's Pods were still there after ${RELEASE_S} s" >>"$OUT/STOPPED"
  exit 1
}
left() { echo $((DEADLINE - $(date +%s))); }

if [[ -n "$STUB_IMAGE" ]]; then
  read -r -a NODES <<<"$TRITON_NODES"
else
  mapfile -t NODES < <(k get nodes -o json | python3 -c '
import json, sys
for n in json.load(sys.stdin)["items"]:
    if int(n["status"].get("allocatable", {}).get("nvidia.com/gpu", "0")) >= 1:
        print(n["metadata"]["name"])' | sort)
fi
[[ ${#NODES[@]} == 2 ]] || stop "expected two GPU nodes, found ${#NODES[@]}"
printf '%s\n' "${NODES[@]}" >"$OUT/gpu-nodes.txt"
# The image both arms must report; a stub rehearsal runs its Python image as both.
echo "${STUB_IMAGE:-$TRITON_IMAGE}" >"$OUT/pinned-image.txt"

# The scripts that produced this directory, so a table can be traced to the code that made and scored it.
(cd "$(dirname "$0")" && sha256sum triton.sh bench-client-patch.py score_triton_isolate.py engine-hook/sitecustomize.py \
  triton-stub/*.py) >"$OUT/tooling-sha256.txt" 2>&1
k create namespace "$NS" >>"$OUT/triton.log" 2>&1
# Both engines import engine-hook/sitecustomize.py, which prints the configuration each engine resolved.
k -n "$NS" create configmap engine-hook --from-file="$(dirname "$0")/engine-hook/sitecustomize.py" >>"$OUT/triton.log" 2>&1 ||
  stop "engine hook"
if [[ -n "$STUB_IMAGE" ]]; then
  k -n "$NS" create configmap triton-stub --from-file="$(dirname "$0")/triton-stub" >>"$OUT/triton.log" 2>&1 || stop "stub scripts"
fi
# One list of engine settings: the measured A10G profile's, minus priority scheduling, which Triton's backend does not expose.
# GPU memory utilization is 0.80, not the profile's 0.90, and the same for both servers.
# Inside the Triton container vLLM found 18.97 of 22.3 GiB free on 2026-12-07 at 10:52Z and at 14:36Z, on two nodes,
# so its startup check refused 0.90 (20.07 GiB) both times; 0.80 asks for 17.84 GiB.
k -n "$NS" apply -f - >>"$OUT/triton.log" 2>&1 <<EOF || stop "model repository"
apiVersion: v1
kind: ConfigMap
metadata: {name: triton-model}
data:
  config.pbtxt: |
    backend: "vllm"
    instance_group [{ count: 1, kind: KIND_MODEL }]
  model.json: |
    {"model": "$MODEL", "revision": "$REVISION", "dtype": "half", "max_model_len": 16384, "max_num_seqs": 64,
     "gpu_memory_utilization": 0.80, "enable_prefix_caching": false, "max_num_batched_tokens": 512, "async_scheduling": false,
     "generation_config": "vllm"}
EOF
# generation_config=vllm on both servers: on 2026-12-08 vLLM took temperature 0.7, top_k 20 and top_p 0.8 from the
# model's generation_config.json (its repetition_penalty 1.05 was overridden by the client's 1.0), and what Triton
# sampled with was not recorded.
# With vLLM's own defaults on both and the client's temperature 0, both decode greedily with no repetition penalty.
VLLM_ARGS='["--model=Qwen/Qwen2.5-3B-Instruct","--revision='"$REVISION"'","--dtype=half","--max-model-len=16384","--max-num-seqs=64","--gpu-memory-utilization=0.80","--no-enable-prefix-caching","--max-num-batched-tokens=512","--no-async-scheduling","--generation-config=vllm","--port=8000"]'

# engine NAME NODE: one engine pinned to one node, created fresh, and its creation-to-Ready time recorded.
engine() {
  local name=$1 node=$2 spec
  if [[ "$name" == vllm ]]; then
    # The Triton image's own vLLM, started the way vllm/vllm-openai starts it (its entrypoint is `vllm serve`).
    # The command replaces the image's entrypoint script, as it does for the Triton arm below, so neither runs it.
    # It gets the same /dev/shm as the Triton arm, so the two Pods differ only in what they run.
    spec='"image":"'"$TRITON_IMAGE"'","command":["vllm","serve"],"args":'"$VLLM_ARGS"',"ports":[{"containerPort":8000}],
      "env":[{"name":"PYTHONPATH","value":"/gpucase-hook"}],
      "volumeMounts":[{"name":"shm","mountPath":"/dev/shm"},{"name":"hook","mountPath":"/gpucase-hook"}],
      "readinessProbe":{"httpGet":{"path":"/health","port":8000},"periodSeconds":5}'
  else
    # The OpenAI-compatible frontend ships in the image (recorded by triton-frontend-check.txt before purchase).
    spec='"image":"'"$TRITON_IMAGE"'","command":["python3","/opt/tritonserver/python/openai/openai_frontend/main.py",
      "--model-repository","/models","--tokenizer","'"$MODEL"'","--openai-port","8000"],
      "env":[{"name":"PYTHONPATH","value":"/gpucase-hook"}],
      "ports":[{"containerPort":8000}],"volumeMounts":[{"name":"repo","mountPath":"/models/qwen/1/model.json","subPath":"model.json"},
      {"name":"repo","mountPath":"/models/qwen/config.pbtxt","subPath":"config.pbtxt"},{"name":"shm","mountPath":"/dev/shm"},
      {"name":"hook","mountPath":"/gpucase-hook"}],
      "readinessProbe":{"httpGet":{"path":"/health/ready","port":8000},"periodSeconds":5}'
  fi
  if [[ -n "${STUB_IMAGE:-}" ]]; then
    # The vLLM stub refuses a URI in VLLM_PORT as vLLM 0.31.0 does (vllm/envs.py, get_vllm_port), the check that
    # stopped the 2026-12-06 run, so the rehearsal fails where the paid run failed if the link variables come back.
    # Triton's own reading of TRITON_* variables is not known, so its stub checks none of them.
    # The Triton stub refuses a chat whose content is a list of parts, as Triton 26.10's frontend did on 2026-12-08.
    local refuse=""
    [[ "$name" == vllm ]] && refuse=',"--refuse-uri-vllm-port"'
    [[ "$name" == triton ]] && refuse=',"--refuse-list-content"'
    spec='"image":"'"$STUB_IMAGE"'","command":["python3","/stub/engine.py","--port","8000"'"$refuse"'],
      "ports":[{"containerPort":8000}],"volumeMounts":[{"name":"stub","mountPath":"/stub"}],
      "readinessProbe":{"httpGet":{"path":"'"$([[ $name == vllm ]] && echo /health || echo /health/ready)"'","port":8000},"periodSeconds":5}'
  fi
  k -n "$NS" delete pod "$name" --ignore-not-found --wait=true >>"$OUT/triton.log" 2>&1
  # enableServiceLinks is off because the Service below shares the Pod's name.
  # For a Service named vllm the kubelet would set VLLM_PORT=tcp://<cluster IP>:8000 in every later container, and
  # vLLM reads VLLM_PORT as its own port: on 2026-12-06 it refused to start on it, and the phase lost both rounds.
  # Nothing here reaches another Pod through those variables; the client uses the Service's DNS name.
  k -n "$NS" apply -f - >>"$OUT/triton.log" 2>&1 <<EOF || return 1
{"apiVersion":"v1","kind":"Pod","metadata":{"name":"$name","labels":{"app":"$name"}},
 "spec":{"nodeName":"$node","restartPolicy":"Never","enableServiceLinks":false,
  "tolerations":[{"key":"nvidia.com/gpu","operator":"Exists","effect":"NoSchedule"}],
  "volumes":[{"name":"repo","configMap":{"name":"triton-model"}},{"name":"shm","emptyDir":{"medium":"Memory","sizeLimit":"2Gi"}},
    {"name":"hook","configMap":{"name":"engine-hook"}},
    {"name":"stub","configMap":{"name":"triton-stub","optional":true}}],
  "containers":[{"name":"engine",$spec,$GPU_LIMIT}]}}
EOF
  k -n "$NS" apply -f - >>"$OUT/triton.log" 2>&1 <<EOF
{"apiVersion":"v1","kind":"Service","metadata":{"name":"$name"},"spec":{"selector":{"app":"$name"},"ports":[{"port":8000,"targetPort":8000}]}}
EOF
}

# client NODE: the benchmark client's Pod on NODE, without a GPU, so it can sit beside the idle engine.
# It runs the stock vLLM image, so it takes the same VLLM_PORT if the link variables are on.
client() {
  local image=$CLIENT_IMAGE
  [[ -n "${STUB_IMAGE:-}" ]] && image=$STUB_IMAGE
  k -n "$NS" apply -f - >>"$OUT/triton.log" 2>&1 <<EOF
{"apiVersion":"v1","kind":"Pod","metadata":{"name":"client-$1"},
 "spec":{"nodeName":"$1","restartPolicy":"Never","enableServiceLinks":false,
  "tolerations":[{"key":"nvidia.com/gpu","operator":"Exists","effect":"NoSchedule"}],
  "volumes":[{"name":"stub","configMap":{"name":"triton-stub","optional":true}}],
  "containers":[{"name":"client","image":"$image","command":["sleep","infinity"],"volumeMounts":[{"name":"stub","mountPath":"/stub"}],
    "resources":{"requests":{"cpu":"1","memory":"2Gi"}}}]}}
EOF
}

# pod_state NAME prints "ready", "waiting <why>" or "failed <why>" for one Pod.
# A container that has terminated counts as failed whatever the phase says, because with restartPolicy Never it will
# not start again, and the 2026-12-06 run waited 17 minutes on exactly such a Pod.
pod_state() {
  k -n "$NS" get pod "$1" -o json 2>>"$OUT/triton.log" | python3 -c '
import json, sys
try:
    p = json.load(sys.stdin)
except ValueError:
    print("waiting the Pod could not be read")
    sys.exit(0)
st = p.get("status", {})
for c in st.get("containerStatuses") or []:
    t = (c.get("state") or {}).get("terminated")
    if t:
        print("failed container %s terminated: %s, exit code %s" % (c.get("name"), t.get("reason"), t.get("exitCode")))
        sys.exit(0)
if st.get("phase") in ("Failed", "Succeeded"):
    print("failed the Pod is " + st["phase"])
elif any(c.get("type") == "Ready" and c.get("status") == "True" for c in st.get("conditions") or []):
    print("ready")
else:
    w = [((c.get("state") or {}).get("waiting") or {}).get("reason") for c in st.get("containerStatuses") or []]
    print("waiting " + (", ".join(x for x in w if x) or st.get("phase", "no phase")))
'
}

# wait_ready NAME SECONDS succeeds when the Pod is Ready, and fails at once on a terminated container or a failed Pod.
# On failure it prints why, for the stop line.
wait_ready() {
  local name=$1 end=$((SECONDS + $2)) s=""
  while :; do
    s="$(pod_state "$name")"
    case "$s" in
      ready) return 0 ;;
      failed*) echo "${s#failed }"; return 1 ;;
    esac
    ((SECONDS >= end)) && break
    sleep "$POLL"
  done
  echo "not Ready within ${2}s, last seen ${s#waiting }"
  return 1
}

# capture_failure NAME PREFIX saves what a failed wait needs to be explained, before the stop deletes the Pod.
# The 2026-12-06 run kept only the log's last 200 lines; status, events and describe were gone with the Pod.
capture_failure() {
  local d="$OUT/$2-$1-failed"
  mkdir -p "$d"
  k -n "$NS" get pod "$1" -o yaml >"$d/pod.yaml" 2>&1
  k -n "$NS" describe pod "$1" >"$d/describe.txt" 2>&1
  k -n "$NS" get events --sort-by=.lastTimestamp >"$d/events.txt" 2>&1
  k -n "$NS" logs "$1" --all-containers >"$d/log.txt" 2>&1
}

ready_seconds() {
  k -n "$NS" get pod "$1" -o json | python3 -c '
import json, sys, datetime
p = json.load(sys.stdin)
t0 = datetime.datetime.fromisoformat(p["metadata"]["creationTimestamp"].replace("Z", "+00:00"))
r = [c for c in p["status"].get("conditions", []) if c["type"] == "Ready" and c["status"] == "True"]
print(int((datetime.datetime.fromisoformat(r[0]["lastTransitionTime"].replace("Z", "+00:00")) - t0).total_seconds()) if r else "not-ready")'
}

# idle_cpu_usec POD prints the CPU time, in microseconds, the Pod's container has used since it started, or "unreadable".
idle_cpu_usec() {
  k -n "$NS" exec "$1" -- sh -c 'sed -n "s/^usage_usec //p" /sys/fs/cgroup/cpu.stat' 2>/dev/null | grep -E '^[0-9]+$' ||
    echo unreadable
}

# run_cell TARGET CLIENT_NODE CELL INPUT OUTPUT CONCURRENCY PROMPTS: one `vllm bench serve` run, its result and prompt log
# copied, and the result checked before it is kept; a check that fails stops the phase.
run_cell() {
  local target=$1 cnode=$2 cell=$3 input_len=$4 output_len=$5 c=$6 prompts=$7 served tokenizer budget why idle before after
  log "round $round: $cell: $prompts prompts, client on $cnode"
  # Each server names the model its own way: vLLM by its Hugging Face id, Triton by its repository directory.
  # Triton's --tokenizer serves its chat template only; a completion's prompt is tokenized by the vLLM engine in either
  # arm, at REVISION, and the client counts it with the same files.
  if [[ "$target" == triton ]]; then served=qwen; idle=vllm; else served=$MODEL; idle=triton; fi
  tokenizer=/tmp/tokenizer
  [[ -n "$STUB_IMAGE" ]] && tokenizer=$MODEL
  # No benchmark may outlive the phase: it gets what is left, less a minute for copying its result.
  budget=$(($(left) - 60))
  ((budget > CELL_CAP)) && budget=$CELL_CAP
  ((budget > 60)) || stop "round $round: no time left for $cell"
  before=$(idle_cpu_usec "$idle")
  # Both servers are measured on /v1/completions.
  # `--backend openai-chat` sends the content as a list of text parts; vLLM accepts that, but Triton 26.10's
  # frontend passes the list to the Qwen chat template, which raises TypeError.
  # On 2026-12-08 that failed all 600 Triton requests of round 1 with HTTP 500.
  # A completion takes the prompt as it is, with no chat template on either server, so both see the same tokens.
  # GPUCASE_PROMPT_LOG makes the patched client log each prompt's sha256, so the scorer can show both arms got the same.
  # The client's run goes through k, whose cap is raised to the cell's budget, so it ends by that budget and DEADLINE and
  # is killed if it ignores its TERM.
  K_CAP=$budget k -n "$NS" exec "client-$cnode" -- env GPUCASE_PROMPT_LOG="/tmp/bench/$cell.prompts" \
    "${BENCH[@]}" --backend openai --base-url "http://$target.$NS.svc:8000" \
    --endpoint /v1/completions --model "$served" --tokenizer "$tokenizer" --dataset-name random \
    --random-input-len "$input_len" --random-output-len "$output_len" --num-prompts "$prompts" --max-concurrency "$c" \
    --ignore-eos --seed "$SEED" --temperature 0 --percentile-metrics ttft,tpot,itl,e2el --metric-percentiles 50,99 \
    --save-result --save-detailed --result-dir /tmp/bench --result-filename "$cell.json" \
    >"$OUT/$cell.txt" 2>&1 || stop "round $round: the client failed on $cell"
  after=$(idle_cpu_usec "$idle")
  echo "$idle $before $after" >"$OUT/$cell.idle-cpu.txt"
  k -n "$NS" exec "client-$cnode" -- cat "/tmp/bench/$cell.json" >"$OUT/$cell.json" ||
    stop "round $round: could not copy the result of $cell"
  k -n "$NS" exec "client-$cnode" -- cat "/tmp/bench/$cell.prompts" >"$OUT/$cell.prompts" ||
    stop "round $round: could not copy the prompt log of $cell"
  # The client exits 0 with every request failed, so its result is read before it is kept as a measurement.
  # On 2026-12-08 three Triton results with 0 completed and 200 failed were kept, and their zero latencies looked like data.
  # A request whose server-reported token counts differ from the client's fails in the patched client, so a short
  # count here can also mean the arms did not tokenize the same work; that is systematic, and the phase stops on it.
  why="$(python3 -I "$(dirname "$0")/score_triton_isolate.py" --cell "$OUT/$cell.json" "$prompts" "$input_len" "$output_len" "$c" 2>&1)" ||
    stop "round $round: $cell: $why; see $cell.txt"
}

for round in $(seq 1 "$ROUNDS"); do
  if ((round % 2 == 1)); then vnode=${NODES[0]}; tnode=${NODES[1]}; else vnode=${NODES[1]}; tnode=${NODES[0]}; fi
  ((($(left)) > WAIT_READY + ROUND_SETUP + SWEEP_BUDGET * SWEEPS)) || stop "round $round would not finish before the phase's deadline"
  log "round $round: vllm on $vnode, triton on $tnode"
  # Round 2 swaps the nodes, so each engine's new node is the one where the other engine still holds the only card.
  # On 2026-12-08 vllm was created on triton's node while round 1's triton was still there.
  # The Pod names its node, so no scheduler waited for the card, and the kubelet failed it at admission
  # (UnexpectedAdmissionError, requested 1, available 0).
  # Both engines are gone before either is created again.
  K_CAP=330 k -n "$NS" delete pod vllm triton --ignore-not-found --wait=true --timeout=300s >>"$OUT/triton.log" 2>&1 ||
    stop "round $round: the previous round's engines were not removed"
  engine vllm "$vnode" || stop "create vllm"
  engine triton "$tnode" || stop "create triton"
  # The clients need no card, so they are created now and pull their image while the engines start.
  # Later rounds find them already running, and the apply changes nothing.
  for n in "${NODES[@]}"; do
    client "$n" || stop "create the client on $n"
  done
  # Both engines share one wait of WAIT_READY, as the session's budget counts it, rather than one each.
  ready_by=$(($(date +%s) + WAIT_READY))
  for p in vllm triton; do
    # Every wait is cut at the phase's deadline, less a minute for the stop, so a slow start cannot eat the teardown reserve.
    wait_s=$(($(left) - 60))
    ((wait_s > ready_by - $(date +%s))) && wait_s=$((ready_by - $(date +%s)))
    ((wait_s > 0)) || stop "round $round: no time left to wait for $p"
    why="$(wait_ready "$p" "$wait_s")" || {
      capture_failure "$p" "round$round"
      stop "round $round: $p: $why"
    }
    log "round $round: $p Ready"
  done
  for p in vllm triton; do
    echo "$p $(ready_seconds "$p")" >>"$OUT/round$round-ready-seconds.txt"
    echo "$p $(k -n "$NS" get pod "$p" -o jsonpath='{.status.containerStatuses[0].imageID}')" >>"$OUT/round$round-image-ids.txt"
    # The engine prints its configuration once at start, so the lines are read now, before any log could rotate.
    k -n "$NS" logs "$p" 2>>"$OUT/triton.log" >"$OUT/round$round-$p-start.log"
    grep -m1 'Initializing a V1 LLM engine' "$OUT/round$round-$p-start.log" >"$OUT/round$round-$p-engine-config.txt"
    grep -m1 'GPUCASE-RESOLVED-CONFIG ' "$OUT/round$round-$p-start.log" >"$OUT/round$round-$p-resolved-config.txt"
  done
  # The comparison is the serving path's only if both arms ran the same bits with the same engine settings.
  # score_triton_isolate.py refuses the round afterwards; checking here as well stops before two cards are spent on it.
  why="$(python3 -I "$(dirname "$0")/score_triton_isolate.py" --identity "$OUT" "$round" 2>&1)" ||
    stop "round $round: the arms are not the same apart from the serving path: $why"
  log "round $round: same image and engine configuration on both arms"
  # Image size is an operational cost the comparison reports, so it is read from the kubelet's own list on each node.
  for p in vllm triton; do
    node=$(k -n "$NS" get pod "$p" -o jsonpath='{.spec.nodeName}')
    id=$(k -n "$NS" get pod "$p" -o jsonpath='{.status.containerStatuses[0].imageID}')
    k get node "$node" -o json | python3 -c '
import json, sys
want = sys.argv[1].split("@")[-1]
for im in json.load(sys.stdin)["status"].get("images", []):
    if any(want in n for n in im.get("names", [])):
        print(sys.argv[2], im["sizeBytes"])
        break
else:
    print(sys.argv[2], "not-listed")' "$id" "$p" >>"$OUT/round$round-image-bytes.txt"
  done
  setup_by=$(($(date +%s) + ROUND_SETUP))
  for n in "${NODES[@]}"; do
    wait_s=$(($(left) - 60))
    ((wait_s > setup_by - $(date +%s))) && wait_s=$((setup_by - $(date +%s)))
    ((wait_s > 0)) || stop "round $round: no time left to wait for the client on $n"
    why="$(wait_ready "client-$n" "$wait_s")" || {
      capture_failure "client-$n" "round$round"
      stop "round $round: client on $n: $why"
    }
    # vLLM 0.31.0's completions client sends repetition_penalty, and Triton 26.10 answers every such request 422.
    # bench-client-patch.py drops the field from requests to Triton only, and fails any request whose server-reported
    # token counts differ from what the client sent; the stub client sends no such field and checks the counts itself.
    if [[ -z "$STUB_IMAGE" ]]; then
      why="$(k -n "$NS" exec -i "client-$n" -- python3 - <"$(dirname "$0")/bench-client-patch.py" 2>&1)" ||
        stop "round $round: could not patch the client on $n: $why"
      log "round $round: client on $n: $why"
      # The client counts each prompt with its own tokenizer, and the patch holds the servers to that count.
      # Taken by name it would be the Hub's main branch, which can move; the engines load REVISION, so the client does.
      why="$(k -n "$NS" exec "client-$n" -- python3 -c '
import sys
from huggingface_hub import snapshot_download
print(snapshot_download(sys.argv[1], revision=sys.argv[2], local_dir="/tmp/tokenizer",
      allow_patterns=["config.json", "generation_config.json", "tokenizer.json", "tokenizer_config.json", "vocab.json", "merges.txt"]))
' "$MODEL" "$REVISION" 2>&1)" || stop "round $round: could not fetch the tokenizer at $REVISION on $n: $why"
      log "round $round: client on $n: tokenizer at $REVISION in $(tail -1 <<<"$why")"
    fi
  done
  # The unscored warm-up: 16 requests of the first shape at concurrency 4 against each engine.
  # It runs with the token check, so a server that reports other token counts than the client sent stops the phase
  # here, before the round's hour of cells.
  for target in vllm triton; do
    if [[ "$target" == vllm ]]; then cnode=$tnode; else cnode=$vnode; fi
    run_cell "$target" "$cnode" "warmup-round$round-$target" 1024 128 4 16
  done
  for sweep in $(seq 1 "$SWEEPS"); do
  # Within a pair of rounds the node assignment swaps and the first engine stays; the next pair flips the first engine.
  # So each assignment runs with each engine first, and neither the node nor the order rides with one arm.
  if (((((round - 1) / 2 * SWEEPS + sweep - 1) % 2) == 0)); then order="vllm triton"; else order="triton vllm"; fi
  tag="round$round-s$sweep"
  log "round $round: sweep $sweep of $SWEEPS, order $order"
  for spec in $SHAPES; do
  IFS=: read -r shape input_len output_len counts <<<"$spec"
  IFS=, read -r -a cells <<<"$counts"
  for target in $order; do
    if [[ "$target" == vllm ]]; then cnode=$tnode; else cnode=$vnode; fi
    for cp in "${cells[@]}"; do
      run_cell "$target" "$cnode" "$tag-$target-$shape-c${cp%%=*}" "$input_len" "$output_len" "${cp%%=*}" "${cp##*=}"
    done
  done
  # Once both arms have run the shape, their prompts and, at concurrency 1, their texts are compared, so a difference
  # stops the phase at the first shape that shows it, not after every cell has been paid for.
  for cp in "${cells[@]}"; do
    c=${cp%%=*}
    why="$(python3 -I "$(dirname "$0")/score_triton_isolate.py" --pair "$OUT/$tag-vllm-$shape-c$c.json" "$OUT/$tag-triton-$shape-c$c.json" "$c" 2>&1)" ||
      stop "round $round: $tag $shape c$c: $why"
  done
  done
  done
  for p in vllm triton; do
    k -n "$NS" exec "$p" -- sh -c 'cat /sys/fs/cgroup/memory.current 2>/dev/null || cat /sys/fs/cgroup/memory/memory.usage_in_bytes' \
      >"$OUT/round$round-$p-memory-bytes.txt" 2>&1
    k -n "$NS" logs "$p" >"$OUT/round$round-$p.log" 2>&1
  done
done
# The next phase may start only on cards Triton no longer holds, so a release that cannot be confirmed is a stop.
# It does not go through stop(), whose own release would add a second RELEASE_S past DEADLINE.
if ! release_cards; then
  log "STOP: the phase's Pods were still there ${RELEASE_S} s after their deletion"
  printf '%s\n' "the phase's Pods were still there ${RELEASE_S} s after their deletion" >"$OUT/STOPPED"
  exit 1
fi
CARDS_RELEASED=1
# The scorer's exit status is its verdict on the gates, so a refusal is a stop that names it, after the table is kept.
python3 -I "$(dirname "$0")/score_triton_isolate.py" "$OUT" "$ROUNDS" "$SWEEPS" >"$OUT/triton-table.txt" 2>"$OUT/score-triton.err" ||
  stop "score_triton_isolate.py exited $?: $(tail -1 "$OUT/score-triton.err")"
log "triton phase complete"
