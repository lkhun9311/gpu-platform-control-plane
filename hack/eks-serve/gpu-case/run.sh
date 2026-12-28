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
#   BENCHHARNESS_BIN                 the session's preflight build of benchharness, required by a routing or pool phase
set -uo pipefail
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO="$(cd "$HERE/../../.." && pwd)"
: "${CONTEXT:?CONTEXT must name the cluster}" "${EXDIR:?EXDIR must be set}" "${STUDY_DEADLINE:?STUDY_DEADLINE must be set}"
TEARDOWN_RESERVE="${TEARDOWN_RESERVE:-2400}"
PHASES="${GPUCASE_PHASES:-routing owui triton}"
# The routing and pool studies replay with benchharness, and the session builds it before it buys the cards.
# Without that build a study would compile it while the cards bill, so no phase runs instead.
for phase in $PHASES; do
  case "$phase" in
    routing | routing2x2 | pool)
      [[ -n "${BENCHHARNESS_BIN:-}" && -f "$BENCHHARNESS_BIN" && -x "$BENCHHARNESS_BIN" ]] || {
        why="the $phase phase needs BENCHHARNESS_BIN, the session's preflight build of the harness, and has '${BENCHHARNESS_BIN:-}'"
        mkdir -p "$EXDIR/gpu-case" && echo "$why" >"$EXDIR/gpu-case/STOPPED"
        echo "gpu case: $why" >&2
        exit 1
      }
      ;;
  esac
done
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
  # The one timeout that owns kubectl: in the caller's process group, and killed 3 s after a TERM it ignores.
  # --request-timeout, measured with kubectl v1.36.3 on kind at 5 s: it does not cut an exec, busy or silent, or a
  # port-forward, and wait --for=condition and --for=delete keep their own --timeout, but logs -f is cut at it.
  # So nothing follows logs through k, and check-bounded-calls.sh refuses a call that would.
  timeout --foreground -k 3 "$b" kubectl --context "$CONTEXT" --request-timeout=30s "$@"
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
# Set to the phase that deleted the routing engines, until a routing phase that ran to its end brings them back.
engines_gone=""
# Set when the pool phase found premium-1 held by a policy no phase created, or could not read the policies to know.
premium_held=""

# release_collector NS END deletes a study's collector Pod once its evidence is exported and scored, all before END.
# END is the phase's hard deadline, since the session's deadline would let the deletion run into the phases after it.
# The session's purchase gate checks CPU room for one collector, so a second study's collector could not schedule
# beside the first one's.
# A collector that cannot be released sets collector_left, and every later study refuses to start.
collector_left=""
# A stopped study whose export did not confirm its replay stopped sets replay_left: that replay may still be sending
# through the gateway to the routing or pool engines, so no later phase that uses them starts.
replay_left=""
release_collector() {
  if CALL_END=$2 within "$RELEASE_TAIL" -n "$1" delete pod collector --ignore-not-found --wait=true --timeout=120s \
    >>"$OUT/run.log" 2>&1; then
    return 0
  fi
  log "the collector in $1 could not be released"
  collector_left="$1"
  failed=1
}
# EXPORT_S caps a stopped study's export, and RELEASE_TAIL is what the collector's deletion after it may take.
# An export ends by the earlier of EXPORT_S from its start and RELEASE_TAIL before the time the phases after it keep,
# so the export and the deletion both end inside the reserve, whatever the stopped runner already spent of it.
EXPORT_S=300
RELEASE_TAIL=150
# within, left, bound and export_collector, shared with export-left.sh, which the session runs before it destroys the
# cluster.
# shellcheck source=hack/eks-serve/gpu-case/collector-lib.sh
. "$HERE/collector-lib.sh"
# release_study_collector NS STUDY_DIR LATER RC releases a study's collector, after exporting what it holds if the study
# stopped, leaving LATER seconds before STUDY_DEADLINE for the phases after it.
# RC is the runner's exit status: a runner killed outright, by the kernel's OOM killer for one, runs no trap and writes
# no STOPPED, so a non-zero status alone also means the collector may hold the only copy of its live rows.
# An export that cannot finish keeps the collector, so the evidence stays there for the session's own capture, and
# fails the cell it was running.
# The pool runner copies its own live rows when it stops, but only logs a copy that fails, so it is exported here too.
release_study_collector() {
  local rc=0 end why stopped=""
  end=$(($(date +%s) + EXPORT_S))
  ((end > STUDY_DEADLINE - $3 - RELEASE_TAIL)) && end=$((STUDY_DEADLINE - $3 - RELEASE_TAIL))
  [[ -e "$2/STOPPED" || "${4:-1}" != 0 ]] && stopped=1
  # The runner touches replay-launched before it launches a replay, so without it the collector holds no rows, and one
  # that never started (Pending, or its image never pulled) is released rather than kept to block the next study.
  if [[ -n "$stopped" && ! -e "$2/replay-launched" ]]; then
    log "the stopped study in $1 never launched a replay, so its collector holds no rows and is released"
    stopped=""
  fi
  if [[ -n "$stopped" ]]; then
    # A failed call is tried again while the export's time lasts, and each try copies only the files still missing.
    while :; do
      rc=0
      export_collector "$1" "$2/collector-export" "$2" "$end" || rc=$?
      ((rc == 1)) && left "$end" >/dev/null || break
      log "the export from the collector in $1 failed; trying the missing files again"
      sleep 5
    done
  fi
  # A study that never created a collector (4) has nothing to export, and the deletion below finds nothing either.
  ((rc == 0 || rc == 4)) && { release_collector "$1" "$((STUDY_DEADLINE - $3))"; return; }
  # Only an export that returned 0 confirmed the stop, so any other status may leave the replay running.
  [[ -n "$stopped" ]] && replay_left="$1"
  case "$rc" in
    2) why="the replay could not be confirmed stopped, so the collector was kept with it" ;;
    3) why="the reserve ran out before the rows were copied out, so the collector was kept" ;;
    *) why="the rows could not be copied out of the collector, so it was kept" ;;
  esac
  log "the stopped study in $1: $why"
  fail_running_cells "$2" "$why" || log "a running cell under $2 could not be marked failed"
  collector_left="$1"
  failed=1
  # The session runs export-left.sh on this list once more before it destroys the cluster, with the collector in it.
  [[ -n "$stopped" ]] && printf '%s %s\n' "$1" "$2" >>"$OUT/collectors-left.txt"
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
# owners_gone END NS NAMES... succeeds once a read finds no InferenceDeployment and no Deployment of NAMES in NS.
# A deletion that failed leaves its owner to make the Pods again, so an empty Pod list read between two of them proves
# nothing; a read that fails counts as the owners still there, and each read ends by END.
owners_gone() {
  local end=$1 ns=$2 seen
  shift 2
  ((end > CALL_END)) && end=$CALL_END
  while left "$end" >/dev/null; do
    seen="$(CALL_END=$end k -n "$ns" get inferencedeployment,deployment "$@" --ignore-not-found -o name 2>>"$OUT/run.log" ||
      echo unreadable)"
    [[ -z "$seen" ]] && return 0
    sleep 5
  done
  return 1
}
# owners_idle END NS... succeeds once a read of every NS finds each Deployment there scaled to zero.
# The pool's engines are scaled to zero rather than deleted, so their Deployments stay, and one still asking for a
# replica would start a Pod on a card the next phase takes.
owners_idle() {
  local end=$1 ns seen
  shift
  ((end > CALL_END)) && end=$CALL_END
  while left "$end" >/dev/null; do
    seen=""
    for ns in "$@"; do
      seen+="$(CALL_END=$end k -n "$ns" get deployment \
        -o jsonpath='{range .items[*]}{.metadata.name}={.spec.replicas}{"\n"}{end}' 2>>"$OUT/run.log" | grep -v '=0$'
        ((PIPESTATUS[0] == 0)) || echo unreadable)"
    done
    [[ -z "$seen" ]] && return 0
    sleep 5
  done
  return 1
}
release_routing_collector() { release_study_collector prefix-route-collector "$EXDIR/prefix-route-study" "$1" "$2"; }
# replay_guard PHASE refuses a phase after a replay was left unconfirmed, since it would share the gateway or the engines
# that replay may still be using, and its numbers would include that load.
# Every phase calls it first except Triton, which reaches its own engines without the gateway after the routing
# engines' Pods are gone; check-gpucase-pool-phase.sh holds every phase of the case statement to this.
replay_guard() {
  [[ -z "$replay_left" ]] && return 0
  summary+=("$1: not started, the replay in $replay_left was not confirmed stopped and may still use the gateway and engines")
  failed=1
  return 1
}
collector_guard() {
  [[ -z "$collector_left" ]] && return 0
  summary+=("$1: not started, the collector in $collector_left could not be released, and the gate sized room for one")
  failed=1
  return 1
}

# phase_post PHASE: the seconds this script's own work after the phase's runner may take, inside the phase's time.
# A study's collector deletion keeps RELEASE_TAIL, and the pool also hands the cards on, up to RELEASE_BUDGET, first.
phase_post() {
  case "$1" in
    routing | routing2x2) echo "$RELEASE_TAIL" ;;
    pool) echo $((RELEASE_BUDGET + RELEASE_TAIL)) ;;
    *) echo 0 ;;
  esac
}
# phase_entry PHASE: the seconds the cards' handoff before the phase may take; Triton and the pool delete the routing
# engines first.
phase_entry() {
  case "$1" in
    triton | pool) echo "$RELEASE_BUDGET" ;;
    *) echo 0 ;;
  esac
}
# phase_budget PHASE: the seconds its runner's own work may take.
phase_budget() {
  case "$1" in
    routing) echo "$ROUTING_BUDGET" ;;
    routing2x2) echo "$ROUTING2X2_BUDGET" ;;
    owui) echo "$OWUI_BUDGET" ;;
    triton) echo "$TRITON_BUDGET" ;;
    pool) echo "$POOL_BUDGET" ;;
    *) echo 0 ;;
  esac
}
# phase_cost PHASE: a phase's whole allowance, in the order it is spent: the cards' guard, the handoff, the runner's
# work, the runner's stop in TEARDOWN_RESERVE, and phase_post.
# Each term is counted once here and nowhere else, so a phase that spends all of it leaves the next phase exactly its
# own; check-gpucase-pool-phase.sh proves that over every order of the phases, and compares the session's plan with it.
phase_cost() {
  echo $((CARDS_GUARD_S + $(phase_entry "$1") + $(phase_budget "$1") + TEARDOWN_RESERVE + $(phase_post "$1")))
}
# budget_after PHASE: the seconds the selected phases after PHASE need, so a phase reserves only what will still run.
budget_after() {
  local seen="" p total=0
  for p in $PHASES; do
    [[ -n "$seen" ]] && total=$((total + $(phase_cost "$p")))
    [[ "$p" == "$1" ]] && seen=1
  done
  echo "$total"
}
# phase_end PHASE: the phase's hard deadline, the second by which everything it does, a stop included, has ended.
# A runner given the session's STUDY_DEADLINE instead would stop on the later phases' time when it fails late.
phase_end() { echo $((STUDY_DEADLINE - $(budget_after "$1"))); }
# runner_end PHASE: the STUDY_DEADLINE a phase's runner gets: its hard deadline less this script's work after it.
# The runner keeps the session's TEARDOWN_RESERVE before it for its own stop, as it would before the session's end.
runner_end() { echo $(($(phase_end "$1") - $(phase_post "$1"))); }
# phase_admits PHASE NOW succeeds when the phase's whole allowance, started at NOW, ends by its hard deadline.
# It is the one start check every phase makes, before anything else it does.
phase_admits() { (($2 + $(phase_cost "$1") <= $(phase_end "$1"))); }
# admit PHASE refuses PHASE, with the reason in the summary, when phase_admits does.
admit() {
  phase_admits "$1" "$(date +%s)" && return 0
  summary+=("$1: not started, its $(phase_cost "$1") s allowance no longer fits before its hard deadline")
  failed=1
  return 1
}
# cards_guard PHASE END: no Pod is left in a namespace of a phase that ran before, which would hold a card PHASE needs.
# The routing engines are left out: the Open WebUI phase runs on them, and Triton and the pool delete them first.
# Each phase records its namespaces in ran_ns once its runner has started, whatever its outcome.
ran_ns=""
cards_guard() {
  local ns="" n end=$2
  # Admission counted the guard inside the phase's cost, and this keeps it there whatever END the caller passed.
  ((end > $(phase_end "$1"))) && end=$(phase_end "$1")
  for n in $ran_ns; do [[ "$n" == prefix-route ]] || ns+=" $n"; done
  [[ -z "$ns" ]] && return 0
  # shellcheck disable=SC2086  # one argument per namespace
  owners_idle "$end" $ns && pods_gone "$end" "" $ns && return 0
  summary+=("$1: not started, a Deployment or Pod of an earlier phase may still hold a card in:$ns")
  failed=1
  return 1
}
# CARDS_GUARD_S bounds the guard when no handoff came before it, since the phase that ran confirmed its release already.
CARDS_GUARD_S=60

if [[ " $PHASES " == *" owui "* ]]; then
  CONTEXT="$CONTEXT" OUT="$OUT/owui" bash "$HERE/owui-eks.sh" prestart >>"$OUT/run.log" 2>&1 ||
    log "owui: could not start the Open WebUI Pod ahead; the phase will try again"
fi

for phase in $PHASES; do
  case "$phase" in
    routing)
      admit routing || continue
      replay_guard routing || continue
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
      cards_guard routing "$(($(date +%s) + CARDS_GUARD_S))" || continue
      log "routing: $CELLS"
      ran_ns+=" prefix-route"
      if PREFIX_CELLS="$CELLS" CONTEXT="$CONTEXT" EXDIR="$EXDIR" STUDY_DEADLINE="$(runner_end routing)" \
        TEARDOWN_RESERVE="$TEARDOWN_RESERVE" "$REPO/hack/eks-serve/prefix-route-study/run.sh" \
        >>"$OUT/run.log" 2>&1; then
        study_rc=0
        engines_gone=""
        log "routing: the four cells ran"
      else
        study_rc=$?
        log "routing stopped ($study_rc): $(cat "$EXDIR/prefix-route-study/STOPPED" 2>/dev/null || echo 'no reason recorded')"
        failed=1
      fi
      # shellcheck disable=SC2086
      python3 -I "$HERE/score_routing.py" "$EXDIR/prefix-route-study" ${SCORE_ARGS:-} >"$OUT/routing-verdict.txt" 2>"$OUT/routing-score.err" || failed=1
      summary+=("routing: $(head -1 "$OUT/routing-verdict.txt" 2>/dev/null || echo 'no verdict')")
      release_routing_collector "$(budget_after routing)" "$study_rc"
      ;;
    routing2x2)
      admit routing2x2 || continue
      replay_guard routing2x2 || continue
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
      cards_guard routing2x2 "$(($(date +%s) + CARDS_GUARD_S))" || continue
      log "routing2x2: eight cells of the routing 2x2"
      ran_ns+=" prefix-route"
      if ROUTING_STUDY=2x2 CONTEXT="$CONTEXT" EXDIR="$EXDIR" STUDY_DEADLINE="$(runner_end routing2x2)" \
        TEARDOWN_RESERVE="$TEARDOWN_RESERVE" "$REPO/hack/eks-serve/prefix-route-study/run.sh" \
        >>"$OUT/run.log" 2>&1; then
        study_rc=0
        engines_gone=""
        log "routing2x2: the eight cells ran"
      else
        study_rc=$?
        log "routing2x2 stopped ($study_rc): $(cat "$EXDIR/prefix-route-study/STOPPED" 2>/dev/null || echo 'no reason recorded')"
        failed=1
      fi
      # shellcheck disable=SC2086
      python3 -I "$HERE/score_routing.py" "$EXDIR/prefix-route-study" ${SCORE_ARGS:-} >"$OUT/routing-verdict.txt" 2>"$OUT/routing-score.err" || failed=1
      summary+=("routing2x2: $(head -1 "$OUT/routing-verdict.txt" 2>/dev/null || echo 'no verdict')")
      release_routing_collector "$(budget_after routing2x2)" "$study_rc"
      ;;
    owui)
      admit owui || continue
      replay_guard owui || continue
      if [[ -n "$engines_gone" ]]; then
        summary+=("owui: not started, the $engines_gone phase deleted the routing engines and no routing phase brought them back")
        failed=1
        continue
      fi
      cards_guard owui "$(($(date +%s) + CARDS_GUARD_S))" || continue
      end=$(($(runner_end owui) - TEARDOWN_RESERVE))
      if CONTEXT="$CONTEXT" OUT="$OUT/owui" DEADLINE="$end" EXDIR="$EXDIR" bash "$HERE/owui-eks.sh" >>"$OUT/run.log" 2>&1; then
        summary+=("owui: every scenario check passed")
      else
        summary+=("owui: $(tail -1 "$OUT/owui/scenarios.txt" 2>/dev/null || cat "$OUT/owui/STOPPED" 2>/dev/null || echo 'stopped, no reason recorded')")
        failed=1
      fi
      ;;
    triton)
      admit triton || continue
      if [[ -n "$pool_cards_held" ]]; then
        summary+=("triton: not started, $pool_cards_held")
        failed=1
        continue
      fi
      cards_guard triton "$(($(date +%s) + CARDS_GUARD_S))" || continue
      # triton.sh ends its work by DEADLINE, and its stop's release may take 330 s more, inside the reserve before the
      # phase's hard deadline.
      end=$(($(runner_end triton) - TEARDOWN_RESERVE))
      # The routing engines hold both cards until here.
      # A card still held by an engine would leave Triton unschedulable for its whole readiness wait, so this is checked.
      # The deletion and the wait share the one RELEASE_BUDGET the start check kept, so neither can spend the other's.
      hand_end=$(($(date +%s) + RELEASE_BUDGET))
      ((hand_end > $(phase_end triton))) && hand_end=$(phase_end triton)
      engines_gone=triton
      if ! CALL_END=$hand_end k -n prefix-route delete inferencedeployment qwen-a qwen-b --ignore-not-found --wait=true \
        >>"$OUT/run.log" 2>&1; then
        summary+=("triton: not started, the routing engines could not be deleted")
        failed=1
        continue
      fi
      if ! owners_gone "$hand_end" prefix-route qwen-a qwen-b ||
        ! pods_gone "$hand_end" 'app.kubernetes.io/instance in (qwen-a,qwen-b)' prefix-route; then
        summary+=("triton: not started, the routing engines or their Pods were still there after ${RELEASE_BUDGET} s")
        failed=1
        continue
      fi
      if (($(date +%s) + TRITON_BUDGET > end)); then
        summary+=("triton: not started, the cards' release ran past its ${RELEASE_BUDGET} s and the phase no longer fits")
        failed=1
        continue
      fi
      ran_ns+=" gpu-case-engines"
      if CONTEXT="$CONTEXT" OUT="$OUT/triton" DEADLINE="$end" bash "$HERE/triton.sh" >>"$OUT/run.log" 2>&1; then
        summary+=("triton: both rounds ran")
      else
        summary+=("triton stopped: $(cat "$OUT/triton/STOPPED" 2>/dev/null || echo 'no reason recorded')")
        failed=1
      fi
      ;;
    pool)
      admit pool || continue
      replay_guard pool || continue
      collector_guard pool || continue
      cards_guard pool "$(($(date +%s) + CARDS_GUARD_S))" || continue
      # The runner's own work ends TEARDOWN_RESERVE before its end, which leaves the cards' handoff after it and the
      # collector's deletion inside the phase's hard deadline.
      pool_line=$(($(runner_end pool) - TEARDOWN_RESERVE))
      # A routing phase before this one leaves its engines on both cards, and the pool's engines could not schedule.
      # The deletion, the wait for the Pods and the policy cleanup below share the one RELEASE_BUDGET the start check kept.
      hand_end=$(($(date +%s) + RELEASE_BUDGET))
      ((hand_end > $(phase_end pool))) && hand_end=$(phase_end pool)
      engines_gone=pool
      CALL_END=$hand_end k -n prefix-route delete inferencedeployment qwen-a qwen-b --ignore-not-found --wait=true \
        >>"$OUT/run.log" 2>&1 || true
      if ! owners_gone "$hand_end" prefix-route qwen-a qwen-b ||
        ! pods_gone "$hand_end" 'app.kubernetes.io/instance in (qwen-a,qwen-b)' prefix-route; then
        summary+=("pool: not started, the routing engines or their Pods were still there after ${RELEASE_BUDGET} s")
        failed=1
        continue
      fi
      # The routing study leaves prefix-study-premium on premium-1, and a second policy for one tenant would fail the pool
      # runner's one-policy-per-tenant check after its engines were paid for.
      # That policy is the only one a phase of this case creates for the pool's tenants, so it is the only one deleted.
      if ! CALL_END=$hand_end k delete gpuquotapolicy prefix-study-premium --ignore-not-found --wait=true --timeout=120s \
        >>"$OUT/run.log" 2>&1; then
        summary+=("pool: not started, the routing study's policy prefix-study-premium could not be deleted")
        failed=1
        continue
      fi
      # Any other policy on the pool's tenants belongs to someone else, so the phase refuses rather than delete it.
      # Only the two names the pool runner writes are its own, since a pool- prefix alone says nothing about who made it.
      # Each line is "name tenant", so a later routing phase can tell whether premium-1 is among them.
      if ! foreign="$(CALL_END=$hand_end k get gpuquotapolicy -o json 2>>"$OUT/run.log" | python3 -c '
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
      if (($(date +%s) + POOL_BUDGET > pool_line)); then
        summary+=("pool: not started, the cards' release ran past its ${RELEASE_BUDGET} s and the study no longer fits")
        failed=1
        continue
      fi
      log "pool: six cells of the pooled-against-dedicated study"
      ran_ns+=" pool-premium pool-contender pool-shared"
      if CONTEXT="$CONTEXT" EXDIR="$EXDIR" STUDY_DEADLINE="$(runner_end pool)" TEARDOWN_RESERVE="$TEARDOWN_RESERVE" \
        "$REPO/hack/eks-serve/pool-study/run.sh" >>"$OUT/run.log" 2>&1; then
        study_rc=0
        log "pool: the six cells ran"
      else
        study_rc=$?
        log "pool stopped ($study_rc): $(cat "$EXDIR/pool-study/STOPPED" 2>/dev/null || echo 'no reason recorded')"
        failed=1
      fi
      # A stopped study leaves its engines up, and a later phase needs the cards.
      # A study that stopped before creating an engine has none to scale, and the Pod wait below still guards the cards.
      # The scale-down, the wait and the policy cleanup share the one RELEASE_BUDGET phase_post kept for them, and end
      # RELEASE_TAIL before the phase's hard deadline, so the collector's deletion still fits.
      hand_end=$(($(date +%s) + RELEASE_BUDGET))
      ((hand_end > $(phase_end pool) - RELEASE_TAIL)) && hand_end=$(($(phase_end pool) - RELEASE_TAIL))
      for e in pool-premium/qwen-premium pool-contender/qwen-contender pool-shared/qwen-a pool-shared/qwen-b; do
        if ! there="$(CALL_END=$hand_end k -n "${e%%/*}" get inferencedeployment "${e##*/}" --ignore-not-found -o name 2>>"$OUT/run.log")"; then
          pool_cards_held="the pool engine $e could not be read"
        elif [[ -n "$there" ]]; then
          CALL_END=$hand_end k -n "${e%%/*}" patch inferencedeployment "${e##*/}" --type merge -p '{"spec":{"replicas":0}}' \
            >>"$OUT/run.log" 2>&1 || pool_cards_held="the pool engine $e could not be scaled to zero"
        fi
      done
      # A later phase binds its Pods to the nodes, so it waits until the study namespaces, which hold only the pool's
      # engines, have no Pod left.
      # The last phase leaves this to the session's scale-down, which waits for the GPU Pods itself.
      if [[ -z "$pool_cards_held" ]] && (($(budget_after pool) > 0)); then
        { owners_idle "$hand_end" pool-premium pool-contender pool-shared &&
          pods_gone "$hand_end" "" pool-premium pool-contender pool-shared; } ||
          pool_cards_held="the pool's engine Deployments or Pods were still there after ${RELEASE_BUDGET} s"
      fi
      [[ -z "$pool_cards_held" ]] || { log "pool: $pool_cards_held"; failed=1; }
      # The gateway resolves a tenant to its oldest policy, so pool-premium-1 left behind would send a later routing phase's
      # premium-1 requests to the pool's scaled-down namespace instead of prefix-route.
      if CALL_END=$hand_end k delete gpuquotapolicy pool-premium-1 pool-standard-noisy --ignore-not-found --wait=true \
        --timeout=120s >>"$OUT/run.log" 2>&1; then
        pool_policies_left=""
      else
        log "pool: its tenant policies could not be deleted"
        pool_policies_left=1
        failed=1
      fi
      summary+=("pool: $(head -1 "$EXDIR/pool-study/verdict.txt" 2>/dev/null || echo 'no verdict')")
      release_study_collector pool-study-collector "$EXDIR/pool-study" "$(budget_after pool)" "$study_rc"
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
