#!/usr/bin/env bash
# Runs experiment A, prefix-aware routing: twelve cells, three routing policies over four frozen traces, two engines.
#
# The registration is docs/superpowers/specs/2026-10-27-prefix-aware-routing-design.md; score.py reads what this
# writes. It is called by hack/eks-gitops-session.sh with STUDY=prefixroute, inside the armed lifecycle once both
# GPU nodes are qualified, and by rehearse-kind.sh against two stub engines. It buys nothing and destroys nothing.
#
# Environment:
#   CONTEXT          kube context (required; never guessed)
#   EXDIR            the session's evidence directory (required); the study writes under $EXDIR/prefix-route-study
#   STUDY_DEADLINE   epoch seconds by which the session must begin its teardown (required)
#   GW_NS            default gpu-platform-control-plane-system
#   WAIT_ENGINE      seconds for two fresh engines to come up (default 1200)
#   FIRST_START      seconds for the engines' first start, before any cell (default 1500; the session budgets it)
#   TEARDOWN_RESERVE seconds kept free before STUDY_DEADLINE (default 2400; the session passes 600)
#   STUDY_REHEARSAL  set to 1 only by rehearse-kind.sh: status is written by that script for stub engines
#   SCORE_ARGS       passed to score.py; only the rehearsal sets it, to its stubs' cache capacity
#   PREFIX_CELLS     block:arm pairs to run, a subset of the registered twelve kept in their order; only STUDY=gpucase
#                    sets it (hack/prefix-route/2026-12-04-gpu-case/README.md), and its own scorer judges them
#   ROUTING_STUDY    unset for the prefix study above; "2x2" runs the routing 2×2 instead
#                    (hack/prefix-route/2026-12-09-routing-2x2/README.md): PrefixAffinity and PendingPrefill on engines
#                    rendered at max_num_batched_tokens 512 and 2048, blocks shared-942 and shared-945, eight cells,
#                    scored by hack/eks-serve/gpu-case/score_routing.py
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO="$(cd "$HERE/../../.." && pwd)"
: "${CONTEXT:?CONTEXT must name the cluster}" "${EXDIR:?EXDIR must be set}" "${STUDY_DEADLINE:?STUDY_DEADLINE must be set}"
GW_NS="${GW_NS:-gpu-platform-control-plane-system}"
WAIT_ENGINE="${WAIT_ENGINE:-1200}"
FIRST_START="${FIRST_START:-1500}"
TEARDOWN_RESERVE="${TEARDOWN_RESERVE:-2400}"
STUDY_REHEARSAL="${STUDY_REHEARSAL:-}"
SCORE_ARGS="${SCORE_ARGS:-}"
ROUTING_STUDY="${ROUTING_STUDY:-}"
STUDY_ID=prefix-route-2026-10-27
NS=prefix-route
ENGINES=(qwen-a qwen-b)
COLLECTOR_NS=prefix-route-collector
# shellcheck source=hack/eks-serve/prefix-route-study/collector.env
. "$HERE/collector.env"
# shellcheck source=hack/eks-serve/harness-bin.sh
. "$REPO/hack/eks-serve/harness-bin.sh"
COLLECTOR_IMAGE="busybox@sha256:bdf57e528e45e4433820e045b29b4597825a1c9e38353532d90a01445013f82e"
MODEL=Qwen/Qwen2.5-3B-Instruct
# The registered blocks and, per block, the Latin-square arm order (design page, "Each cell"; score.py's ORDER).
BLOCKS=(shared-941 shared-942 shared-943 control-944)
declare -A ORDER=(
  [shared-941]="RoundRobin LeastQueue PrefixAffinity"
  [shared-942]="LeastQueue PrefixAffinity RoundRobin"
  [shared-943]="PrefixAffinity RoundRobin LeastQueue"
  [control-944]="RoundRobin LeastQueue PrefixAffinity"
)
FROZEN="$HERE/frozen-traces.sha256"
SCORER="$HERE/score.py"
# The profile each engine budget renders; the prefix study never changes the template's.
declare -A BUDGET_PROFILE=([512]=v0.27.1-a10g-prefix-cache [2048]=v0.27.1-a10g-prefix-cache-mbt2048)
case "$ROUTING_STUDY" in
  "") ;;
  2x2)
    STUDY_ID=routing-2x2-2026-12-09
    BLOCKS=(shared-942 shared-945)
    # The registration's order: within a block each policy runs once before the other at each budget, PrefixAffinity
    # takes the first and last places, and the budget that runs first alternates between the blocks.
    # The 2026-12-08 run put LeastQueue first in both blocks, which its own limits named as unbalanced.
    ORDER=(
      [shared-942]="PrefixAffinity-mbt512 PendingPrefill-mbt512 PendingPrefill-mbt2048 PrefixAffinity-mbt2048"
      [shared-945]="PrefixAffinity-mbt2048 PendingPrefill-mbt2048 PendingPrefill-mbt512 PrefixAffinity-mbt512"
    )
    FROZEN="$HERE/frozen-traces-routing-2x2.sha256"
    SCORER="$HERE/../gpu-case/score_routing.py"
    ;;
  *) echo "ROUTING_STUDY='$ROUTING_STUDY' is not unset or 2x2" >&2; exit 1 ;;
esac
# arm_policy ARM: the routing policy an arm sets; a prefix-study arm is the policy itself.
arm_policy() { echo "${1%-mbt*}"; }
# arm_budget ARM: the engine's max_num_batched_tokens an arm asks for, or nothing for a prefix-study arm.
arm_budget() {
  if [[ "$1" == *-mbt* ]]; then echo "${1##*-mbt}"; fi
}
# A cell: two engine starts, 600 s of replay, the idle waits and the export; the registration's 1,500 s.
CELL_BUDGET=1500
# What a cell keeps after its fresh engines are up: the replay, the idle waits and the export.
# fresh_pods gives the engines whatever is left of the cell beyond this, capped by WAIT_ENGINE.
CELL_AFTER_FRESH=900
FRESH_BUDGET=$((CELL_BUDGET - CELL_AFTER_FRESH))
((FRESH_BUDGET > WAIT_ENGINE)) && FRESH_BUDGET=$WAIT_ENGINE
# A first-start weight download over half the fresh budget stops the study before its first cell.
# A cell starts fresh engines, which download the weights again unless the operator gives them a node cache.
# The runner records which cache volume each engine got, from the operator's engine-weight-cache annotation, beside the download time.
# On 2026-12-07 the time outside the download, from the cell's start to vLLM serving, was 116 and 131 s.
# Half the budget leaves room for that and for the download being slower in a cell than it was at the first start.
# On 2026-12-06 the downloads took 37 to 39 s, and on 2026-12-07 360 to 372 s, after which a cell missed its 600 s.
DOWNLOAD_LIMIT=$((FRESH_BUDGET / 2))
# A subset names only registered blocks and arms, so a typo cannot silently run nothing.
for c in ${PREFIX_CELLS:-}; do
  [[ " ${BLOCKS[*]} " == *" ${c%%:*} "* && " ${ORDER[${c%%:*}]:-} " == *" ${c#*:} "* ]] ||
    { echo "PREFIX_CELLS entry '$c' is not a registered block and arm" >&2; exit 1; }
done
OUT="$EXDIR/prefix-route-study"
mkdir -p "$OUT/cells" "$OUT/traces"
printf '%s\n' "$STUDY_ID" >"$OUT/study-id.txt"

# CALL_END is the wall-clock second no cluster call may run past, and K_CAP the longest one call may take.
# kubectl's --request-timeout bounds one request, not a stalled exec, cp or watch stream, so k kills the call itself.
# The study's work ends by the teardown reserve, and a stop's by STUDY_DEADLINE.
CALL_END=$((STUDY_DEADLINE - TEARDOWN_RESERVE))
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
log() { printf '%s  %s\n' "$(date -u +%Y-%m-%dT%H:%M:%S.%3NZ)" "$*" | tee -a "$OUT/run.log"; }
# A stop ends the study; the cells already written are kept, and score.py scores every block that completed.
stop() {
  CALL_END=$STUDY_DEADLINE
  log "STOP: $*"
  printf '%s\n' "$*" >"$OUT/STOPPED"
  # Scored even so: a failure a completed block shows stands whatever stopped the study (design, "Verdict rules").
  # shellcheck disable=SC2086
  python3 "$SCORER" "$OUT" $SCORE_ARGS >"$OUT/verdict.txt" 2>"$OUT/score.err" || true
  exit 1
}
# A command that fails outside any `|| stop` ends the script through set -e, which skips stop().
# On 2026-12-07 one kubectl exec hit a TLS handshake timeout that way, and the study ended with no STOPPED and no verdict.
# This writes STOPPED instead and attempts the scoring stop() does.
# The command it names is $BASH_COMMAND, the last one bash ran, which for a wrapper such as k() is the wrapper's body.
# A STOPPED left by an earlier run into the same directory makes it return without writing one.
# An ERR trap would not do: without errtrace it misses failures inside functions, and with it, command substitutions
# that are allowed to fail would each write a STOPPED.
on_exit() {
  local rc=$? cmd=$BASH_COMMAND
  ((rc == 0)) || [[ -e "$OUT/STOPPED" ]] && return
  trap - EXIT
  stop "unhandled exit $rc after: $cmd"
}
trap on_exit EXIT
# A TERM or HUP would otherwise end the shell without an exit status the handler can see, and leave no STOPPED.
trap 'exit 143' TERM
trap 'exit 129' HUP
in_collector() { k -n "$COLLECTOR_NS" exec collector -- "$@"; }
# retry3 COMMAND...: three tries ten seconds apart, for a command that is safe to repeat.
# It covers the collector setup before the first cell, so one dropped API connection there does not end a paid study.
# The calls inside the cells are single tries.
retry3() {
  local try
  for try in 1 2 3; do
    "$@" >>"$OUT/run.log" 2>&1 && return 0
    log "try $try of '$*' failed"
    ((try == 3)) || sleep 10
  done
  return 1
}
in_collector_retry() { retry3 in_collector "$@"; }
# collector_sha256 FILE: the file's checksum inside the collector, read with the same three tries.
collector_sha256() {
  local try out
  for try in 1 2 3; do
    if out="$(in_collector sha256sum "$1" 2>>"$OUT/run.log")"; then
      printf '%s\n' "${out%% *}"
      return 0
    fi
    # Its stdout is the checksum the caller captures, so the log line goes to stderr: through log's tee it would be captured.
    log "try $try of the collector checksum of $1 failed" >&2
    ((try == 3)) || sleep 10
  done
  return 1
}

# live_one prints "<name> <uid> <ip> <restarts> <ready> <node>" for the one live Pod in a list on stdin, or fails.
live_one() {
  python3 -c '
import json, sys
items = [p for p in json.load(sys.stdin)["items"]
         if not p["metadata"].get("deletionTimestamp") and p.get("status", {}).get("phase") not in ("Succeeded", "Failed")]
if len(items) != 1:
    sys.exit(1)
p = items[0]
cs = (p.get("status", {}).get("containerStatuses") or [{}])[0]
ready = any(c.get("type") == "Ready" and c.get("status") == "True" for c in p.get("status", {}).get("conditions") or [])
print(p["metadata"]["name"], p["metadata"]["uid"], p.get("status", {}).get("podIP", "-"), cs.get("restartCount", 0),
      "ready" if ready else "notready", p.get("spec", {}).get("nodeName", "-"))
'
}
engine_pods_json() { k -n "$NS" get pod -l "app.kubernetes.io/instance=$1" -o json; }
gateway_pods_json() { k -n "$GW_NS" get pod -l app.kubernetes.io/component=gateway -o json; }

# within SECS ARGS... runs k ARGS with its cap lowered to SECS, so k's own timeout ends the kubectl after SECS.
# A second timeout around k would kill only the shell, and leave the kubectl running and holding its output open.
within() {
  local secs=$1
  shift
  ((secs < K_CAP)) || secs=$K_CAP
  K_CAP=$secs k "$@"
}
# metrics_of HOST:PORT [SECS] reads an engine's /metrics through the collector, within SECS + 1 s and before CALL_END.
metrics_of() {
  local secs="${2:-10}"
  within "$((secs + 1))" -n "$COLLECTOR_NS" exec collector -- wget -qO- -T "$secs" "http://$1/metrics"
}

# engine_load prints exactly one line: running + waiting from an engine's /metrics, or "-" when unreadable.
engine_load() {
  local text rc load
  # The read is finished before it is parsed.
  # Piped into the parser with `|| echo -`, pipefail made a read that failed after the parser printed print a second
  # "-", and the 2026-12-06 GPU case lost samples to '-\n-' and '1.0\n-'.
  text="$(metrics_of "$1:8000" 4 2>>"$OUT/sampler.err")" && rc=0 || rc=$?
  # The sampler asks for the read's own status, since this function exits 0 so that its callers' assignments survive set -e.
  [[ -z "${2:-}" ]] || echo "$rc" >"$2"
  if ((rc != 0)); then
    # A failed read gives no load even when both gauges arrived before it failed, since the body may be cut short.
    # The exit status is written because `timeout` kills the read silently, and that run's sampler.err was empty.
    printf '%s engine_load %s: the metrics read exited %s\n' "$(date -u +%Y-%m-%dT%H:%M:%SZ)" "$1" "$rc" >>"$OUT/sampler.err"
    echo -
    return 0
  fi
  load="$(python3 -c '
import sys
seen, total = set(), 0.0
for line in sys.stdin:
    for s in ("vllm:num_requests_running", "vllm:num_requests_waiting"):
        if line.startswith(s + "{") or line.startswith(s + " "):
            seen.add(s)
            total += float(line.split()[-1])
print(total if len(seen) == 2 else "-")
' <<<"$text" 2>>"$OUT/sampler.err")" || load=-
  echo "${load:--}"
}

# sample_line T A B G LA LB prints one JSON line for one sampler tick, whatever its reads returned.
# A, B and G are live_one lines or "- - - - - -", LA and LB engine_load outputs.
# Nothing is dropped here: a value that is not one clean reading is written as null or "-", and score.py counts such a
# sample as incomplete, so a stretch of failed reads still fails the cell's gap line instead of vanishing from the file.
sample_line() {
  python3 -c '
import json, math, sys
t, a, b, g, la, lb = sys.argv[1:7]

def pod(line):
    f = line.split()
    return f if len(f) == 6 else ["-"] * 6

def num(x):
    # Only a single finite number is a load; two lines or a "-" are a read that failed.
    try:
        v = float(x) if len(x.split()) == 1 else None
    except ValueError:
        return None
    return v if v is not None and math.isfinite(v) else None

a, b, g = pod(a), pod(b), pod(g)
print(json.dumps({"t": int(t), "engineAUID": a[1], "engineARestarts": a[3], "engineBUID": b[1], "engineBRestarts": b[3],
                  "gatewayUID": g[1], "gatewayRestarts": g[3], "engineALoad": num(la), "engineBLoad": num(lb)}))' \
    "$@" 2>>"$OUT/sampler.err" ||
    printf '{"t": %s, "samplerError": "the sample could not be written"}\n' "$1"
}

# timed_read OUT LABEL TICK CMD... runs one of a tick's reads, keeps what it printed in OUT and its status in OUT.rc.
# It appends the read's elapsed milliseconds and exit status to the cell's sampler-reads.tsv.
# A tick's length is then explained read by read, where before only the gap between samples showed it.
timed_read() {
  local out=$1 label=$2 tick=$3 t0 rc
  shift 3
  t0="$(date +%s%N)"
  "$@" >"$out" 2>>"$D/sampler.err" && rc=0 || rc=$?
  echo "$rc" >"$out.rc"
  printf '%s\t%s\t%s\t%s\n' "$tick" "$label" "$((($(date +%s%N) - t0) / 1000000))" "$rc" >>"$D/sampler-reads.tsv"
}
pod_read() { engine_pods_json "$1" | live_one; }
gateway_read() { gateway_pods_json | live_one; }
# load_read prints engine_load's one line and exits with the status of the metrics read under it.
# engine_load itself exits 0, so without this a timed-out read would be recorded as a success.
load_read() {
  local rc
  engine_load "$1" "$2"
  rc="$(cat "$2" 2>/dev/null)" || rc=1
  return "${rc:-1}"
}
# tick_pod FILE prints a pod read's live_one line, or six dashes when the read failed, as the sequential sampler did.
tick_pod() {
  if [[ "$(cat "$1.rc" 2>/dev/null)" == 0 ]]; then cat "$1"; else echo "- - - - - -"; fi
}

# sample_tick T A_IP B_IP writes the sample line of the tick that began at T, in unix nanoseconds.
# The five reads run at once and the tick waits for all of them, so a tick lasts as long as its slowest read.
# In sequence their times added up: on 2026-12-07 four sample intervals ran 15.1 to 17.2 s, past the scorer's 15 s gap
# line, three of them after a tick none of whose reads failed, and that session's sampler.err holds five metrics reads
# that ended in timeout's exit 124.
# Each read keeps its own timeout, and the sample line keeps the format score.py reads.
sample_tick() {
  local t=$1 w="$D/.tick" a b g la lb
  rm -rf "$w"
  mkdir -p "$w"
  timed_read "$w/a" engine-a-pod "$t" pod_read qwen-a &
  timed_read "$w/b" engine-b-pod "$t" pod_read qwen-b &
  timed_read "$w/g" gateway-pod "$t" gateway_read &
  timed_read "$w/la" engine-a-load "$t" load_read "$2" "$w/la.read" &
  timed_read "$w/lb" engine-b-load "$t" load_read "$3" "$w/lb.read" &
  wait
  a="$(tick_pod "$w/a")"
  b="$(tick_pod "$w/b")"
  g="$(tick_pod "$w/g")"
  # An absent load file is a read that never finished, which sample_line writes as null.
  la="$(cat "$w/la" 2>/dev/null)" || la=-
  lb="$(cat "$w/lb" 2>/dev/null)" || lb=-
  sample_line "$t" "$a" "$b" "$g" "$la" "$lb" >>"$D/samples.jsonl"
}

# failure_evidence DIR tries to save what a failed cell needs for its diagnosis.
# It saves every engine and gateway Pod's log and previous log, both namespaces' Pods with their condition transition
# times, and both namespaces' events as JSON, whose timestamps are absolute.
# The failed cell of 2026-12-07 kept only `get pod` and events aged in minutes, which could not say why an engine was late.
# Each capture tolerates its own failure, so that the stop after it still records its reason.
failure_evidence() {
  local d=$1 ns p
  local -a sel
  date -u +%Y-%m-%dT%H:%M:%S.%3NZ >"$d/failure-time.txt" || true
  for ns in "$NS" "$GW_NS"; do
    k -n "$ns" get pod -o json >"$d/failure-pods-$ns.json" 2>"$d/failure-pods-$ns.err" || true
    k -n "$ns" get events -o json >"$d/failure-events-$ns.json" 2>"$d/failure-events-$ns.err" || true
    python3 -c '
import json, sys
for p in json.load(open(sys.argv[1]))["items"]:
    m, st = p["metadata"], p.get("status", {})
    for c in st.get("conditions") or []:
        print(m["name"], "condition", c.get("type"), c.get("status"), c.get("lastTransitionTime"), c.get("reason") or "")
    for c in st.get("containerStatuses") or []:
        for when in ("state", "lastState"):
            for kind, v in (c.get(when) or {}).items():
                print(m["name"], when, c.get("name"), kind, v.get("startedAt") or "-", v.get("finishedAt") or "-",
                      v.get("reason") or "", v.get("exitCode", ""))
' "$d/failure-pods-$ns.json" >>"$d/failure-conditions.txt" 2>>"$d/failure-conditions.err" || true
  done
  # The study namespace holds only the engines, ready or not; the system namespace is narrowed to the gateway.
  for ns in "$NS" "$GW_NS"; do
    sel=()
    [[ "$ns" == "$GW_NS" ]] && sel=(-l app.kubernetes.io/component=gateway)
    for p in $(k -n "$ns" get pod "${sel[@]}" -o name 2>>"$d/failure-logs.err" || true); do
      p="${p#pod/}"
      k -n "$ns" logs "$p" --all-containers --tail=2000 >"$d/failure-log-$p.log" 2>&1 || true
      k -n "$ns" logs "$p" --all-containers --tail=2000 --previous >"$d/failure-log-$p-previous.log" 2>&1 || true
    done
  done
}

# fail_cell REASON marks the current cell failed, tries to keep its evidence, and stops the study.
fail_cell() {
  CALL_END=$STUDY_DEADLINE
  printf '{"cell":"%s","outcome":"failed: %s"}\n' "$name" "$1" >"$D/cell.json"
  { k -n "$NS" get pod -o wide; k -n "$NS" get events --sort-by=.lastTimestamp; } >"$D/failure-state.txt" 2>&1 || true
  failure_evidence "$D" || true
  stop "cell $name: $1"
}

# download_seconds FILE prints the seconds vLLM's log says it spent downloading weights, or nothing.
download_seconds() {
  sed -n '/Time spent downloading weights for /{s/.*Time spent downloading weights for [^ ]*: \([0-9][0-9.]*\) seconds.*/\1/p;q}' "$1"
}

# first_start_downloads records each engine's first-start weight download in run.log.
# It stops the study before its first cell when one took more than DOWNLOAD_LIMIT, since a cell's fresh engines may download again.
# A log without the line is recorded as not judged rather than stopped on: the line is evidence of a slow download, and
# its absence is not, and the cell's own fresh-engine budget still bounds the start.
first_start_downloads() {
  local e f pod secs cache slow=""
  for e in "${ENGINES[@]}"; do
    # An operator from before the annotation writes none, and its engines always had an emptyDir.
    cache="$(k -n "$NS" get deploy "$e" -o jsonpath='{.metadata.annotations.platform\.lkhun9311\.github\.io/engine-weight-cache}' 2>>"$OUT/run.log")" ||
      cache="unreadable"
    log "engine $e weight cache: ${cache:-none recorded, so an emptyDir}"
    f="$OUT/first-start-$e.log"
    if ! pod="$(engine_pods_json "$e" | live_one | cut -d' ' -f1)" || ! k -n "$NS" logs "$pod" >"$f" 2>>"$OUT/run.log"; then
      log "engine $e: its first-start log is unreadable; its weight download is not judged"
      continue
    fi
    secs="$(download_seconds "$f")"
    if [[ -z "$secs" ]]; then
      log "engine $e: its first-start log has no 'Time spent downloading weights' line; its weight download is not judged"
      continue
    fi
    log "engine $e downloaded its weights in $secs s at the first start (limit $DOWNLOAD_LIMIT s, half the $FRESH_BUDGET s fresh-engine budget)"
    if awk -v s="$secs" -v l="$DOWNLOAD_LIMIT" 'BEGIN { exit !(s > l) }'; then
      slow+=" $e ${secs} s;"
    fi
  done
  [[ -z "$slow" ]] || stop "first-start weight downloads over ${DOWNLOAD_LIMIT} s, half the ${FRESH_BUDGET} s each cell has to start fresh engines:${slow%;}; a cell's fresh engines may download again, so no cell is started"
}

# engine_idle succeeds when the engine has reported nothing running or waiting for ten consecutive seconds.
engine_idle() {
  local ip=$1 limit=$2 quiet=0 t0=$SECONDS
  while ((SECONDS - t0 < limit)); do
    if [[ "$(engine_load "$ip")" == 0.0 ]]; then
      quiet=$((quiet + 1))
      ((quiet >= 10)) && return 0
    else
      quiet=0
    fi
    sleep 1
  done
  return 1
}

# identity writes what must not change across cells: Argo revisions, the gateway's and operator's images, the
# gateway's arguments, and the two GPU nodes the engines run on. The gateway Pod is replaced every cell by design,
# so its UID is not part of it.
identity() {
  {
    k -n argocd get applications.argoproj.io -o json 2>>"$OUT/run.log" || echo '{"items":[]}'
    printf '\n---\n'
    k -n "$GW_NS" get pod -o json
    printf '\n---\n'
    k -n "$NS" get pod -o json
    printf '\n---\n'
    k get nodes -o json
  } | python3 -c '
import json, sys
apps, sys_pods, eng_pods, nodes = (json.loads(x) for x in sys.stdin.read().split("\n---\n"))
out = {"argo": {a["metadata"]["name"]: (a.get("status", {}).get("sync") or {}).get("revision") for a in apps["items"]},
       "images": {}, "gatewayArgs": [], "gpuNodes": []}
for p in sys_pods["items"]:
    if p["metadata"].get("deletionTimestamp"):
        continue
    comp = p["metadata"].get("labels", {}).get("app.kubernetes.io/component") or p["metadata"]["name"]
    if comp == "gateway" or p["metadata"].get("labels", {}).get("control-plane") == "controller-manager":
        role = "gateway" if comp == "gateway" else "operator"
        out["images"][role] = sorted(c.get("imageID", "") for c in p.get("status", {}).get("containerStatuses") or [])
        if role == "gateway":
            out["gatewayArgs"] = [c.get("command", []) + c.get("args", []) for c in p["spec"]["containers"]]
ids = {n["metadata"]["name"]: n["spec"].get("providerID") or n["metadata"]["name"] for n in nodes["items"]}
out["gpuNodes"] = sorted({ids.get(p["spec"].get("nodeName"), "-") for p in eng_pods["items"]
                          if not p["metadata"].get("deletionTimestamp")})
json.dump(out, sys.stdout, sort_keys=True, indent=1)
'
}

# ---------------------------------------------------------------------------------------------------------------
log "study $STUDY_ID on $CONTEXT; tooling at $(git -C "$REPO" rev-parse HEAD), dirty files $(git -C "$REPO" status --porcelain | wc -l)"
git -C "$REPO" rev-parse HEAD >"$OUT/tooling-commit.txt"

# The product must carry the routing field, or every arm would route by the default ordering under a policy's name.
k get crd inferencedeployments.platform.lkhun9311.github.io -o json | python3 -c '
import json, sys
spec = json.load(sys.stdin)["spec"]["versions"][0]["schema"]["openAPIV3Schema"]["properties"]["spec"]["properties"]
sys.exit(0 if "routing" in spec else 1)' || stop "the cluster's InferenceDeployment CRD has no spec.routing; the product under test predates the routing policies"

# The session built the harness before buying the cards; only a run without that build, a rehearsal, makes one here.
why="$(harness_take "$REPO" "$OUT/benchharness" "$CALL_END")" || stop "the harness: $why"
log "the harness: $why"
sha256sum "$OUT/benchharness" | cut -d' ' -f1 >"$OUT/benchharness.sha256"

log "traces"
for block in "${BLOCKS[@]}"; do
  seed="${block#*-}"
  ctl=()
  [[ "$block" == control-* ]] && ctl=(--prefix-control)
  # The 2×2 study admits no RoundRobin, so its blocks' traces are written under their first arm; a trace does not
  # depend on its arm, and the prefix study keeps the RoundRobin manifests its archives hold.
  first_arm=RoundRobin
  [[ -z "$ROUTING_STUDY" ]] || first_arm="${ORDER[$block]%% *}"
  "$OUT/benchharness" gen-trace --study "$STUDY_ID" --arm "$first_arm" --seed "$seed" "${ctl[@]}" --model "$MODEL" \
    --trace-out "$OUT/traces/$block.jsonl" --manifest-out "$OUT/traces/$block.manifest.yaml" >>"$OUT/run.log" 2>&1 || stop "gen-trace $block"
  # Every arm of the block is put to the registry now, so an arm name the study does not admit stops the study here
  # rather than in its cell, after cards and earlier cells were paid for.
  for arm in ${ORDER[$block]}; do
    "$OUT/benchharness" gen-trace --study "$STUDY_ID" --arm "$arm" --seed "$seed" "${ctl[@]}" --model "$MODEL" \
      --trace-out "$OUT/traces/.arm-check.jsonl" --manifest-out "$OUT/traces/.arm-check.yaml" >>"$OUT/run.log" 2>&1 ||
      stop "study $STUDY_ID does not admit arm $arm"
    cmp -s "$OUT/traces/.arm-check.jsonl" "$OUT/traces/$block.jsonl" || stop "arm $arm's trace of $block differs from $first_arm's"
  done
  rm -f "$OUT/traces/.arm-check.jsonl" "$OUT/traces/.arm-check.yaml"
done
(cd "$OUT/traces" && sha256sum -c --quiet "$FROZEN") >>"$OUT/run.log" 2>&1 ||
  stop "the regenerated traces do not match $(basename "$FROZEN")"

log "study objects"
k apply -f "$HERE/study.yaml" >>"$OUT/run.log" 2>&1 || stop "apply study.yaml"
for e in "${ENGINES[@]}"; do
  if ! k -n "$NS" get inferencedeployment "$e" >/dev/null 2>>"$OUT/run.log"; then
    sed "s/NAME/$e/" "$HERE/engine.yaml.tmpl" | k apply -f - >>"$OUT/run.log" 2>&1 || stop "create $e"
    # creationTimestamp has one-second granularity, and the older engine is the gateway's head and fallback order.
    sleep 2
  fi
done
[[ "$(k -n "$NS" get inferencedeployment "${ENGINES[0]}" -o jsonpath='{.metadata.creationTimestamp}')" < \
  "$(k -n "$NS" get inferencedeployment "${ENGINES[1]}" -o jsonpath='{.metadata.creationTimestamp}')" ]] ||
  stop "${ENGINES[0]} is not older than ${ENGINES[1]}"
k get gpuquotapolicy prefix-study-premium -o yaml >"$OUT/tenant-applied.yaml" || stop "read the tenant"
k -n "$NS" get inferencedeployment -o yaml >"$OUT/engines-applied.yaml" || stop "read the engines"
KEY="study-r-$(head -c 12 /dev/urandom | od -An -tx1 | tr -d ' \n')"
printf 'premium-1=%s\n' "$KEY" >"$EXDIR/prefix-study-key.txt"
k -n "$GW_NS" patch secret gateway-api-keys --type merge -p "{\"stringData\":{\"$KEY\":\"premium-1\"}}" >>"$OUT/run.log" 2>&1 ||
  stop "add the study key to gateway-api-keys"

log "collector"
k create namespace "$COLLECTOR_NS" --dry-run=client -o yaml | k apply -f - >>"$OUT/run.log" 2>&1
cat <<EOF | k apply -f - >>"$OUT/run.log" 2>&1 || stop "collector Pod"
apiVersion: v1
kind: Pod
metadata:
  name: collector
  namespace: $COLLECTOR_NS
spec:
  restartPolicy: Never
  terminationGracePeriodSeconds: 1
  containers:
    - name: collector
      image: $COLLECTOR_IMAGE
      command: ["sleep", "86400"]
      resources:
        requests: {cpu: "${COLLECTOR_CPU_M}m", memory: 1Gi}
        limits: {cpu: "1", memory: 1Gi}
EOF
if ! K_CAP=330 k -n "$COLLECTOR_NS" wait --for=condition=Ready pod/collector --timeout=300s >>"$OUT/run.log" 2>&1; then
  # The paid session of 2026-10-28 stopped here with nothing to say why, and its cluster was destroyed minutes later.
  # These are kept so the next refusal names its cause: scheduling, image pull or the container itself.
  # Each keeps its own error in its file, and a capture that fails must not skip the stop and its scoring.
  k -n "$COLLECTOR_NS" describe pod collector >"$OUT/collector-describe.txt" 2>&1 || true
  k -n "$COLLECTOR_NS" get events -o wide >"$OUT/collector-events.txt" 2>&1 || true
  k describe nodes >"$OUT/nodes-describe.txt" 2>&1 || true
  stop "collector not Ready"
fi
in_collector_retry mkdir -p /study || stop "make /study in the collector"
retry3 k -n "$COLLECTOR_NS" cp "$OUT/benchharness" collector:/study/benchharness || stop "copy harness"
in_collector_retry chmod +x /study/benchharness || stop "make the harness executable"
got_sha="$(collector_sha256 /study/benchharness)" || stop "read the harness checksum in the collector"
[[ "$got_sha" == "$(cat "$OUT/benchharness.sha256")" ]] || stop "the harness in the collector is not the one built"
"$OUT/benchharness" print-prompt --chars 200 >"$OUT/.warmup-prompt.txt" || stop "print-prompt"
python3 -c '
import json, sys
prompt = open(sys.argv[1]).read().rstrip("\n")
json.dump({"model": sys.argv[2], "stream": True, "max_tokens": 16, "min_tokens": 16,
           "messages": [{"role": "user", "content": "Warm-up. " + prompt}]}, open(sys.argv[3], "w"))' \
  "$OUT/.warmup-prompt.txt" "$MODEL" "$OUT/warmup.json"
k -n "$COLLECTOR_NS" cp "$OUT/warmup.json" collector:/study/warmup.json >>"$OUT/run.log" 2>&1 || stop "copy warm-up"

GW_SVC="$(k -n "$GW_NS" get svc -l app.kubernetes.io/component=gateway -o jsonpath='{.items[0].metadata.name}')"
[[ -n "$GW_SVC" ]] || stop "no gateway Service"
GW_URL="http://$GW_SVC.$GW_NS.svc:8080"
# The routing sizes are the gateway's defaults, so any argument means a treatment the registration did not register;
# refused here, before a cell is paid for, as well as by the scorer.
gw_args="$(k -n "$GW_NS" get deploy -l app.kubernetes.io/component=gateway -o json | python3 -c '
import json, sys
items = json.load(sys.stdin)["items"]
print(json.dumps([c.get("command", []) + c.get("args", []) for d in items for c in d["spec"]["template"]["spec"]["containers"]]))')" ||
  stop "could not read the gateway's arguments"
[[ "$gw_args" == '[["/gateway"]]' ]] || stop "the gateway runs $gw_args, not the registered [[\"/gateway\"]]"

# fresh_engines replaces both engine Pods and the gateway Pod and waits for all three to come back ready, so the cell
# starts with empty KV caches and an empty gateway index. It prints "<a uid> <b uid> <gateway uid>".
fresh_pods() {
  local before_a before_b before_g budget deadline line ua ub ug rda rdb rdg st g c og ok e
  before_a="$(engine_pods_json qwen-a | live_one | cut -d' ' -f2)" || before_a=-
  before_b="$(engine_pods_json qwen-b | live_one | cut -d' ' -f2)" || before_b=-
  before_g="$(gateway_pods_json | live_one | cut -d' ' -f2)" || before_g=-
  for e in "${ENGINES[@]}"; do
    k -n "$NS" delete pod -l "app.kubernetes.io/instance=$e" --wait=false >>"$OUT/run.log" 2>&1 || return 1
  done
  k -n "$GW_NS" delete pod -l app.kubernetes.io/component=gateway --wait=false >>"$OUT/run.log" 2>&1 || return 1
  budget=$((CELL_END - $(date +%s) - CELL_AFTER_FRESH))
  ((budget > WAIT_ENGINE)) && budget=$WAIT_ENGINE
  ((budget > 0)) || return 1
  deadline=$((SECONDS + budget))
  while ((SECONDS < deadline)); do
    sleep 10
    [[ -n "$STUDY_REHEARSAL" ]] && "$HERE/rehearse-kind.sh" write-status >>"$OUT/run.log" 2>&1
    ok=1
    for e in "${ENGINES[@]}"; do
      st="$(k -n "$NS" get inferencedeployment "$e" \
        -o jsonpath='{.metadata.generation} {.status.conditions[?(@.type=="EngineInForce")].status} {.status.conditions[?(@.type=="EngineInForce")].observedGeneration}' 2>>"$OUT/run.log")" || { ok=""; break; }
      read -r g c og <<<"$st"
      [[ "$c" == True && "$og" == "$g" ]] || { ok=""; break; }
    done
    [[ -n "$ok" ]] || continue
    line="$(engine_pods_json qwen-a | live_one)" || continue
    read -r _ ua _ _ rda _ <<<"$line"
    line="$(engine_pods_json qwen-b | live_one)" || continue
    read -r _ ub _ _ rdb _ <<<"$line"
    line="$(gateway_pods_json | live_one)" || continue
    read -r _ ug _ _ rdg _ <<<"$line"
    if [[ "$rda $rdb $rdg" == "ready ready ready" && "$ua" != "$before_a" && "$ub" != "$before_b" && "$ug" != "$before_g" ]]; then
      return 0
    fi
  done
  return 1
}

# set_policy writes the arm's routing policy, and for a 2×2 arm its engine profile, onto both engines' spec and reads
# them back.
# A profile change re-renders the engine, which fresh_pods then waits for through EngineInForce at the new generation.
set_policy() {
  local arm=$1 e got policy budget profile="" patch
  policy="$(arm_policy "$arm")"
  budget="$(arm_budget "$arm")"
  if [[ -n "$budget" ]]; then
    profile="${BUDGET_PROFILE[$budget]:-}"
    [[ -n "$profile" ]] || return 1
  fi
  patch="{\"spec\":{\"routing\":{\"policy\":\"$policy\"}}}"
  [[ -z "$profile" ]] || patch="{\"spec\":{\"routing\":{\"policy\":\"$policy\"},\"engine\":{\"vllm\":{\"profile\":\"$profile\"}}}}"
  for e in "${ENGINES[@]}"; do
    k -n "$NS" patch inferencedeployment "$e" --type merge -p "$patch" >>"$OUT/run.log" 2>&1 || return 1
    got="$(k -n "$NS" get inferencedeployment "$e" -o jsonpath='{.spec.routing.policy} {.spec.engine.vllm.profile}')" || return 1
    [[ "${got%% *}" == "$policy" ]] || return 1
    [[ -z "$profile" || "${got#* }" == "$profile" ]] || return 1
  done
}

# engine_budget_ok FILE BUDGET succeeds when the engine's own args line reports BUDGET as max_num_batched_tokens.
# The profile on the spec is what was asked for, and this line is what the engine runs, so a cell whose engines did
# not take the arm's budget stops before its replay is paid for.
engine_budget_ok() {
  grep -qF "'max_num_batched_tokens': $2," "$1" || grep -qF "'max_num_batched_tokens': $2}" "$1"
}

# The engines' first start pulls the 9.1 GiB image onto both new nodes through one NAT gateway, and one node alone took
# 451 to 493 s in the hold-cap sessions; inside a cell that leaves the replay no room before the cell's end, and a
# failed cell stops the study.
# It is waited for here, outside every cell, and each cell still replaces both engines, so none starts warm.
log "first start of both engines, outside every cell"
first_start_ok=""
first_deadline=$((SECONDS + FIRST_START))
while ((SECONDS < first_deadline)); do
  sleep 10
  [[ -n "$STUDY_REHEARSAL" ]] && "$HERE/rehearse-kind.sh" write-status >>"$OUT/run.log" 2>&1
  line_a="$(engine_pods_json qwen-a | live_one)" || continue
  line_b="$(engine_pods_json qwen-b | live_one)" || continue
  read -r _ _ _ _ rda _ <<<"$line_a"
  read -r _ _ _ _ rdb _ <<<"$line_b"
  if [[ "$rda $rdb" == "ready ready" ]]; then
    first_start_ok=1
    break
  fi
done
[[ -n "$first_start_ok" ]] || stop "the engines' first start did not finish within ${FIRST_START} s"
log "both engines started once"
first_start_downloads

IDENTITY_DONE=""
for block in "${BLOCKS[@]}"; do
  seed="${block#*-}"
  for arm in ${ORDER[$block]}; do
    # The GPU case runs a subset of the registered cells, in the registered order; without PREFIX_CELLS every cell runs.
    [[ -z "${PREFIX_CELLS:-}" || " $PREFIX_CELLS " == *" $block:$arm "* ]] || continue
    name="$block-$arm"
    D="$OUT/cells/$name"
    if (($(date +%s) + CELL_BUDGET + TEARDOWN_RESERVE > STUDY_DEADLINE)); then
      stop "cell $name would not finish before the teardown reserve; the remaining cells are not started"
    fi
    mkdir -p "$D"
    CELL_END=$(($(date +%s) + CELL_BUDGET))
    log "== cell $name, to end by $(date -u -d "@$CELL_END" +%H:%M:%SZ)"
    set_policy "$arm" || fail_cell "could not set routing policy $arm on both engines"
    fresh_pods || fail_cell "no two fresh ready engines and a fresh gateway within the cell's budget"
    read -r A_POD A_UID A_IP A_RS _ _ <<<"$(engine_pods_json qwen-a | live_one)"
    read -r B_POD B_UID B_IP B_RS _ _ <<<"$(engine_pods_json qwen-b | live_one)"
    read -r _ G_UID G_IP G_RS _ _ <<<"$(gateway_pods_json | live_one)"
    # The study's identity is read once both engines exist on their nodes, and every cell after must match it.
    if [[ -z "$IDENTITY_DONE" ]]; then
      identity >"$OUT/identity-start.json" || fail_cell "identity"
      IDENTITY_DONE=1
    fi
    for f in a b; do
      pod="$([[ $f == a ]] && echo "$A_POD" || echo "$B_POD")"
      # The log is saved before it is searched: grep -m1 on a streamed kubectl logs exits at the match, the next write
      # takes SIGPIPE, and pipefail then fails the cell although the line was there, which a 59 KB engine log does.
      k -n "$NS" logs "$pod" >"$D/engine-$f.log" 2>>"$OUT/run.log" || fail_cell "engine $f's log is unreadable"
      grep -m1 'non-default args' "$D/engine-$f.log" >"$D/engine-$f-args.txt" ||
        fail_cell "engine $f logged no non-default args"
      budget="$(arm_budget "$arm")"
      [[ -z "$budget" ]] || engine_budget_ok "$D/engine-$f-args.txt" "$budget" ||
        fail_cell "engine $f does not report max_num_batched_tokens $budget, the arm's budget"
    done
    # Readiness of the gateway is its cache sync; its first metrics read is what shows it is serving.
    metrics_of "$G_IP:8081" >/dev/null || fail_cell "the fresh gateway's metrics are unreadable"

    for ip in "$A_IP" "$B_IP"; do
      in_collector wget -qO "/study/warmup-$name-$ip.out" -T 120 --header "Content-Type: application/json" \
        --post-file /study/warmup.json "http://$ip:8000/v1/chat/completions" || fail_cell "the warm-up of $ip failed"
      [[ "$(in_collector grep -c 'data: \[DONE\]' "/study/warmup-$name-$ip.out")" == 1 ]] || fail_cell "the warm-up of $ip did not complete"
    done
    engine_idle "$A_IP" 120 || fail_cell "engine a was not idle before the replay"
    engine_idle "$B_IP" 120 || fail_cell "engine b was not idle before the replay"
    metrics_of "$A_IP:8000" >"$D/metrics-engine-a-before.prom" || fail_cell "engine a metrics before"
    metrics_of "$B_IP:8000" >"$D/metrics-engine-b-before.prom" || fail_cell "engine b metrics before"
    metrics_of "$G_IP:8081" >"$D/metrics-gateway-before.prom" || fail_cell "gateway metrics before"

    ctl=()
    [[ "$block" == control-* ]] && ctl=(--prefix-control)
    E_IMAGE="$(engine_pods_json qwen-a | python3 -c 'import json,sys; p=[p for p in json.load(sys.stdin)["items"] if not p["metadata"].get("deletionTimestamp")][0]; print(p["status"]["containerStatuses"][0]["imageID"].split("://")[-1])')"
    "$OUT/benchharness" gen-trace --study "$STUDY_ID" --arm "$arm" --seed "$seed" "${ctl[@]}" --model "$MODEL" \
      --gateway-url "$GW_URL" --engine-image "$E_IMAGE" \
      --trace-out "$D/trace.jsonl" --manifest-out "$D/manifest.yaml" >>"$OUT/run.log" 2>&1 || fail_cell "gen-trace"
    cmp -s "$D/trace.jsonl" "$OUT/traces/$block.jsonl" || fail_cell "the cell's trace differs from the frozen one"
    k -n "$COLLECTOR_NS" cp "$D/trace.jsonl" "collector:/study/trace-$name.jsonl" >>"$OUT/run.log" 2>&1 || fail_cell "copy trace"
    sed "s|tracePath: .*|tracePath: trace-$name.jsonl|" "$D/manifest.yaml" >"$D/manifest-collector.yaml"
    k -n "$COLLECTOR_NS" cp "$D/manifest-collector.yaml" "collector:/study/manifest-$name.yaml" >>"$OUT/run.log" 2>&1 || fail_cell "copy manifest"

    : >"$D/samples.jsonl"
    printf 'tick_unix_ns\tread\telapsed_ms\texit\n' >"$D/sampler-reads.tsv"
    (
      while [[ ! -f "$D/.stop-sampling" ]]; do
        # A failed read replaces what it printed instead of adding a line to it, the defect engine_load had.
        # live_one already refuses two live Pods, so a rollout overlap is written as "-" and score.py drops the sample.
        # A tick that fails as a whole is reported rather than allowed to end the sampler, which would leave only a gap.
        sample_tick "$(date +%s%N)" "$A_IP" "$B_IP" ||
          printf '%s sample_tick exited %s\n' "$(date -u +%Y-%m-%dT%H:%M:%SZ)" "$?" >>"$D/sampler.err"
        sleep 5
      done
    ) &
    SAMPLER=$!
    python3 -c 'import json,sys; json.dump(dict(cell=sys.argv[1], outcome="running", startedUnixNanos=int(sys.argv[2]),
        engineAUID=sys.argv[3], engineARestarts=sys.argv[4], engineBUID=sys.argv[5], engineBRestarts=sys.argv[6],
        gatewayUID=sys.argv[7], gatewayRestarts=sys.argv[8]), open(sys.argv[9], "w"), indent=1, sort_keys=True)' \
      "$name" "$(date +%s%N)" "$A_UID" "$A_RS" "$B_UID" "$B_RS" "$G_UID" "$G_RS" "$D/cell.json"
    # Written before the launch, so the GPU case can tell a collector that never ran a replay, and so holds no rows,
    # from one whose launch stalled or whose runner was killed.
    touch "$OUT/replay-launched"
    in_collector sh -c "cd /study && rm -f replay-$name.rc && (nohup ./benchharness replay --manifest manifest-$name.yaml \
      --request-id-prefix study-$name --target $GW_URL --api-keys premium-1=$KEY \
      --raw-out raw-$name.jsonl >replay-$name.log 2>&1; echo \$? >replay-$name.rc) >/dev/null 2>&1 &" ||
      { touch "$D/.stop-sampling"; wait "$SAMPLER"; fail_cell "could not start the replay"; }
    rc=""
    while (($(date +%s) < CELL_END - 300)); do
      sleep 10
      rc="$(in_collector cat "/study/replay-$name.rc" 2>/dev/null || true)"
      [[ -n "$rc" ]] && break
    done
    touch "$D/.stop-sampling"
    wait "$SAMPLER" || true
    rm -rf "$D/.stop-sampling" "$D/.tick"
    [[ "$rc" == 0 ]] || fail_cell "the replay exited '${rc:-without finishing}'"
    engine_idle "$A_IP" 120 || log "cell $name: engine a was not idle 120 s after the replay; the after metrics are read anyway"
    engine_idle "$B_IP" 120 || log "cell $name: engine b was not idle 120 s after the replay; the after metrics are read anyway"
    metrics_of "$A_IP:8000" >"$D/metrics-engine-a-after.prom" || fail_cell "engine a metrics after"
    metrics_of "$B_IP:8000" >"$D/metrics-engine-b-after.prom" || fail_cell "engine b metrics after"
    metrics_of "$G_IP:8081" >"$D/metrics-gateway-after.prom" || fail_cell "gateway metrics after"
    for f in "raw-$name.jsonl:raw.jsonl" "raw-$name.jsonl.sender.json:raw.jsonl.sender.json" "raw-$name.jsonl.status.json:raw.jsonl.status.json" "replay-$name.log:replay.log"; do
      k -n "$COLLECTOR_NS" cp "collector:/study/${f%%:*}" "$D/${f##*:}" >>"$OUT/run.log" 2>&1 || fail_cell "copy ${f%%:*}"
    done
    [[ "$(in_collector sha256sum "/study/raw-$name.jsonl" | cut -d' ' -f1)" == "$(sha256sum "$D/raw.jsonl" | cut -d' ' -f1)" ]] ||
      fail_cell "the copied raw rows differ from the collector's"
    identity >"$D/identity-after.json" || fail_cell "identity after"
    python3 -c 'import json,sys; d=json.load(open(sys.argv[1])); d["outcome"]="complete"; d["endedUnixNanos"]=int(sys.argv[2]); json.dump(d, open(sys.argv[1],"w"), indent=1, sort_keys=True)' \
      "$D/cell.json" "$(date +%s%N)"
    (cd "$D" && sha256sum raw.jsonl raw.jsonl.sender.json raw.jsonl.status.json samples.jsonl sampler-reads.tsv metrics-*.prom engine-*-args.txt manifest.yaml trace.jsonl identity-after.json cell.json >SHA256SUMS)
    log "cell $name complete: $(wc -l <"$D/raw.jsonl") rows, $(wc -l <"$D/samples.jsonl") samples"
    # The 2×2 registration stops at the first failed cell.
    # A replay can exit 0 with no pending header or the wrong budget, so the cell's own checks run here, before the next cell is paid for.
    if [[ -n "$ROUTING_STUDY" ]]; then
      # shellcheck disable=SC2086
      python3 "$SCORER" "$OUT" $SCORE_ARGS --cell "$name" >>"$OUT/run.log" 2>"$D/cell-check.err" ||
        stop "cell $name failed its checks: $(tr '\n' ' ' <"$D/cell-check.err")"
    fi
    if ! cmp -s <(python3 -c 'import json,sys; d=json.load(open(sys.argv[1])); print(json.dumps({k: d[k] for k in ("argo","images","gatewayArgs","gpuNodes")}, sort_keys=True))' "$D/identity-after.json") \
      <(python3 -c 'import json,sys; d=json.load(open(sys.argv[1])); print(json.dumps({k: d[k] for k in ("argo","images","gatewayArgs","gpuNodes")}, sort_keys=True))' "$OUT/identity-start.json"); then
      stop "the product's identity changed after cell $name"
    fi
  done
done

log "every selected cell complete; scoring with $(basename "$SCORER")"
# score.py exits 0 for "observed on these traces" and 1 for any other verdict: both are verdicts, and the run that
# produced them succeeded. Anything else, or no verdict line, means the evidence could not be scored.
# score_routing.py, the 2×2's scorer, exits 0 when every cell was judged and 2 when one was missing, which a run
# reaching this line cannot have, so for it only 0 is a verdict.
set +e
# shellcheck disable=SC2086
python3 "$SCORER" "$OUT" $SCORE_ARGS >"$OUT/verdict.txt" 2>"$OUT/score.err"
rc=$?
set -e
tee -a "$OUT/run.log" <"$OUT/verdict.txt"
ok_rc="0 1"
[[ -z "$ROUTING_STUDY" ]] || ok_rc="0"
if [[ " $ok_rc " != *" $rc "* ]] || ! head -1 "$OUT/verdict.txt" | grep -q '^verdict: '; then
  stop "the scorer exited $rc without a verdict; see score.err"
fi
exit 0
