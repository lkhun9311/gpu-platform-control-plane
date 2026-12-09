#!/usr/bin/env bash
# Drives the GPU case's Triton phase (hack/eks-serve/gpu-case/triton.sh) Pod specs and readiness wait without a cluster.
#
# WHY THIS EXISTS
#
# On 2026-12-06 the paid Triton phase stopped at "round 1: vllm not Ready within 1500s".
# Its Pod and its Service were both named vllm, so the kubelet gave the container VLLM_PORT=tcp://<cluster IP>:8000,
# and vLLM 0.31.0 refused to start on it (gpu-case/triton/round1-vllm-failed.log).
# The Pod had restartPolicy Never and sat Failed for 17 minutes while kubectl wait ran out its 1500s on two cards.
#
# WHAT IT REFUSES
#
#   - an engine or client Pod that takes the Services' link variables
#   - a readiness wait that keeps waiting on a container that has terminated or a Pod that has failed
#   - a failed wait that leaves no Pod YAML, describe, events and full log behind
#   - GPU memory utilization that differs between the servers, or that asks for more than the 18.97 GiB vLLM found free
#     inside the Triton container on both paid attempts of 2026-12-07
#
# WHAT IT DOES NOT ESTABLISH
#
# That vLLM and Triton start on a card: that needs the paid run.
# rehearse-triton-kind.sh runs the whole phase on kind with stub engines.
set -uo pipefail

cd "$(dirname "$0")/../.."

failures=0
say() { echo; echo "== $*"; }
ok() { echo "   ok: $*"; }
bad() {
	echo "   FAIL: $*" >&2
	failures=$((failures + 1))
}

SRC=hack/eks-serve/gpu-case/triton.sh
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT

extract() {
	awk -v fn="$1" '
		$0 ~ "^" fn "\\(\\) \\{" { inside = 1 }
		inside { print }
		inside && /^\}/ { exit }
	' "$SRC"
}

for fn in engine client pod_state wait_ready capture_failure; do
	extract "$fn" >>"$WORK/fn.sh"
	grep -q "^$fn() {" "$WORK/fn.sh" || bad "$fn was not extracted from $SRC; the harness is testing nothing"
done

# The stub kubectl: an applied object is saved, a Pod read returns STUB_POD, and the rest print a marker.
cat >"$WORK/env.sh" <<'EOF'
NS=gpu-case-engines
MODEL=Qwen/Qwen2.5-3B-Instruct
VLLM_IMAGE=vllm/vllm-openai@sha256:0
TRITON_IMAGE=nvcr.io/nvidia/tritonserver@sha256:0
VLLM_ARGS='["--port=8000"]'
POLL=1
GPU_LIMIT='"resources":{"limits":{"nvidia.com/gpu":1}}'
k() {
  case "$*" in
    *" apply -f -"*) n=$(ls "$OUT"/applied-*.json 2>/dev/null | wc -l); cat >"$OUT/applied-$n.json" ;;
    *" get pod "*" -o json"*) cat "$STUB_POD" ;;
    *" get pod "*" -o yaml"*) echo "kind: Pod" ;;
    *" describe pod "*) echo "Name: stub" ;;
    *" get events"*) echo "LAST SEEN   TYPE   REASON" ;;
    *" logs "*) echo "ValueError: VLLM_PORT 'tcp://10.0.0.1:8000' appears to be a URI." ;;
    *) : ;;
  esac
}
EOF

say "every Pod the phase creates refuses the Services' link variables"
OUT="$WORK/specs" STUB_POD=/dev/null bash -c '
	mkdir -p "$OUT"
	. "$1"; . "$2"
	engine vllm node-a; engine triton node-b; client node-a
' _ "$WORK/env.sh" "$WORK/fn.sh"
pods=0
for f in "$WORK"/specs/applied-*.json; do
	kind=$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["kind"])' "$f" 2>/dev/null) || {
		bad "$f does not parse as JSON"
		continue
	}
	[[ "$kind" == Pod ]] || continue
	pods=$((pods + 1))
	name=$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["metadata"]["name"])' "$f")
	if python3 -c 'import json,sys; sys.exit(0 if json.load(open(sys.argv[1]))["spec"].get("enableServiceLinks") is False else 1)' "$f"; then
		ok "$name: enableServiceLinks false"
	else
		bad "$name takes the link variables, so a Service named vllm hands it VLLM_PORT=tcp://..."
	fi
done
((pods == 3)) && ok "three Pods rendered" || bad "$pods Pods rendered, not three"

pod_json() {
	python3 -c '
import json, sys
phase, state, ready = sys.argv[1:4]
st = {"waiting": {"reason": "ContainerCreating"}} if state == "waiting" else \
     {"running": {}} if state == "running" else \
     {"terminated": {"exitCode": 1, "reason": "Error"}}
print(json.dumps({"status": {"phase": phase, "containerStatuses": [{"name": "engine", "state": st, "restartCount": 0}],
                             "conditions": [{"type": "Ready", "status": ready}]}}))' "$@"
}

# wait_in_stub PHASE STATE READY SECONDS: runs wait_ready on a Pod in that state and prints "rc elapsed reason".
wait_in_stub() {
	local d="$WORK/wait-$1-$2-$3"
	mkdir -p "$d"
	pod_json "$1" "$2" "$3" >"$d/pod.json"
	OUT="$d" STUB_POD="$d/pod.json" bash -c '
		. "$1"; . "$2"
		t0=$SECONDS
		why="$(wait_ready vllm "$3")" && rc=0 || rc=$?
		echo "$rc $((SECONDS - t0)) $why"
	' _ "$WORK/env.sh" "$WORK/fn.sh" "$4"
}

say "a Ready Pod"
read -r rc secs why <<<"$(wait_in_stub Running running True 30)"
[[ "$rc" == 0 ]] && ok "ready, $secs s" || bad "a Ready Pod was refused: $why"

say "the run's Pod: restartPolicy Never, container terminated with an error"
read -r rc secs why <<<"$(wait_in_stub Failed terminated False 30)"
if [[ "$rc" != 0 ]] && ((secs < 10)); then ok "refused in ${secs}s, not at the 30s limit: $why"; else bad "rc $rc after ${secs}s: $why"; fi
read -r rc secs why <<<"$(wait_in_stub Running terminated False 30)"
if [[ "$rc" != 0 ]] && ((secs < 10)); then ok "a terminated container in a Running Pod is refused at once too"; else bad "rc $rc after ${secs}s: $why"; fi

say "a Pod still starting is waited on until the limit"
read -r rc secs why <<<"$(wait_in_stub Pending waiting False 3)"
if [[ "$rc" != 0 ]] && ((secs >= 3)); then ok "refused after ${secs}s: $why"; else bad "rc $rc after ${secs}s: $why"; fi

say "a failed wait leaves what explains it"
OUT="$WORK/capture" bash -c 'mkdir -p "$OUT"; . "$1"; . "$2"; capture_failure vllm round1' _ "$WORK/env.sh" "$WORK/fn.sh"
for f in pod.yaml describe.txt events.txt log.txt; do
	[[ -s "$WORK/capture/round1-vllm-failed/$f" ]] && ok "round1-vllm-failed/$f" || bad "no round1-vllm-failed/$f"
done

say "both servers ask for the same GPU memory, and it fits what Triton leaves free on an A10G"
# The paid runs of 2026-12-07 measured 18.97 of 22.3 GiB free inside the Triton container, twice.
mapfile -t utils < <(grep -oE '"gpu_memory_utilization": [0-9.]+|--gpu-memory-utilization=[0-9.]+' "$SRC" | grep -oE '[0-9.]+$')
if ((${#utils[@]} != 2)); then
	bad "expected the setting twice in $SRC, found ${#utils[@]}"
elif [[ "${utils[0]}" != "${utils[1]}" ]]; then
	bad "model.json asks for ${utils[0]} and the vLLM flags for ${utils[1]}"
elif awk -v u="${utils[0]}" 'BEGIN { exit !(u * 22.3 < 18.97) }'; then
	ok "both ${utils[0]}: $(awk -v u="${utils[0]}" 'BEGIN { printf "%.2f", u * 22.3 }') GiB of the 18.97 GiB free"
else
	bad "${utils[0]} asks for $(awk -v u="${utils[0]}" 'BEGIN { printf "%.2f", u * 22.3 }') GiB; Triton leaves 18.97 GiB free"
fi

say "both engines are removed before a round creates either, so the swap never lands on a card still held"
# On 2026-12-08 round 2 created vllm on the node round 1's triton still held, and the kubelet failed it at admission.
loop=$(grep -n '^for round in 1 2; do$' "$SRC" | cut -d: -f1)
del=$(grep -n 'delete pod vllm triton --ignore-not-found --wait=true' "$SRC" | cut -d: -f1 | head -1)
first=$(grep -n '^  engine vllm "\$vnode"' "$SRC" | cut -d: -f1)
if [[ -n "$loop" && -n "$del" && -n "$first" ]] && ((loop < del && del < first)); then
	ok "inside the round loop, both engines are deleted (line $del) before vllm is created (line $first)"
else
	bad "the round loop does not delete both engines before creating one: loop=$loop delete=$del create=$first"
fi
if sed -n "${del:-1},${first:-1}p" "$SRC" | grep -q 'stop "round \$round: the previous round'"'"'s engines were not removed"'; then
	ok "a delete that does not finish stops the round"
else
	bad "a delete that does not finish is not a stop"
fi

say "both servers are measured on /v1/completions, and a result short of every request is a stop"
# On 2026-12-08 every Triton chat failed with HTTP 500 and its result files were kept as measurements.
if grep -q -- '--backend openai --base-url' "$SRC" && grep -q -- '--endpoint /v1/completions ' "$SRC" &&
	! grep -v '^[[:space:]]*#' "$SRC" | grep -q -- 'openai-chat\|/v1/chat/completions'; then
	ok "the client uses --backend openai on /v1/completions, and nothing sends a chat"
else
	bad "the client still sends a chat, or not on /v1/completions"
fi
if grep -q '\[\[ "\$done_n" == "\$PROMPTS" \]\] ||' "$SRC" &&
	grep -A1 '\[\[ "\$done_n" == "\$PROMPTS" \]\] ||' "$SRC" | grep -q 'stop "round \$round: \$target at \$c completed'; then
	ok "a result whose completed count is not the number sent stops the round"
else
	bad "a result with failed requests is not a stop"
fi
# The stubs reproduce the failure: the Triton stub refuses list content as the real frontend did, and the client stub
# counts refused requests instead of crashing, so the guard above has something to catch in the kind rehearsal.
STUB="$(dirname "$SRC")/triton-stub"
port=$((20000 + RANDOM % 20000))
python3 -I "$STUB/engine.py" --port "$port" --refuse-list-content >/dev/null 2>&1 &
stub_pid=$!
for _ in $(seq 50); do curl -fs -o /dev/null "http://127.0.0.1:$port/health" && break; sleep 0.1; done
bench() { python3 -I "$STUB/bench.py" --base-url "http://127.0.0.1:$port" --endpoint "$1" --model m --random-output-len 2 \
	--num-prompts 4 --max-concurrency 2 --result-dir "$WORK/bench" --result-filename "$2.json" >/dev/null 2>&1; }
bench /v1/chat/completions chat
bench /v1/completions completions
kill "$stub_pid" 2>/dev/null
chat=$(python3 -I -c 'import json,sys; d=json.load(open(sys.argv[1])); print(d["completed"], d["failed"])' "$WORK/bench/chat.json" 2>&1)
comp=$(python3 -I -c 'import json,sys; d=json.load(open(sys.argv[1])); print(d["completed"], d["failed"])' "$WORK/bench/completions.json" 2>&1)
[[ "$chat" == "0 4" ]] && ok "the Triton stub refuses list-content chats, and the client stub records 0 completed, 4 failed" ||
	bad "list-content chats against the Triton stub: completed failed = $chat"
[[ "$comp" == "4 0" ]] && ok "completions against the Triton stub: 4 completed, 0 failed" ||
	bad "completions against the Triton stub: completed failed = $comp"

# On 2026-12-08 Triton 26.10 answered the real client's completions 422, for the repetition_penalty vLLM 0.31.0 adds.
# The stubs cannot show that, so the patch is tested on the real client's function, copied from the paid run's Pod.
PATCH="$(dirname "$SRC")/bench-client-patch.py"
FIX=hack/test/triton-phase/vllm-0.31.0-openai-completions.py
cp "$FIX" "$WORK/erf.py"
out="$(python3 -I "$PATCH" "$WORK/erf.py" 2>&1)"
if [[ "$out" == patched:* ]] && ! grep -q '^        "repetition_penalty": 1.0,$' "$WORK/erf.py" && python3 -I -m py_compile "$WORK/erf.py"; then
	ok "the client's completions function is patched and still compiles"
else
	bad "patching the v0.31.0 client: $out"
fi
# The patched line itself decides per URL: a request to Triton drops the field, one to vLLM keeps it as sent before.
line="$(grep -F '"//triton." in api_url' "$WORK/erf.py" | sed -E 's/^ +//; s/,$//')"
got="$(python3 -I -c 'import sys
for api_url in ("http://triton.gpu-case-engines.svc:8000/v1/completions", "http://vllm.gpu-case-engines.svc:8000/v1/completions"):
    print(sorted(eval("{" + sys.argv[1] + "}")))' "$line" 2>&1)"
[[ "$got" == $'[]\n[\'repetition_penalty\']' ]] && ok "a request to Triton omits repetition_penalty, one to vLLM keeps it" ||
	bad "the patched payload line per URL: $got"
out="$(python3 -I "$PATCH" "$WORK/erf.py" 2>&1)"
[[ "$out" == "already patched:"* ]] && ok "a second patch changes nothing" || bad "a second patch: $out"
cp "$FIX" "$WORK/twice.py"
grep '^        "repetition_penalty": 1.0,$' "$FIX" >>"$WORK/twice.py"
cp "$WORK/twice.py" "$WORK/twice.orig"
out="$(python3 -I "$PATCH" "$WORK/twice.py" 2>&1)"
(($? == 1)) && cmp -s "$WORK/twice.py" "$WORK/twice.orig" && grep -q "found it 2 times" <<<"$out" &&
	ok "a client with the line twice is refused and left unchanged" || bad "a doubled line: $out"
sed 's/api_url = request_func_input.api_url/url = request_func_input.api_url/' "$FIX" >"$WORK/noname.py"
out="$(python3 -I "$PATCH" "$WORK/noname.py" 2>&1)"
(($? == 1)) && grep -q "does not name api_url" <<<"$out" && ok "a client without api_url is refused" || bad "no api_url: $out"
if grep -q 'exec -i "client-$n" -- python3 - <"$(dirname "$0")/bench-client-patch.py"' "$SRC" &&
	grep -A1 'bench-client-patch.py" 2>&1)" ||' "$SRC" | grep -q 'stop "round $round: could not patch the client'; then
	ok "the phase patches each paid client and stops if it cannot"
else
	bad "triton.sh does not patch each client, or goes on when the patch fails"
fi

say "both servers decode greedily with vLLM's defaults, and the engine measured first alternates by sweep"
# On 2026-12-08 vLLM took its sampling from the model's generation_config.json, what Triton used was not recorded, and
# vLLM ran first in both rounds.
grep -q -- '"--generation-config=vllm"' "$SRC" && grep -q '"generation_config": "vllm"' "$SRC" &&
	ok "both servers ignore the model's generation_config.json" || bad "a server still takes the model's sampling defaults"
grep -q -- '--seed "$SEED" --temperature 0 ' "$SRC" && ok "the client asks both servers for temperature 0" ||
	bad "the client does not send temperature 0"
grep -q -- '--save-result --save-detailed ' "$SRC" && ok "each result keeps the generated texts" ||
	bad "results do not keep the generated texts"
grep -q 'score_triton.py" "$OUT" "$SWEEPS"' "$SRC" && ok "the scorer is told the number of sweeps" ||
	bad "the scorer is not told the number of sweeps"
# The order rule, copied from the runner, over two rounds of three sweeps: three each way, never the same twice running.
rule="$(grep -E '^\s+if \(\(\(\(\(round - 1\) \* SWEEPS \+ sweep\) % 2\) == 1\)\); then order="vllm triton"; else order="triton vllm"; fi$' "$SRC")"
if [[ -n "$rule" ]]; then
	orders="$(SWEEPS=3 bash -c 'for round in 1 2; do for sweep in 1 2 3; do '"$rule"'; echo "${order%% *}"; done; done')"
	[[ "$(tr '\n' ' ' <<<"$orders")" == "vllm triton vllm triton vllm triton " ]] &&
		ok "over two rounds of three sweeps the first engine alternates, three times each" ||
		bad "first engines over 2 x 3 sweeps: $(tr '\n' ' ' <<<"$orders")"
else
	bad "the order rule was not found in $SRC"
fi
for v in 0 6 x; do
	out="$(CONTEXT=none OUT="$WORK/sw-$v" DEADLINE=0 TRITON_SWEEPS=$v bash "$SRC" 2>&1)" && rc=0 || rc=$?
	((rc != 0)) && grep -q "TRITON_SWEEPS must be 1 to 5" <<<"$out" && ok "TRITON_SWEEPS=$v is refused before anything runs" ||
		bad "TRITON_SWEEPS=$v: exit $rc, $out"
done

echo
if ((failures)); then
	echo "check-triton-phase: $failures failure(s)" >&2
	exit 1
fi
echo "check-triton-phase: every check passed"
