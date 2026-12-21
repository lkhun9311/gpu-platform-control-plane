#!/usr/bin/env bash
# Runs the GPU case (hack/prefix-route/2026-12-04-gpu-case/README.md) on the two GPU nodes the session qualified.
#
# Called by hack/eks-gitops-session.sh with STUDY=gpucase, inside the armed lifecycle, in three phases:
#   routing  four frozen cells of the prefix study, LeastQueue and PrefixAffinity on shared-941 and shared-942,
#            through the study's own runner, scored for P1 to P5 by score_routing.py;
#   owui     Open WebUI through the gateway (owui-eks.sh) on the routing cells' engines, which are still up, so no engine
#            starts for it; it pauses Argo and changes the gateway's flags, after the routing cells' identity checks;
#   triton   Triton's vLLM backend against plain vLLM (triton.sh), after the engines are deleted to free both cards.
#   routing2x2  the routing 2×2 (hack/prefix-route/2026-12-09-routing-2x2/README.md): PrefixAffinity and PendingPrefill
#            at engine budgets 512 and 2048 on shared-942 and shared-945, eight cells through the same runner with
#            ROUTING_STUDY=2x2, scored by score_routing.py; it is selected only by naming it in GPUCASE_PHASES.
#   pool     the pooled-against-dedicated study (docs/superpowers/specs/2026-12-12-pooled-vs-dedicated-registration.md):
#            six cells through hack/eks-serve/pool-study/run.sh, scored by score_pool.py; selected only by naming it.
# The Open WebUI Pod needs no GPU and is started before the routing cells, so its slow first start costs no card time.
# A phase starts only when its whole budget remains, and one that stops is recorded and the next still runs.
# It buys nothing and destroys nothing.
#
# Environment:
#   CONTEXT, EXDIR, STUDY_DEADLINE   as for prefix-route-study/run.sh
#   TEARDOWN_RESERVE                 seconds kept before STUDY_DEADLINE (default 2400; the session passes 600)
#   GPUCASE_PHASES                   the phases to run, in order (default "routing owui triton")
set -uo pipefail
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO="$(cd "$HERE/../../.." && pwd)"
: "${CONTEXT:?CONTEXT must name the cluster}" "${EXDIR:?EXDIR must be set}" "${STUDY_DEADLINE:?STUDY_DEADLINE must be set}"
TEARDOWN_RESERVE="${TEARDOWN_RESERVE:-2400}"
PHASES="${GPUCASE_PHASES:-routing owui triton}"
# The session's PREFIX_GPU_BUDGET for STUDY=gpucase counts these two, so they are kept free while the routing cells run.
# Open WebUI: its scenarios, up to 900 s for the killed engines to come back, and owui-eks.sh's 180 s hold for screenshots.
OWUI_BUDGET=1500
# Triton: TRITON_ROUNDS fresh deployments, each up to triton.sh's WAIT_READY for both engines, its ROUND_SETUP, and its
# SWEEP_BUDGET per sweep.
# They are read from triton.sh, so the plan cannot drift from what the runner waits for.
triton_const() { sed -nE "s/^$1=([0-9]+)$/\1/p" "$HERE/triton.sh"; }
TRITON_BUDGET=$((${TRITON_ROUNDS:-4} * ($(triton_const WAIT_READY) + $(triton_const ROUND_SETUP) + $(triton_const SWEEP_BUDGET) * ${TRITON_SWEEPS:-1})))
# Releasing the cards before Triton: the routing engines' deletion and up to 300 s for their Pods to go.
RELEASE_BUDGET=300
# The pool study: its engines' first start (1,500 s) and six cells of 1,200 s, as its runner counts them.
POOL_BUDGET=$((1500 + 6 * 1200))
# The routing studies: their engines' first start and four or eight cells of 1,500 s, as the session counts them.
ROUTING_BUDGET=$((1500 + 4 * 1500))
ROUTING2X2_BUDGET=$((1500 + 8 * 1500))
CELLS="shared-941:LeastQueue shared-941:PrefixAffinity shared-942:LeastQueue shared-942:PrefixAffinity"
OUT="$EXDIR/gpu-case"
mkdir -p "$OUT"
# CALL_END is the wall-clock second no cluster call may run past, and K_CAP the longest one call may take.
# kubectl's --request-timeout bounds one request, not a stalled exec, cp or watch stream, so k kills the call itself.
# The case's own calls end by STUDY_DEADLINE, and a wait with a nearer end lowers CALL_END for its calls.
CALL_END=$STUDY_DEADLINE
K_CAP=300
export CALL_END K_CAP
k() {
  local b=$((CALL_END - $(date +%s)))
  ((b > K_CAP)) && b=$K_CAP
  if ((b <= 0)); then
    echo "k: no time left before $CALL_END for: $*" >&2
    return 124
  fi
  timeout "$b" kubectl --context "$CONTEXT" --request-timeout=30s "$@"
}
log() { printf '%s  %s\n' "$(date -u +%Y-%m-%dT%H:%M:%SZ)" "$*" | tee -a "$OUT/run.log"; }
git -C "$REPO" rev-parse HEAD >"$OUT/tooling-commit.txt" 2>&1
summary=()
# Each phase sets this on any outcome short of complete, so the session never reports a partial case as done.
failed=0
# Set when the pool phase could not delete its tenant policies, which would decide a later routing phase's routes.
pool_policies_left=""
# Set when the pool phase could not show its engines gone from the cards, so no later phase may submit GPU Pods.
pool_cards_held=""
# Set when the pool phase found premium-1 held by a policy no phase created, or could not read the policies to know.
premium_held=""

# release_collector NS deletes a study's collector Pod once its evidence is exported and scored.
# The session's purchase gate checks CPU room for one collector, so a second study's collector could not schedule
# beside the first one's.
# A collector that cannot be released sets collector_left, and every later study refuses to start.
collector_left=""
release_collector() {
  if within "$RELEASE_TAIL" -n "$1" delete pod collector --ignore-not-found --wait=true --timeout=120s >>"$OUT/run.log" 2>&1; then
    return 0
  fi
  log "the collector in $1 could not be released"
  collector_left="$1"
  failed=1
}
# within SECS ARGS... runs k ARGS and kills it after SECS.
# kubectl's --request-timeout bounds a request, not a stalled exec or cp stream, and a stop spends the teardown reserve.
within() {
  local secs=$1
  shift
  export -f k
  export CONTEXT
  timeout "$secs" bash -c 'k "$@"' _ "$@"
}
# EXPORT_S caps a stopped study's export, and RELEASE_TAIL is what the collector's deletion after it may take.
# An export ends by the earlier of EXPORT_S from its start and RELEASE_TAIL before the time the phases after it keep,
# so the export and the deletion both end inside the reserve, whatever the stopped runner already spent of it.
EXPORT_S=300
RELEASE_TAIL=150
# left END prints the seconds until END, and fails once there are none.
left() {
  local s=$(($1 - $(date +%s)))
  ((s > 0)) || return 1
  echo "$s"
}
# bound END CAP prints the smaller of CAP and the seconds until END, and fails once there are none.
bound() {
  local s
  s="$(left "$1")" || return 1
  echo $((s < $2 ? s : $2))
}
# stop_replay NS END signals a study's replay in its collector and confirms it exited, within 95 s and before END.
# A study that stops mid-cell leaves its replay running under nohup, and rows it appends after the copy would be lost.
stop_replay() {
  local probe="command -v pgrep >/dev/null || exit 2; pgrep -f '[b]enchharness replay' >/dev/null && echo running || echo stopped" b
  local end=$(($(date +%s) + 95))
  ((end > $2)) && end=$2
  while b="$(bound "$end" 15)"; do
    if [[ "$(within "$b" -n "$1" exec collector -- sh -c "$probe" 2>>"$OUT/run.log")" == stopped ]]; then
      return 0
    fi
    b="$(bound "$end" 15)" || return 1
    within "$b" -n "$1" exec collector -- pkill -f '[b]enchharness replay' >>"$OUT/run.log" 2>&1 || true
    sleep 5
  done
  return 1
}
# fail_running_cells STUDY_DIR WHY marks a cell still recorded as running failed, so no verdict reads its partial rows.
fail_running_cells() {
  local c
  for c in "$1"/cells/*/cell.json; do
    [[ -e "$c" ]] || continue
    python3 -c 'import json,sys
d = json.load(open(sys.argv[1]))
if d.get("outcome") == "running":
    d["outcome"] = "failed: " + sys.argv[2]
    json.dump(d, open(sys.argv[1], "w"), indent=1, sort_keys=True)' "$c" "$2" || return 1
  done
}
# saved STUDY_DIR FILE succeeds when the runner itself already copied FILE out, as a cell it recorded complete.
# A complete cell's rows were copied and checked against the collector's hash, and a failed cell's copy may be cut short.
saved() {
  local b=$2
  b=${b#live-}
  b=${b#raw-}
  b=${b#replay-}
  python3 -c 'import json,sys
sys.exit(0 if json.load(open(sys.argv[1])).get("outcome") == "complete" else 1)' "$1/cells/${b%%.*}/cell.json" 2>/dev/null
}
# export_collector NS DEST STUDY_DIR END copies a stopped study's rows, row sidecars, replay logs and exit codes out of
# its collector, all before END.
# A routing study that stops mid-cell exports nothing itself, and its completed requests are then only in the
# collector's live rows, which the collector's deletion would take with it.
# The live rows go first and a complete cell's files are skipped, so a short window copies what exists nowhere else.
# It succeeds without copying when the study never created a collector.
# A replay that could not be confirmed stopped still has its rows copied, since the session destroys the cluster and
# the collector with it, but the export is marked PARTIAL and the call returns 2, so no cell built on it is complete.
# It returns 3 when END came first, and 1 when a call failed.
export_collector() {
  local n files f b partial=""
  b="$(bound "$4" 30)" || return 3
  n="$(within "$b" -n "$1" get pod collector --ignore-not-found -o name 2>>"$OUT/run.log")" || return 1
  [[ -n "$n" ]] || return 0
  if ! stop_replay "$1" "$4"; then
    left "$4" >/dev/null || return 3
    partial=1
    mkdir -p "$2"
    echo "partial: the replay could not be confirmed stopped, so these rows may end mid-write and miss any written after" \
      >"$2/PARTIAL"
  fi
  b="$(bound "$4" 60)" || return 3
  # shellcheck disable=SC2016
  files="$(within "$b" -n "$1" exec collector -- sh -c \
    'cd /study && for f in live-raw-*.jsonl raw-*.jsonl* replay-*.log replay-*.rc; do [ -e "$f" ] && echo "$f"; done; true' \
    2>>"$OUT/run.log")" || return 1
  mkdir -p "$2"
  for f in $files; do
    saved "$3" "$f" && continue
    b="$(bound "$4" 60)" || return 3
    within "$b" -n "$1" cp "collector:/study/$f" "$2/$f" >>"$OUT/run.log" 2>&1 || return 1
  done
  [[ -z "$partial" ]] || return 2
}
# release_study_collector NS STUDY_DIR LATER releases a study's collector, after exporting what it holds if the study
# stopped, leaving LATER seconds before STUDY_DEADLINE for the phases after it.
# An export that cannot finish keeps the collector, so the evidence stays there for the session's own capture, and
# fails the cell it was running.
# The pool runner copies its own live rows when it stops, but only logs a copy that fails, so it is exported here too.
release_study_collector() {
  local rc=0 end why
  end=$(($(date +%s) + EXPORT_S))
  ((end > STUDY_DEADLINE - $3 - RELEASE_TAIL)) && end=$((STUDY_DEADLINE - $3 - RELEASE_TAIL))
  [[ -e "$2/STOPPED" ]] && { export_collector "$1" "$2/collector-export" "$2" "$end" || rc=$?; }
  ((rc == 0)) && { release_collector "$1"; return; }
  case "$rc" in
    2) why="the replay could not be confirmed stopped, so the collector was kept with it" ;;
    3) why="the reserve ran out before the rows were copied out, so the collector was kept" ;;
    *) why="the rows could not be copied out of the collector, so it was kept" ;;
  esac
  log "the stopped study in $1: $why"
  fail_running_cells "$2" "$why" || log "a running cell under $2 could not be marked failed"
  collector_left="$1"
  failed=1
}
# pods_gone END SELECTOR NS... succeeds once a read of every NS that succeeded found no Pod, and fails at END.
# SELECTOR, when not empty, narrows each read to those Pods.
# A read that fails says nothing about the cards, so it counts as Pods still there, and each read ends by END.
pods_gone() {
  local end=$1 sel=$2 ns seen
  shift 2
  ((end > CALL_END)) && end=$CALL_END
  while left "$end" >/dev/null; do
    seen=""
    for ns in "$@"; do
      seen+="$(CALL_END=$end k -n "$ns" get pod ${sel:+-l "$sel"} -o name 2>>"$OUT/run.log" || echo unreadable)"
    done
    [[ -z "$seen" ]] && return 0
    sleep 5
  done
  return 1
}
release_routing_collector() { release_study_collector prefix-route-collector "$EXDIR/prefix-route-study" "$1"; }
collector_guard() {
  [[ -z "$collector_left" ]] && return 0
  summary+=("$1: not started, the collector in $collector_left could not be released, and the gate sized room for one")
  failed=1
  return 1
}

# budget_after PHASE: the seconds the selected phases after PHASE need, so a phase reserves only what will still run.
# A pool followed by any phase also hands the cards on, up to RELEASE_BUDGET, so an earlier phase keeps that back too.
budget_after() {
  local seen="" p total=0 after_pool=""
  for p in $PHASES; do
    if [[ -n "$seen" ]]; then
      [[ -n "$after_pool" ]] && total=$((total + RELEASE_BUDGET))
      after_pool=""
      [[ "$p" == pool ]] && after_pool=1
      case "$p" in
        routing) total=$((total + ROUTING_BUDGET)) ;;
        routing2x2) total=$((total + ROUTING2X2_BUDGET)) ;;
        owui) total=$((total + OWUI_BUDGET)) ;;
        triton) total=$((total + RELEASE_BUDGET + TRITON_BUDGET)) ;;
        pool) total=$((total + RELEASE_BUDGET + POOL_BUDGET)) ;;
      esac
    fi
    [[ "$p" == "$1" ]] && seen=1
  done
  echo "$total"
}

if [[ " $PHASES " == *" owui "* ]]; then
  CONTEXT="$CONTEXT" OUT="$OUT/owui" bash "$HERE/owui-eks.sh" prestart >>"$OUT/run.log" 2>&1 ||
    log "owui: could not start the Open WebUI Pod ahead; the phase will try again"
fi

for phase in $PHASES; do
  case "$phase" in
    routing)
      if [[ -n "$pool_cards_held" ]]; then
        summary+=("routing: not started, $pool_cards_held")
        failed=1
        continue
      fi
      collector_guard routing || continue
      if [[ -n "$pool_policies_left" ]]; then
        summary+=("routing: not started, the pool phase's tenant policies may still route premium-1")
        failed=1
        continue
      fi
      if [[ -n "$premium_held" ]]; then
        summary+=("routing: not started, premium-1 may resolve to a policy no phase of the case created")
        failed=1
        continue
      fi
      log "routing: $CELLS"
      if PREFIX_CELLS="$CELLS" CONTEXT="$CONTEXT" EXDIR="$EXDIR" STUDY_DEADLINE="$STUDY_DEADLINE" \
        TEARDOWN_RESERVE=$((TEARDOWN_RESERVE + $(budget_after routing))) "$REPO/hack/eks-serve/prefix-route-study/run.sh" \
        >>"$OUT/run.log" 2>&1; then
        log "routing: the four cells ran"
      else
        log "routing stopped: $(cat "$EXDIR/prefix-route-study/STOPPED" 2>/dev/null || echo 'no reason recorded')"
        failed=1
      fi
      # shellcheck disable=SC2086
      python3 -I "$HERE/score_routing.py" "$EXDIR/prefix-route-study" ${SCORE_ARGS:-} >"$OUT/routing-verdict.txt" 2>"$OUT/routing-score.err" || failed=1
      summary+=("routing: $(head -1 "$OUT/routing-verdict.txt" 2>/dev/null || echo 'no verdict')")
      release_routing_collector "$(budget_after routing)"
      ;;
    routing2x2)
      if [[ -n "$pool_cards_held" ]]; then
        summary+=("routing2x2: not started, $pool_cards_held")
        failed=1
        continue
      fi
      collector_guard routing2x2 || continue
      if [[ -n "$pool_policies_left" ]]; then
        summary+=("routing2x2: not started, the pool phase's tenant policies may still route premium-1")
        failed=1
        continue
      fi
      if [[ -n "$premium_held" ]]; then
        summary+=("routing2x2: not started, premium-1 may resolve to a policy no phase of the case created")
        failed=1
        continue
      fi
      # Its cells and order are the runner's ROUTING_STUDY=2x2 registration; this phase only selects it.
      # It writes to the same prefix-route-study directory, so it and the four-cell routing phase are never run together.
      if [[ " $PHASES " == *" routing "* ]]; then
        summary+=("routing2x2: not started, it shares the routing phase's study directory")
        failed=1
        continue
      fi
      log "routing2x2: eight cells of the routing 2x2"
      if ROUTING_STUDY=2x2 CONTEXT="$CONTEXT" EXDIR="$EXDIR" STUDY_DEADLINE="$STUDY_DEADLINE" \
        TEARDOWN_RESERVE=$((TEARDOWN_RESERVE + $(budget_after routing2x2))) "$REPO/hack/eks-serve/prefix-route-study/run.sh" \
        >>"$OUT/run.log" 2>&1; then
        log "routing2x2: the eight cells ran"
      else
        log "routing2x2 stopped: $(cat "$EXDIR/prefix-route-study/STOPPED" 2>/dev/null || echo 'no reason recorded')"
        failed=1
      fi
      # shellcheck disable=SC2086
      python3 -I "$HERE/score_routing.py" "$EXDIR/prefix-route-study" ${SCORE_ARGS:-} >"$OUT/routing-verdict.txt" 2>"$OUT/routing-score.err" || failed=1
      summary+=("routing2x2: $(head -1 "$OUT/routing-verdict.txt" 2>/dev/null || echo 'no verdict')")
      release_routing_collector "$(budget_after routing2x2)"
      ;;
    owui)
      end=$((STUDY_DEADLINE - TEARDOWN_RESERVE - $(budget_after owui)))
      if (($(date +%s) + OWUI_BUDGET > end)); then
        summary+=("owui: not started, its ${OWUI_BUDGET}s budget no longer fits before the deadline")
        failed=1
        continue
      fi
      if CONTEXT="$CONTEXT" OUT="$OUT/owui" DEADLINE="$end" EXDIR="$EXDIR" bash "$HERE/owui-eks.sh" >>"$OUT/run.log" 2>&1; then
        summary+=("owui: every scenario check passed")
      else
        summary+=("owui: $(tail -1 "$OUT/owui/scenarios.txt" 2>/dev/null || cat "$OUT/owui/STOPPED" 2>/dev/null || echo 'stopped, no reason recorded')")
        failed=1
      fi
      ;;
    triton)
      if [[ -n "$pool_cards_held" ]]; then
        summary+=("triton: not started, $pool_cards_held")
        failed=1
        continue
      fi
      end=$((STUDY_DEADLINE - TEARDOWN_RESERVE - $(budget_after triton)))
      if (($(date +%s) + RELEASE_BUDGET + TRITON_BUDGET > end)); then
        summary+=("triton: not started, its ${TRITON_BUDGET}s budget and the cards' release no longer fit before the deadline")
        failed=1
        continue
      fi
      # The routing engines hold both cards until here.
      # A card still held by an engine would leave Triton unschedulable for its whole readiness wait, so this is checked.
      if ! k -n prefix-route delete inferencedeployment qwen-a qwen-b --ignore-not-found --wait=true >>"$OUT/run.log" 2>&1; then
        summary+=("triton: not started, the routing engines could not be deleted")
        failed=1
        continue
      fi
      if ! pods_gone "$(($(date +%s) + RELEASE_BUDGET))" 'app.kubernetes.io/instance in (qwen-a,qwen-b)' prefix-route; then
        summary+=("triton: not started, the routing engines' Pods were still there after 300 s")
        failed=1
        continue
      fi
      if CONTEXT="$CONTEXT" OUT="$OUT/triton" DEADLINE="$end" bash "$HERE/triton.sh" >>"$OUT/run.log" 2>&1; then
        summary+=("triton: both rounds ran")
      else
        summary+=("triton stopped: $(cat "$OUT/triton/STOPPED" 2>/dev/null || echo 'no reason recorded')")
        failed=1
      fi
      ;;
    pool)
      collector_guard pool || continue
      # A phase after the pool waits for the pool's engines to leave the cards, up to RELEASE_BUDGET, so that is kept too.
      pool_after=$(budget_after pool)
      ((pool_after > 0)) && pool_after=$((pool_after + RELEASE_BUDGET))
      if (($(date +%s) + RELEASE_BUDGET + POOL_BUDGET > STUDY_DEADLINE - TEARDOWN_RESERVE - pool_after)); then
        summary+=("pool: not started, its ${POOL_BUDGET}s budget and the cards' release no longer fit before the deadline")
        failed=1
        continue
      fi
      # A routing phase before this one leaves its engines on both cards, and the pool's engines could not schedule.
      k -n prefix-route delete inferencedeployment qwen-a qwen-b --ignore-not-found --wait=true >>"$OUT/run.log" 2>&1 || true
      if ! pods_gone "$(($(date +%s) + RELEASE_BUDGET))" 'app.kubernetes.io/instance in (qwen-a,qwen-b)' prefix-route; then
        summary+=("pool: not started, the routing engines' Pods were still there after 300 s")
        failed=1
        continue
      fi
      # The routing study leaves prefix-study-premium on premium-1, and a second policy for one tenant would fail the pool
      # runner's one-policy-per-tenant check after its engines were paid for.
      # That policy is the only one a phase of this case creates for the pool's tenants, so it is the only one deleted.
      if ! k delete gpuquotapolicy prefix-study-premium --ignore-not-found --wait=true --timeout=120s >>"$OUT/run.log" 2>&1; then
        summary+=("pool: not started, the routing study's policy prefix-study-premium could not be deleted")
        failed=1
        continue
      fi
      # Any other policy on the pool's tenants belongs to someone else, so the phase refuses rather than delete it.
      # Only the two names the pool runner writes are its own, since a pool- prefix alone says nothing about who made it.
      # Each line is "name tenant", so a later routing phase can tell whether premium-1 is among them.
      if ! foreign="$(k get gpuquotapolicy -o json 2>>"$OUT/run.log" | python3 -c '
import json, sys
for p in json.load(sys.stdin)["items"]:
    if p["spec"]["tenant"] in ("premium-1", "standard-noisy") and p["metadata"]["name"] not in ("pool-premium-1", "pool-standard-noisy"):
        print(p["metadata"]["name"], p["spec"]["tenant"])')"; then
        summary+=("pool: not started, the tenant policies could not be read")
        premium_held=1
        failed=1
        continue
      fi
      if [[ -n "$foreign" ]]; then
        # The gateway resolves premium-1 to its oldest policy, which a routing phase's newer prefix-study-premium cannot be.
        [[ "$foreign" == *" premium-1"* ]] && premium_held=1
        summary+=("pool: not started, policies no phase of the case created hold its tenants: ${foreign//$'\n'/ }")
        failed=1
        continue
      fi
      log "pool: six cells of the pooled-against-dedicated study"
      if CONTEXT="$CONTEXT" EXDIR="$EXDIR" STUDY_DEADLINE="$STUDY_DEADLINE" \
        TEARDOWN_RESERVE=$((TEARDOWN_RESERVE + pool_after)) "$REPO/hack/eks-serve/pool-study/run.sh" >>"$OUT/run.log" 2>&1; then
        log "pool: the six cells ran"
      else
        log "pool stopped: $(cat "$EXDIR/pool-study/STOPPED" 2>/dev/null || echo 'no reason recorded')"
        failed=1
      fi
      # A stopped study leaves its engines up, and a later phase needs the cards.
      # A study that stopped before creating an engine has none to scale, and the Pod wait below still guards the cards.
      for e in pool-premium/qwen-premium pool-contender/qwen-contender pool-shared/qwen-a pool-shared/qwen-b; do
        if ! there="$(k -n "${e%%/*}" get inferencedeployment "${e##*/}" --ignore-not-found -o name 2>>"$OUT/run.log")"; then
          pool_cards_held="the pool engine $e could not be read"
        elif [[ -n "$there" ]]; then
          k -n "${e%%/*}" patch inferencedeployment "${e##*/}" --type merge -p '{"spec":{"replicas":0}}' >>"$OUT/run.log" 2>&1 ||
            pool_cards_held="the pool engine $e could not be scaled to zero"
        fi
      done
      # A later phase binds its Pods to the nodes, so it waits until the study namespaces, which hold only the pool's
      # engines, have no Pod left.
      # The last phase leaves this to the session's scale-down, which waits for the GPU Pods itself.
      if [[ -z "$pool_cards_held" ]] && ((pool_after > 0)); then
        pods_gone "$(($(date +%s) + RELEASE_BUDGET))" "" pool-premium pool-contender pool-shared ||
          pool_cards_held="the pool's engine Pods were still there after ${RELEASE_BUDGET} s"
      fi
      [[ -z "$pool_cards_held" ]] || { log "pool: $pool_cards_held"; failed=1; }
      # The gateway resolves a tenant to its oldest policy, so pool-premium-1 left behind would send a later routing phase's
      # premium-1 requests to the pool's scaled-down namespace instead of prefix-route.
      if k delete gpuquotapolicy pool-premium-1 pool-standard-noisy --ignore-not-found --wait=true --timeout=120s \
        >>"$OUT/run.log" 2>&1; then
        pool_policies_left=""
      else
        log "pool: its tenant policies could not be deleted"
        pool_policies_left=1
        failed=1
      fi
      summary+=("pool: $(head -1 "$EXDIR/pool-study/verdict.txt" 2>/dev/null || echo 'no verdict')")
      release_study_collector pool-study-collector "$EXDIR/pool-study" "$pool_after"
      ;;
    *) log "unknown phase $phase"; summary+=("$phase: unknown, skipped"); failed=1 ;;
  esac
done

{
  echo "gpu case: $(printf '%s; ' "${summary[@]}")"
  cat "$OUT/routing-verdict.txt" 2>/dev/null
  cat "$OUT/triton/triton-table.txt" 2>/dev/null
  cat "$EXDIR/pool-study/verdict.txt" 2>/dev/null
} >"$OUT/verdict.txt"
tee -a "$OUT/run.log" <"$OUT/verdict.txt"
if ((failed)); then
  head -1 "$OUT/verdict.txt" >"$OUT/STOPPED"
  exit 1
fi
exit 0
