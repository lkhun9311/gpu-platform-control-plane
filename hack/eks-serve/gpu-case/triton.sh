#!/usr/bin/env bash
# Phase (b) of the GPU case: Triton Inference Server's vLLM backend against plain vLLM, the same vLLM release, model,
# engine settings, client and concurrency sweep, on the two GPU nodes the session qualified.
#
# Called by run.sh after the routing cells have released both cards.
# It buys nothing and destroys nothing.
#
# Fairness, by construction:
#   - both images carry vLLM 0.31.0 (Triton 26.10's label com.nvidia.vllm.version=0.31.0+88641915), pinned by digest;
#   - the engine settings are one list, rendered as vLLM flags for one and as model.json for the other;
#   - one client, `vllm bench serve` from the plain vLLM image, sends the same random dataset (seed fixed) to both
#     OpenAI-compatible endpoints, at concurrency 1, 4 and 16;
#   - the client runs in its own Pod on the node of the engine not being measured, so it never shares a node with its
#     target and always crosses the same network hop (codex review: inside the vLLM Pod it competed with one target only);
#   - round 1 puts vLLM on node A and Triton on node B, round 2 swaps them, and the rounds are reported apart;
#   - each round runs TRITON_SWEEPS sweeps, and the engine measured first alternates from one sweep to the next;
#   - both servers decode greedily with vLLM's own sampling defaults, not the model's generation_config.json.
# What it records as operational cost: image size, Pod creation to Ready, resident memory, and the files each needs.
#
# Environment: CONTEXT, OUT (this phase's directory), DEADLINE (epoch seconds this phase must end by), and
# TRITON_SWEEPS (sweeps per round, 1 to 5, default 1).
set -uo pipefail
: "${CONTEXT:?}" "${OUT:?}" "${DEADLINE:?}"
SWEEPS="${TRITON_SWEEPS:-1}"
# One sweep is both engines at the three concurrencies; on 2026-12-08 round 1's took 1,358s (triton.log), of which the
# client's own durations were 1,233s, so a sweep is budgeted 1,500s.
SWEEP_BUDGET=1500
NS=gpu-case-engines
MODEL=Qwen/Qwen2.5-3B-Instruct
REVISION=aa8e72537993ba99e69dfaafa59ed015b17504d1
VLLM_IMAGE=vllm/vllm-openai@sha256:c1c9f6fd5c109ba7f0546a59f5b2f15fb87f64c77782e90a27b648b42a8e67c3
TRITON_IMAGE=nvcr.io/nvidia/tritonserver@sha256:3f35350e228d03398df05b61aa16562d50de02e8b626c7ab210663364e80ad7b
CONCURRENCY="1 4 16"
PROMPTS=200
INPUT_LEN=1024
OUTPUT_LEN=128
SEED=2026
WAIT_READY=1500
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
k() { kubectl --context "$CONTEXT" --request-timeout=30s "$@"; }
log() { printf '%s  %s\n' "$(date -u +%Y-%m-%dT%H:%M:%SZ)" "$*" | tee -a "$OUT/triton.log"; }
# A stop releases both cards first, because run.sh goes on to the Open WebUI phase, whose engines need them.
stop() {
  log "STOP: $*"
  printf '%s\n' "$*" >"$OUT/STOPPED"
  k -n "$NS" delete pod --all --wait=true --timeout=300s >>"$OUT/triton.log" 2>&1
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

k create namespace "$NS" >>"$OUT/triton.log" 2>&1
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
    spec='"image":"'"$VLLM_IMAGE"'","args":'"$VLLM_ARGS"',"ports":[{"containerPort":8000}],
      "readinessProbe":{"httpGet":{"path":"/health","port":8000},"periodSeconds":5}'
  else
    # The OpenAI-compatible frontend ships in the image (recorded by triton-frontend-check.txt before purchase).
    spec='"image":"'"$TRITON_IMAGE"'","command":["python3","/opt/tritonserver/python/openai/openai_frontend/main.py",
      "--model-repository","/models","--tokenizer","'"$MODEL"'","--openai-port","8000"],
      "ports":[{"containerPort":8000}],"volumeMounts":[{"name":"repo","mountPath":"/models/qwen/1/model.json","subPath":"model.json"},
      {"name":"repo","mountPath":"/models/qwen/config.pbtxt","subPath":"config.pbtxt"},{"name":"shm","mountPath":"/dev/shm"}],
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
    {"name":"stub","configMap":{"name":"triton-stub","optional":true}}],
  "containers":[{"name":"engine",$spec,$GPU_LIMIT}]}}
EOF
  k -n "$NS" apply -f - >>"$OUT/triton.log" 2>&1 <<EOF
{"apiVersion":"v1","kind":"Service","metadata":{"name":"$name"},"spec":{"selector":{"app":"$name"},"ports":[{"port":8000,"targetPort":8000}]}}
EOF
}

# client NODE: the benchmark client's Pod on NODE, without a GPU, so it can sit beside the idle engine.
# It runs the vLLM image too, so it takes the same VLLM_PORT if the link variables are on.
client() {
  local image=$VLLM_IMAGE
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

for round in 1 2; do
  if ((round == 1)); then vnode=${NODES[0]}; tnode=${NODES[1]}; else vnode=${NODES[1]}; tnode=${NODES[0]}; fi
  ((($(left)) > WAIT_READY + SWEEP_BUDGET * SWEEPS)) || stop "round $round would not finish before the phase's deadline"
  log "round $round: vllm on $vnode, triton on $tnode"
  # Round 2 swaps the nodes, so each engine's new node is the one where the other engine still holds the only card.
  # On 2026-12-08 vllm was created on triton's node while round 1's triton was still there.
  # The Pod names its node, so no scheduler waited for the card, and the kubelet failed it at admission
  # (UnexpectedAdmissionError, requested 1, available 0).
  # Both engines are gone before either is created again.
  k -n "$NS" delete pod vllm triton --ignore-not-found --wait=true --timeout=300s >>"$OUT/triton.log" 2>&1 ||
    stop "round $round: the previous round's engines were not removed"
  engine vllm "$vnode" || stop "create vllm"
  engine triton "$tnode" || stop "create triton"
  for p in vllm triton; do
    # Every wait is cut at the phase's deadline, less a minute for the stop, so a slow start cannot eat the teardown reserve.
    wait_s=$(($(left) - 60))
    ((wait_s > WAIT_READY)) && wait_s=$WAIT_READY
    ((wait_s > 0)) || stop "round $round: no time left to wait for $p"
    why="$(wait_ready "$p" "$wait_s")" || {
      capture_failure "$p" "round$round"
      stop "round $round: $p: $why"
    }
    log "round $round: $p Ready"
  done
  for p in vllm triton; do
    echo "$p $(ready_seconds "$p")" >>"$OUT/round$round-ready-seconds.txt"
    k -n "$NS" get pod "$p" -o jsonpath='{.status.containerStatuses[0].imageID}{"\n"}' >>"$OUT/round$round-image-ids.txt"
  done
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
  for n in "${NODES[@]}"; do
    client "$n" || stop "create the client on $n"
    wait_s=$(($(left) - 60))
    ((wait_s > 900)) && wait_s=900
    ((wait_s > 0)) || stop "round $round: no time left to wait for the client on $n"
    why="$(wait_ready "client-$n" "$wait_s")" || {
      capture_failure "client-$n" "round$round"
      stop "round $round: client on $n: $why"
    }
    # vLLM 0.31.0's completions client sends repetition_penalty, and Triton 26.10 answers every such request 422.
    # bench-client-patch.py drops the field from requests to Triton only; the stub client sends no such field.
    if [[ -z "$STUB_IMAGE" ]]; then
      why="$(k -n "$NS" exec -i "client-$n" -- python3 - <"$(dirname "$0")/bench-client-patch.py" 2>&1)" ||
        stop "round $round: could not patch the client on $n: $why"
      log "round $round: client on $n: $why"
    fi
  done
  for sweep in $(seq 1 "$SWEEPS"); do
  # The engine measured first alternates from one sweep to the next, counted across both rounds.
  # On 2026-12-08 vLLM ran first in both rounds, so the gap could not be told apart from the order.
  if (((((round - 1) * SWEEPS + sweep) % 2) == 1)); then order="vllm triton"; else order="triton vllm"; fi
  # One sweep keeps the 2026-12-08 file names, so that run's archive is read as it was written.
  if ((SWEEPS == 1)); then tag="round$round"; else tag="round$round-s$sweep"; fi
  log "round $round: sweep $sweep of $SWEEPS, order $order"
  for target in $order; do
    if [[ "$target" == vllm ]]; then cnode=$tnode; else cnode=$vnode; fi
    # Each server names the model its own way: vLLM by its Hugging Face id, Triton by its repository directory.
    # The tokenizer is the same Hugging Face id for both, so the prompts are tokenized alike.
    if [[ "$target" == triton ]]; then served=qwen; else served=$MODEL; fi
    for c in $CONCURRENCY; do
      log "round $round: sweep $sweep: $target at concurrency $c, client on $cnode"
      # No benchmark may outlive the phase: it gets what is left, less a minute for copying its result.
      budget=$(($(left) - 60))
      ((budget > 60)) || stop "round $round: no time left for $target at $c"
      # Both servers are measured on /v1/completions.
      # `--backend openai-chat` sends the content as a list of text parts; vLLM accepts that, but Triton 26.10's
      # frontend passes the list to the Qwen chat template, which raises TypeError.
      # On 2026-12-08 that failed all 600 Triton requests of round 1 with HTTP 500.
      # A completion takes the prompt as it is, with no chat template on either server, so both see the same tokens.
      timeout "$budget" kubectl --context "$CONTEXT" -n "$NS" exec "client-$cnode" -- "${BENCH[@]}" --backend openai --base-url "http://$target.$NS.svc:8000" \
        --endpoint /v1/completions --model "$served" --tokenizer "$MODEL" --dataset-name random \
        --random-input-len "$INPUT_LEN" --random-output-len "$OUTPUT_LEN" --num-prompts "$PROMPTS" --max-concurrency "$c" \
        --ignore-eos --seed "$SEED" --temperature 0 --percentile-metrics ttft,tpot,itl,e2el --metric-percentiles 50,99 \
        --save-result --save-detailed --result-dir /tmp/bench --result-filename "$tag-$target-c$c.json" \
        >"$OUT/$tag-$target-c$c.txt" 2>&1 || stop "round $round: the client against $target at $c failed"
      k -n "$NS" exec "client-$cnode" -- cat "/tmp/bench/$tag-$target-c$c.json" >"$OUT/$tag-$target-c$c.json" ||
        stop "round $round: could not copy the result for $target at $c"
      # The client exits 0 with every request failed, so its result is read before it is kept as a measurement.
      # On 2026-12-08 three Triton results with 0 completed and 200 failed were kept, and their zero latencies looked like data.
      done_n="$(python3 -I -c 'import json, sys; print(json.load(open(sys.argv[1])).get("completed", 0))' "$OUT/$tag-$target-c$c.json" 2>&1)"
      [[ "$done_n" == "$PROMPTS" ]] ||
        stop "round $round: $target at $c completed ${done_n} of $PROMPTS requests; see $tag-$target-c$c.txt"
    done
  done
  done
  for p in vllm triton; do
    k -n "$NS" exec "$p" -- sh -c 'cat /sys/fs/cgroup/memory.current 2>/dev/null || cat /sys/fs/cgroup/memory/memory.usage_in_bytes' \
      >"$OUT/round$round-$p-memory-bytes.txt" 2>&1
    k -n "$NS" logs "$p" >"$OUT/round$round-$p.log" 2>&1
  done
done
k -n "$NS" delete pod vllm triton "client-${NODES[0]}" "client-${NODES[1]}" --wait=true >>"$OUT/triton.log" 2>&1
python3 -I "$(dirname "$0")/score_triton.py" "$OUT" "$SWEEPS" >"$OUT/triton-table.txt" 2>"$OUT/score-triton.err" || stop "score_triton.py failed"
log "triton phase complete"
