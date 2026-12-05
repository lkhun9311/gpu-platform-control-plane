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
#   - round 1 puts vLLM on node A and Triton on node B, round 2 swaps them, and the rounds are reported apart.
# What it records as operational cost: image size, Pod creation to Ready, resident memory, and the files each needs.
#
# Environment: CONTEXT, OUT (this phase's directory), DEADLINE (epoch seconds this phase must end by).
set -uo pipefail
: "${CONTEXT:?}" "${OUT:?}" "${DEADLINE:?}"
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
mkdir -p "$OUT"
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

mapfile -t NODES < <(k get nodes -o json | python3 -c '
import json, sys
for n in json.load(sys.stdin)["items"]:
    if int(n["status"].get("allocatable", {}).get("nvidia.com/gpu", "0")) >= 1:
        print(n["metadata"]["name"])' | sort)
[[ ${#NODES[@]} == 2 ]] || stop "expected two GPU nodes, found ${#NODES[@]}"
printf '%s\n' "${NODES[@]}" >"$OUT/gpu-nodes.txt"

k create namespace "$NS" >>"$OUT/triton.log" 2>&1
# One list of engine settings: the measured A10G profile's, minus priority scheduling, which Triton's backend does not expose.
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
     "gpu_memory_utilization": 0.90, "enable_prefix_caching": false, "max_num_batched_tokens": 512, "async_scheduling": false}
EOF
VLLM_ARGS='["--model=Qwen/Qwen2.5-3B-Instruct","--revision='"$REVISION"'","--dtype=half","--max-model-len=16384","--max-num-seqs=64","--gpu-memory-utilization=0.90","--no-enable-prefix-caching","--max-num-batched-tokens=512","--no-async-scheduling","--port=8000"]'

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
  k -n "$NS" delete pod "$name" --ignore-not-found --wait=true >>"$OUT/triton.log" 2>&1
  k -n "$NS" apply -f - >>"$OUT/triton.log" 2>&1 <<EOF || return 1
{"apiVersion":"v1","kind":"Pod","metadata":{"name":"$name","labels":{"app":"$name"}},
 "spec":{"nodeName":"$node","restartPolicy":"Never",
  "tolerations":[{"key":"nvidia.com/gpu","operator":"Exists","effect":"NoSchedule"}],
  "volumes":[{"name":"repo","configMap":{"name":"triton-model"}},{"name":"shm","emptyDir":{"medium":"Memory","sizeLimit":"2Gi"}}],
  "containers":[{"name":"engine",$spec,"resources":{"limits":{"nvidia.com/gpu":1}}}]}}
EOF
  k -n "$NS" apply -f - >>"$OUT/triton.log" 2>&1 <<EOF
{"apiVersion":"v1","kind":"Service","metadata":{"name":"$name"},"spec":{"selector":{"app":"$name"},"ports":[{"port":8000,"targetPort":8000}]}}
EOF
}

# client NODE: the benchmark client's Pod on NODE, without a GPU, so it can sit beside the idle engine.
client() {
  k -n "$NS" apply -f - >>"$OUT/triton.log" 2>&1 <<EOF
{"apiVersion":"v1","kind":"Pod","metadata":{"name":"client-$1"},
 "spec":{"nodeName":"$1","restartPolicy":"Never","tolerations":[{"key":"nvidia.com/gpu","operator":"Exists","effect":"NoSchedule"}],
  "containers":[{"name":"client","image":"$VLLM_IMAGE","command":["sleep","infinity"],"resources":{"requests":{"cpu":"1","memory":"2Gi"}}}]}}
EOF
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
  ((($(left)) > WAIT_READY + 900)) || stop "round $round would not finish before the phase's deadline"
  log "round $round: vllm on $vnode, triton on $tnode"
  engine vllm "$vnode" || stop "create vllm"
  engine triton "$tnode" || stop "create triton"
  for p in vllm triton; do
    # Every wait is cut at the phase's deadline, less a minute for the stop, so a slow start cannot eat the teardown reserve.
    wait_s=$(($(left) - 60))
    ((wait_s > WAIT_READY)) && wait_s=$WAIT_READY
    ((wait_s > 0)) || stop "round $round: no time left to wait for $p"
    k -n "$NS" wait --for=condition=Ready "pod/$p" --timeout="${wait_s}s" >>"$OUT/triton.log" 2>&1 || {
      k -n "$NS" logs "$p" --tail=200 >"$OUT/round$round-$p-failed.log" 2>&1
      stop "round $round: $p not Ready within ${wait_s}s"
    }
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
    k -n "$NS" wait --for=condition=Ready "pod/client-$n" --timeout="${wait_s}s" >>"$OUT/triton.log" 2>&1 || stop "client on $n not Ready"
  done
  for target in vllm triton; do
    if [[ "$target" == vllm ]]; then cnode=$tnode; else cnode=$vnode; fi
    # Each server names the model its own way: vLLM by its Hugging Face id, Triton by its repository directory.
    # The tokenizer is the same Hugging Face id for both, so the prompts are tokenized alike.
    if [[ "$target" == triton ]]; then served=qwen; else served=$MODEL; fi
    for c in $CONCURRENCY; do
      log "round $round: $target at concurrency $c, client on $cnode"
      # No benchmark may outlive the phase: it gets what is left, less a minute for copying its result.
      budget=$(($(left) - 60))
      ((budget > 60)) || stop "round $round: no time left for $target at $c"
      timeout "$budget" kubectl --context "$CONTEXT" -n "$NS" exec "client-$cnode" -- vllm bench serve --backend openai-chat --base-url "http://$target.$NS.svc:8000" \
        --endpoint /v1/chat/completions --model "$served" --tokenizer "$MODEL" --dataset-name random \
        --random-input-len "$INPUT_LEN" --random-output-len "$OUTPUT_LEN" --num-prompts "$PROMPTS" --max-concurrency "$c" \
        --ignore-eos --seed "$SEED" --percentile-metrics ttft,tpot,itl,e2el --metric-percentiles 50,99 \
        --save-result --result-dir /tmp/bench --result-filename "r$round-$target-c$c.json" \
        >"$OUT/round$round-$target-c$c.txt" 2>&1 || stop "round $round: the client against $target at $c failed"
      k -n "$NS" exec "client-$cnode" -- cat "/tmp/bench/r$round-$target-c$c.json" >"$OUT/round$round-$target-c$c.json" ||
        stop "round $round: could not copy the result for $target at $c"
    done
  done
  for p in vllm triton; do
    k -n "$NS" exec "$p" -- sh -c 'cat /sys/fs/cgroup/memory.current 2>/dev/null || cat /sys/fs/cgroup/memory/memory.usage_in_bytes' \
      >"$OUT/round$round-$p-memory-bytes.txt" 2>&1
    k -n "$NS" logs "$p" >"$OUT/round$round-$p.log" 2>&1
  done
done
k -n "$NS" delete pod vllm triton "client-${NODES[0]}" "client-${NODES[1]}" --wait=true >>"$OUT/triton.log" 2>&1
python3 -I "$(dirname "$0")/score_triton.py" "$OUT" >"$OUT/triton-table.txt" 2>"$OUT/score-triton.err" || stop "score_triton.py failed"
log "triton phase complete"
