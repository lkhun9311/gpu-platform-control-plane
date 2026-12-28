#!/usr/bin/env bash
# Drives the GPU case's pool phase (hack/eks-serve/gpu-case/run.sh) against a stub kubectl and stub study runners.
#
# WHY THIS EXISTS
#
# The pool phase clears tenant policies before its runner and leaves its own behind, and both touch objects that other
# phases and other people read.
# The gateway resolves a tenant to its oldest GPUQuotaPolicy, so a policy left for premium-1 or standard-noisy decides
# where a later phase's requests go.
#
# WHAT IT REFUSES
#
#   - a pool phase that deletes a tenant policy no phase of the case created
#   - a pool phase that starts its runner while such a policy still holds one of its tenants, its name prefixed pool- or not
#   - a pool phase that starts its runner when the policies cannot be read
#   - a routing phase after the pool phase that starts while the pool's policies are still there, whether the pool
#     runner finished or stopped, or the policies could not be deleted
#   - a study that starts while an earlier study's collector still holds the CPU the purchase gate sized for one, and a
#     case that ends with either collector left scheduled
#   - a pool runner whose reserve leaves out a routing study after it, or the release of the cards after it
#   - a Triton phase whose start check leaves out the phases after it
#   - a phase before the pool study that leaves out the pool's own release of the cards when a phase follows the pool
#   - a phase after the pool phase that starts when a pool engine could not be scaled to zero or its Pods are still there
#   - a stopped routing study whose collector is deleted before its live rows, row sidecars and replay log are copied
#     out, or deleted although the copy failed
#   - a stopped study's rows copied out while its replay may still be appending to them, or a collector deleted whose
#     replay could not be confirmed stopped
#   - a stopped pool study whose collector is deleted although its rows could not be copied out
#   - a pool study that stopped before creating its engines holding back the next phase although no pool Pod is left
#   - a routing phase that starts after the pool phase found premium-1 held by a policy no phase created, or could not
#     read the policies
#   - a study runner given a deadline past its phase's own, so a late stop spends the later phases' time
#   - a session plan that differs from what run.sh spends on a phase
#   - a partial export that stays final after its replay was confirmed stopped
#   - a phase that starts while a Pod of an earlier phase, Triton's included, may still hold a card
#   - a collector deleted after its runner was killed without writing STOPPED, before its rows were copied out
#   - a handoff that passes on an empty Pod list while the engines' InferenceDeployments or Deployments are still there
#   - a collector kept, and the next study blocked, when its runner never launched a replay
#   - an order of the phases in which one phase spending its whole allowance makes a later phase's start check refuse,
#     or the last phase end past the session's deadline
#
# WHAT IT DOES NOT ESTABLISH
#
# That a real API server deletes the policies within the timeout; the stub deletes at once.
set -uo pipefail

cd "$(dirname "$0")/../.." || exit 1

failures=0
say() { echo; echo "== $*"; }
ok() { echo "   ok: $*"; }
bad() {
	echo "   FAIL: $*" >&2
	failures=$((failures + 1))
}

WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT

# The stub kubectl keeps the cluster's GPUQuotaPolicies as one name=tenant line each in $STATE.
mkdir -p "$WORK/bin"
cat >"$WORK/bin/kubectl" <<'EOF'
#!/usr/bin/env bash
echo "kubectl $*" >>"$CALLS"
args=()
for a in "$@"; do
  case "$a" in --context|--context=*|--request-timeout=*) ;; *) args+=("$a") ;; esac
done
set -- "${args[@]}"
[[ "$1" == "$CONTEXT_NAME" ]] && shift
case "$*" in
  "get gpuquotapolicy -o json")
    [[ -n "${FAIL_POLICY_READ:-}" ]] && exit 1
    python3 -c '
import json, sys
items = []
for line in open(sys.argv[1]).read().split():
    n, t = line.split("=")
    items.append({"metadata": {"name": n}, "spec": {"tenant": t}})
print(json.dumps({"items": items}))' "$STATE" ;;
  "-n "*"-collector delete pod collector"*)
    if [[ -n "${FAIL_COLLECTOR_DELETE:-}" ]]; then exit 1; fi ;;
  # The routing collector holds a stopped cell's rows: its live rows, the final rows' sidecars and the replay's log.
  # COLLECTOR_GONE: the case already deleted it.
  "-n prefix-route-collector get pod collector "*) [[ -n "${COLLECTOR_GONE:-}" ]] || echo "pod/collector" ;;
  # Its replay runs until a pkill reaches it, which ROUTING_REPLAY_STUCK says never happens.
  "-n prefix-route-collector exec collector -- "*pgrep*)
    if [[ -e "$WORK_CASE/routing-replay-killed" ]]; then echo stopped; else echo running; fi ;;
  # REPLAY_KILL_AFTER: the replay ends only at that many signals, as one that outlives a first export's 95 s would.
  "-n prefix-route-collector exec collector -- pkill "*)
    echo x >>"$WORK_CASE/pkills"
    if [[ -n "${REPLAY_KILL_AFTER:-}" ]]; then
      (($(wc -l <"$WORK_CASE/pkills") >= REPLAY_KILL_AFTER)) && touch "$WORK_CASE/routing-replay-killed"
    elif [[ -z "${ROUTING_REPLAY_STUCK:-}" ]]; then touch "$WORK_CASE/routing-replay-killed"; fi ;;
  "-n prefix-route-collector exec collector -- "*)
    if [[ -n "${ROUTING_DONE_CELL:-}" ]]; then printf 'raw-c0.jsonl 0\nraw-c0.jsonl.status.json 0\nreplay-c0.log 0\n'; fi
    # Each file is listed with its size, as the export's listing prints it; 0 lets any copy of it pass.
    printf 'live-raw-c1.jsonl 0\nraw-c1.jsonl.status.json 0\nreplay-c1.log 0\n' ;;
  "-n prefix-route-collector cp collector:/study/"*)
    if [[ -n "${FAIL_EXPORT:-}" ]]; then exit 1; fi
    # FAIL_CP_ONCE: the copy of that one file fails the first time it is asked for, as a dropped connection would.
    if [[ -n "${FAIL_CP_ONCE:-}" && "$*" == *"/$FAIL_CP_ONCE "* && ! -e "$WORK_CASE/cp-failed-once" ]]; then
      touch "$WORK_CASE/cp-failed-once"
      exit 1
    fi
    # A copy records whether the replay had ended when it was made, and one made after the end is the longer, as rows
    # only grow.
    if [[ -e "$WORK_CASE/routing-replay-killed" ]]; then echo '{"replay": "ended", "rows": "all"}' >"${*: -1}"; else echo '{"replay": "running"}' >"${*: -1}"; fi ;;
  "delete gpuquotapolicy "*)
    [[ -n "${FAIL_POOL_DELETE:-}" && "$*" == *pool-premium-1* ]] && exit 1
    # SLOW_POLICY_DELETE: the routing study's policy takes that many seconds of the fake clock to delete.
    if [[ -n "${SLOW_POLICY_DELETE:-}" && "$*" == *prefix-study-premium* ]]; then
      echo $(($(cat "$FAKE_CLOCK" 2>/dev/null || echo 0) + SLOW_POLICY_DELETE)) >"$FAKE_CLOCK"
    fi
    shift 2
    for n in "$@"; do
      [[ "$n" == --* ]] && continue
      grep -v "^$n=" "$STATE" >"$STATE.new"; mv "$STATE.new" "$STATE"
    done ;;
  # The pool collector holds a stopped cell's live rows and log.
  "-n pool-study-collector get pod collector "*) echo "pod/collector" ;;
  # The pool runner has already cancelled its replay.
  "-n pool-study-collector exec collector -- "*pgrep*) echo stopped ;;
  "-n pool-study-collector exec collector -- "*) printf 'live-raw-851-Dedicated2.jsonl 0\nreplay-851-Dedicated2.log 0\n' ;;
  "-n pool-study-collector cp collector:/study/"*)
    if [[ -n "${FAIL_EXPORT:-}" ]]; then exit 1; fi
    echo "{}" >"${*: -1}" ;;
  # POOL_MISSING: the study stopped before it created its engines, so none exists and a patch of one fails.
  "-n pool-"*" get inferencedeployment "*)
    if [[ -z "${POOL_MISSING:-}" ]]; then echo "inferencedeployment/${*: -3:1}"; fi ;;
  "-n pool-"*" patch inferencedeployment "*)
    if [[ -n "${FAIL_POOL_PATCH:-}${POOL_MISSING:-}" ]]; then exit 1; fi ;;
  "-n pool-"*" get pod -o name")
    # SLOW_POOL_READ: each read takes that many seconds of the fake clock, as one that waits on a slow API would.
    if [[ -n "${SLOW_POOL_READ:-}" ]]; then echo $(($(cat "$FAKE_CLOCK" 2>/dev/null || echo 0) + SLOW_POOL_READ)) >"$FAKE_CLOCK"; fi
    if [[ -n "${POOL_PODS_STUCK:-}" ]]; then echo "pod/qwen-a-0"; fi ;;
  # SLOW_ROUTING_DELETE: the deletion takes that many seconds of the fake clock; FAIL_ROUTING_DELETE: it fails.
  "-n prefix-route delete inferencedeployment "*)
    if [[ -n "${SLOW_ROUTING_DELETE:-}" ]]; then echo $(($(cat "$FAKE_CLOCK" 2>/dev/null || echo 0) + SLOW_ROUTING_DELETE)) >"$FAKE_CLOCK"; fi
    [[ -z "${FAIL_ROUTING_DELETE:-}" ]] || exit 1 ;;
  # ROUTING_OWNERS_LEFT: the routing engines' InferenceDeployment is still there, though its Pods are not at this read.
  "-n prefix-route get inferencedeployment,deployment "*)
    if [[ -n "${ROUTING_OWNERS_LEFT:-}" ]]; then echo "inferencedeployment.serving/qwen-a"; fi ;;
  # POOL_DEPLOY_UP: a pool engine's Deployment still asks for a replica, though no Pod is there at this read.
  "-n pool-premium get deployment -o jsonpath="*)
    if [[ -n "${POOL_DEPLOY_UP:-}" ]]; then echo "qwen-premium=1"; else echo "qwen-premium=0"; fi ;;
  # TRITON_PODS_LEFT: the Triton phase's Pods never leave.
  "-n gpu-case-engines get pod "*)
    if [[ -n "${TRITON_PODS_LEFT:-}" ]]; then echo "pod/triton"; fi ;;
  # ROUTING_PODS_STUCK: the routing engines' Pods never leave.
  "-n prefix-route get pod "*)
    if [[ -n "${ROUTING_PODS_STUCK:-}" ]]; then echo "pod/qwen-a-1"; fi ;;
  *" get pod "*) : ;;
  *) : ;;
esac
EOF
chmod +x "$WORK/bin/kubectl"
# Waits pass at once, so a bounded wait that runs out does so in a moment.
# The fake sleep moves a fake clock on instead of waiting, and date +%s reads that clock, so a wait bounded in seconds
# ends as it would in a session without the test waiting for it.
cat >"$WORK/bin/sleep" <<'EOF'
#!/bin/sh
echo $(($(cat "$FAKE_CLOCK" 2>/dev/null || echo 0) + ${1%.*})) >"$FAKE_CLOCK"
EOF
cat >"$WORK/bin/date" <<'EOF'
#!/bin/sh
if [ "$*" = "+%s" ]; then echo $(($(/usr/bin/date +%s) + $(cat "$FAKE_CLOCK" 2>/dev/null || echo 0))); else exec /usr/bin/date "$@"; fi
EOF
chmod +x "$WORK/bin/date"
chmod +x "$WORK/bin/sleep"
# The bound each kubectl call was given, so a test can read the window a call had and not only that it was made.
cat >"$WORK/bin/timeout" <<'EOF2'
#!/usr/bin/env bash
[[ -n "${WORK_CASE:-}" && "$1 $2 $3" == "--foreground -k 3" ]] && echo "$4 ${*:5}" >>"$WORK_CASE/bounds"
exec /usr/bin/timeout "$@"
EOF2
# FAIL_MV_TO: a rename onto a file of that name fails, as on a full or read-only disk, after its copy succeeded.
cat >"$WORK/bin/mv" <<'EOF2'
#!/usr/bin/env bash
[[ -n "${FAIL_MV_TO:-}" && "${*: -1}" == */"$FAIL_MV_TO" ]] && exit 1
exec /usr/bin/mv "$@"
EOF2
chmod +x "$WORK/bin/timeout" "$WORK/bin/mv"

# A copy of the tree run.sh reads, with each study runner replaced by one that records the policies it found.
TREE="$WORK/tree"
mkdir -p "$TREE/hack/eks-serve/gpu-case" "$TREE/hack/eks-serve/pool-study" "$TREE/hack/eks-serve/prefix-route-study"
# The shared export code and the session's last export exist only once the case was split, so each is copied if present.
for f in run.sh triton.sh collector-lib.sh export-left.sh; do
	[[ -e "hack/eks-serve/gpu-case/$f" ]] && cp "hack/eks-serve/gpu-case/$f" "$TREE/hack/eks-serve/gpu-case/"
done
cat >"$TREE/hack/eks-serve/pool-study/run.sh" <<'EOF'
#!/usr/bin/env bash
sort "$STATE" | tr '\n' ' ' >"$WORK_CASE/pool-saw.txt"
echo "$TEARDOWN_RESERVE $STUDY_DEADLINE" >"$WORK_CASE/pool-reserve.txt"
grep -c -- "-n prefix-route-collector delete pod collector" "$CALLS" >"$WORK_CASE/pool-saw-collector.txt"
printf 'pool-premium-1=premium-1\npool-standard-noisy=standard-noisy\n' >>"$STATE"
mkdir -p "$EXDIR/pool-study"
# RUNNERS_USE_ALL: the runner spends its whole time, stop included, so the fake clock reads its STUDY_DEADLINE.
if [[ -n "${RUNNERS_USE_ALL:-}" ]]; then
  echo $(($(cat "$FAKE_CLOCK" 2>/dev/null || echo 0) + STUDY_DEADLINE - $(date +%s))) >"$FAKE_CLOCK"
fi
# The marker the real runner touches before its first replay; POOL_NEVER_LAUNCHED: it stopped before one.
[[ -n "${POOL_NEVER_LAUNCHED:-}" ]] || touch "$EXDIR/pool-study/replay-launched"
if [[ -n "${POOL_STOPS:-}" ]]; then echo "stub stop" >"$EXDIR/pool-study/STOPPED"; exit 1; fi
# POOL_KILLED: killed outright, as the OOM killer would, so no trap writes STOPPED.
[[ -z "${POOL_KILLED:-}" ]] || exit 137
echo "verdict: stub" >"$EXDIR/pool-study/verdict.txt"
EOF
cat >"$TREE/hack/eks-serve/prefix-route-study/run.sh" <<'EOF'
#!/usr/bin/env bash
sort "$STATE" | tr '\n' ' ' >"$WORK_CASE/routing-saw.txt"
echo "$TEARDOWN_RESERVE $STUDY_DEADLINE" >"$WORK_CASE/routing-reserve.txt"
grep -c -- "-n pool-study-collector delete pod collector" "$CALLS" >"$WORK_CASE/routing-saw-collector.txt"
echo "prefix-study-premium=premium-1" >>"$STATE"
mkdir -p "$EXDIR/prefix-route-study"
# RUNNERS_USE_ALL: the runner spends its whole time, stop included, so the fake clock reads its STUDY_DEADLINE.
if [[ -n "${RUNNERS_USE_ALL:-}" ]]; then
  echo $(($(cat "$FAKE_CLOCK" 2>/dev/null || echo 0) + STUDY_DEADLINE - $(date +%s))) >"$FAKE_CLOCK"
fi
# ROUTING_RUNS_LEFT: the runner ends that many seconds before its phase's hard deadline, its collector's 150 s included.
if [[ -n "${ROUTING_RUNS_LEFT:-}" ]]; then
  echo $(($(cat "$FAKE_CLOCK" 2>/dev/null || echo 0) + STUDY_DEADLINE + 150 - ROUTING_RUNS_LEFT - $(date +%s))) >"$FAKE_CLOCK"
fi
# The marker the real runner touches before its first replay; ROUTING_NEVER_LAUNCHED: it stopped before one, as when
# its collector never started.
[[ -n "${ROUTING_NEVER_LAUNCHED:-}" ]] || touch "$EXDIR/prefix-route-study/replay-launched"
# ROUTING_KILLED: killed outright mid-cell, so no trap writes STOPPED and the cell is still recorded running.
if [[ -n "${ROUTING_KILLED:-}" ]]; then
  mkdir -p "$EXDIR/prefix-route-study/cells/c1"
  echo '{"cell": "c1", "outcome": "running"}' >"$EXDIR/prefix-route-study/cells/c1/cell.json"
  exit 137
fi
if [[ -n "${ROUTING_STOPS:-}" ]]; then
  mkdir -p "$EXDIR/prefix-route-study/cells/c1" "$EXDIR/prefix-route-study/cells/c0"
  if [[ -n "${ROUTING_DONE_CELL:-}" ]]; then
    echo '{"cell": "c0", "outcome": "complete"}' >"$EXDIR/prefix-route-study/cells/c0/cell.json"
  fi
  echo '{"cell": "c1", "outcome": "running"}' >"$EXDIR/prefix-route-study/cells/c1/cell.json"
  echo "stub stop" >"$EXDIR/prefix-route-study/STOPPED"
  exit 1
fi
EOF
printf 'print("verdict: stub")\n' >"$TREE/hack/eks-serve/gpu-case/score_routing.py"
# Open WebUI's phase records that it ran; its prestart, before any phase, records nothing.
cat >"$TREE/hack/eks-serve/gpu-case/owui-eks.sh" <<'EOF'
#!/usr/bin/env bash
[[ "${1:-}" == prestart ]] && exit 0
touch "$WORK_CASE/owui-saw"
exit 1
EOF
chmod +x "$TREE"/hack/eks-serve/*/run.sh

# run_case NAME PHASES POLICIES...: runs run.sh with the stub cluster holding POLICIES and prints its exit status.
run_case() {
	local name=$1 phases=$2
	shift 2
	local d="$WORK/$name"
	mkdir -p "$d/ex"
	printf '%s\n' "$@" >"$d/state"
	echo $(($(date +%s) + ${CASE_LEFT:-100000})) >"$d/deadline"
	PATH="$WORK/bin:$PATH" FAKE_CLOCK="$d/clock" CALLS="$d/calls" STATE="$d/state" WORK_CASE="$d" CONTEXT_NAME=stub \
		CONTEXT=stub EXDIR="$d/ex" STUDY_DEADLINE="$(cat "$d/deadline")" TEARDOWN_RESERVE="${CASE_RESERVE:-0}" GPUCASE_PHASES="$phases" \
		BENCHHARNESS_BIN="${CASE_BIN-$WORK/benchharness}" \
		bash "$TREE/hack/eks-serve/gpu-case/run.sh" >"$d/out" 2>&1
	echo $?
}

# The session's preflight build, which the stub runners never run.
printf '#!/bin/sh\n' >"$WORK/benchharness" && chmod +x "$WORK/benchharness"

say "a phase that replays with the harness does not start without the session's build of it"
# Mutation that turns it red: drop run.sh's check of BENCHHARNESS_BIN, so a runner builds after the cards are billing.
for phases in pool routing routing2x2; do
	rc=$(CASE_BIN='' run_case "no-harness-$phases" "$phases")
	if ((rc != 0)) && [[ ! -e "$WORK/no-harness-$phases/pool-saw.txt" && ! -e "$WORK/no-harness-$phases/routing-saw.txt" ]] &&
		grep -q "BENCHHARNESS_BIN" "$WORK/no-harness-$phases/out"; then
		ok "$phases: refused, $(grep -o "BENCHHARNESS_BIN.*" "$WORK/no-harness-$phases/out" | head -1 | cut -c1-110)"
	else
		bad "$phases: exit $rc without BENCHHARNESS_BIN: $(tail -2 "$WORK/no-harness-$phases/out")"
	fi
done
rc=$(CASE_BIN="$WORK/no-such-harness" run_case no-harness-file pool)
((rc != 0)) && [[ ! -e "$WORK/no-harness-file/pool-saw.txt" ]] && ok "a BENCHHARNESS_BIN that is not a file is refused too" ||
	bad "the pool runner started with BENCHHARNESS_BIN naming nothing"
CASE_BIN='' run_case no-harness-owui owui >/dev/null
[[ -e "$WORK/no-harness-owui/owui-saw" ]] && ok "Open WebUI, which replays nothing, needs no harness" ||
	bad "Open WebUI did not start without a harness: $(tail -2 "$WORK/no-harness-owui/out")"

say "a tenant policy no phase created is left alone, and the pool runner does not start"
rc=$(run_case foreign pool "team-x-premium=premium-1" "other=team-b")
grep -q "^team-x-premium=premium-1$" "$WORK/foreign/state" && ok "team-x-premium is still there" ||
	bad "the pool phase deleted team-x-premium, a policy it did not create"
[[ ! -e "$WORK/foreign/pool-saw.txt" ]] && ok "the pool runner was not started" ||
	bad "the pool runner started with a foreign policy on premium-1"
((rc != 0)) && grep -q "pool: not started" "$WORK/foreign/ex/gpu-case/verdict.txt" && ok "the case failed and says why" ||
	bad "exit $rc, verdict: $(cat "$WORK/foreign/ex/gpu-case/verdict.txt" 2>/dev/null)"

say "a foreign policy whose name starts with pool- is not taken for one of the pool's own"
run_case prefixed pool "pool-experiment=premium-1" >/dev/null
grep -q "^pool-experiment=premium-1$" "$WORK/prefixed/state" && [[ ! -e "$WORK/prefixed/pool-saw.txt" ]] &&
	ok "pool-experiment is still there and the pool runner was not started" ||
	bad "pool-experiment passed the preflight: $(cat "$WORK/prefixed/pool-saw.txt" 2>/dev/null || echo 'or was deleted')"

say "a routing phase does not start after the pool phase found a foreign policy on premium-1"
run_case foreign-then-routing "pool routing" "team-x-premium=premium-1" >/dev/null
[[ ! -e "$WORK/foreign-then-routing/routing-saw.txt" ]] &&
	grep -q "routing: not started" "$WORK/foreign-then-routing/ex/gpu-case/verdict.txt" &&
	ok "the routing runner was not started, and the verdict says why" ||
	bad "the routing runner started with team-x-premium holding premium-1"
FAIL_POLICY_READ=1 run_case unreadable-then-routing "pool routing" >/dev/null
[[ ! -e "$WORK/unreadable-then-routing/routing-saw.txt" ]] && ok "nor after the pool phase could not read the policies" ||
	bad "the routing runner started although the pool phase could not read the policies"
run_case noisy-then-routing "pool routing" "old-noisy=standard-noisy" >/dev/null
[[ -e "$WORK/noisy-then-routing/routing-saw.txt" ]] && ok "a foreign policy on standard-noisy alone does not stop routing" ||
	bad "routing did not start although only standard-noisy had a foreign policy"

say "the routing study's own policy is deleted before the pool runner"
rc=$(run_case routing-left pool "prefix-study-premium=premium-1" "other=team-b")
[[ "$(cat "$WORK/routing-left/pool-saw.txt" 2>/dev/null)" == "other=team-b " ]] &&
	ok "the pool runner found only the unrelated team-b policy" ||
	bad "the pool runner found: $(cat "$WORK/routing-left/pool-saw.txt" 2>/dev/null || echo 'it did not start')"

say "an unreadable policy list does not start the pool runner"
FAIL_POLICY_READ=1 run_case unreadable pool "prefix-study-premium=premium-1" >/dev/null
[[ ! -e "$WORK/unreadable/pool-saw.txt" ]] && ok "the pool runner was not started" ||
	bad "the pool runner started although the policies could not be read"

say "a routing phase after the pool phase finds none of the pool's policies"
for c in "finished:" "stopped:1"; do
	name="pool-then-routing-${c%%:*}"
	POOL_STOPS="${c#*:}" run_case "$name" "pool routing" >/dev/null
	saw="$(cat "$WORK/$name/routing-saw.txt" 2>/dev/null || echo 'did not start')"
	if [[ "$saw" != *pool-* && "$saw" != "did not start" ]]; then
		ok "after a ${c%%:*} pool runner the routing runner found '$saw'"
	else
		bad "after a ${c%%:*} pool runner the routing runner found: $saw"
	fi
done

say "a routing phase does not start when the pool's policies could not be deleted"
FAIL_POOL_DELETE=1 run_case undeleted "pool routing" >/dev/null
if [[ ! -e "$WORK/undeleted/routing-saw.txt" ]] && grep -q "routing: not started" "$WORK/undeleted/ex/gpu-case/verdict.txt"; then
	ok "the routing runner was not started, and the verdict says why"
else
	bad "the routing runner started with the pool's policies possibly in place"
fi

say "each study's collector is released after its evidence is exported"
run_case routing-then-pool "routing pool" >/dev/null
[[ "$(cat "$WORK/routing-then-pool/pool-saw-collector.txt" 2>/dev/null)" -ge 1 ]] &&
	ok "the routing collector was deleted before the pool runner started" ||
	bad "the pool runner started with the routing collector still scheduled"
grep -q -- "-n pool-study-collector delete pod collector" "$WORK/routing-then-pool/calls" &&
	ok "the pool collector was deleted after the pool phase" || bad "the pool collector was left scheduled"
run_case pool-then-routing-collector "pool routing" >/dev/null
[[ "$(cat "$WORK/pool-then-routing-collector/routing-saw-collector.txt" 2>/dev/null)" -ge 1 ]] &&
	ok "the pool collector was deleted before the routing runner started" ||
	bad "the routing runner started with the pool collector still scheduled"
FAIL_COLLECTOR_DELETE=1 run_case collector-stuck "routing pool" >/dev/null
[[ ! -e "$WORK/collector-stuck/pool-saw.txt" ]] && grep -q "pool: not started" "$WORK/collector-stuck/ex/gpu-case/verdict.txt" &&
	ok "a collector that could not be released stops the next study before it starts" ||
	bad "the pool runner started although the routing collector could not be released"

say "a study runner's hard deadline keeps back what the phases after it need, so a late stop cannot spend it"
# A runner gets the session's reserve for its own stop and a STUDY_DEADLINE that is its phase's hard deadline less
# run.sh's work after it.
# With no reserve, pool then routing: routing's 60 s guard, first start, four cells of 1,500 s and its collector's 150 s,
# then the pool's handoff of 300 s and its collector's 150 s; the 2x2 has eight cells.
# Routing then pool: the pool's guard, handoff in, first start and six cells of 1,200 s, handoff out and its 150 s, then
# routing's own 150 s.
for c in "pool routing:pool:8160" "pool routing2x2:pool:14160" "routing pool:routing:9660"; do
	phases=${c%%:*} rest=${c#*:}
	who=${rest%%:*} want=${rest#*:}
	name="hard-${phases// /-}"
	run_case "$name" "$phases" >/dev/null
	read -r reserve sd <"$WORK/$name/$who-reserve.txt" 2>/dev/null
	kept=$(($(cat "$WORK/$name/deadline") - ${sd:-0}))
	[[ "$reserve" == 0 && "$kept" == "$want" ]] && ok "$phases: the $who runner ends $kept s before the case's deadline" ||
		bad "$phases: the $who runner got reserve '${reserve:-}' and ends $kept s before the case's deadline, not $want"
done

say "the session plans each phase for what run.sh spends on it"
# The session's gpucase block, evaluated with its node waits at zero, leaves only the phases and its fixed 1,200 s.
session_block=$(awk '/^  gpucase\)$/ { inside = 1; next } inside && /^    ;;$/ { exit } inside { print }' hack/eks-gitops-session.sh)
# run.sh's plan uses the reserve the session passes it.
reserve=$(sed -nE 's/^    GPUCASE_RESERVE=([0-9]+)$/\1/p' hack/eks-gitops-session.sh)
[[ -n "$reserve" ]] || bad "the session's GPUCASE_RESERVE was not found"
run_block="TEARDOWN_RESERVE=${reserve:-0}
$(grep -E '^(triton_const\(\) |TRITON_BUDGET=|RELEASE_BUDGET=|POOL_BUDGET=|ROUTING_BUDGET=|ROUTING2X2_BUDGET=|OWUI_BUDGET=|RELEASE_TAIL=|CARDS_GUARD_S=)' \
	hack/eks-serve/gpu-case/run.sh hack/eks-serve/gpu-case/collector-lib.sh | cut -d: -f2-)
$(for fn in phase_post phase_entry phase_budget phase_cost budget_after phase_end runner_end phase_admits; do
	awk -v fn="$fn" '$0 ~ "^" fn "\\(\\) \\{" { inside = 1 } inside { print } inside && (/^\}/ || /\}$/) { exit }' hack/eks-serve/gpu-case/run.sh
done)"
for phases in "routing owui triton" "pool routing" "routing pool" "pool routing2x2" "routing triton pool"; do
	s_plan=$(WAIT_GPU_NODE=0 WAIT_GPU_PLUGIN=0 WAIT_GPU_GONE=0 GPUCASE_PHASES="$phases" bash -c 'die() { echo "die: $*"; exit 1; }
		'"$session_block"'
		echo $((PREFIX_GPU_BUDGET - 1200))' 2>&1)
	r_plan=$(HERE=hack/eks-serve/gpu-case bash -c "$run_block"'
		t=0; for p in '"$phases"'; do t=$((t + $(phase_cost "$p"))); done; echo "$t"' 2>&1)
	[[ "$s_plan" =~ ^[0-9]+$ && "$s_plan" == "$r_plan" ]] && ok "$phases: the session and run.sh both plan $s_plan s" ||
		bad "$phases: the session plans '$s_plan' and run.sh '$r_plan'"
done
if grep -q '^      end=\$((\$(runner_end triton) - TEARDOWN_RESERVE))$' hack/eks-serve/gpu-case/run.sh; then
	ok "the Triton phase's start check keeps back the phases after it"
else
	bad "the Triton phase starts on time a later phase was counted on"
fi

say "the cards are handed on only once every pool engine is scaled to zero and its Pods are gone"
for c in "FAIL_POOL_PATCH:routing" "POOL_PODS_STUCK:routing" "POOL_PODS_STUCK:routing2x2" "POOL_PODS_STUCK:triton" "FAIL_POOL_PATCH:triton"; do
	v=${c%%:*} next=${c#*:} name="held-$v-$next"
	env "$v=1" bash -c "$(declare -f run_case); WORK='$WORK' TREE='$TREE' run_case '$name' 'pool $next'" >/dev/null
	if [[ ! -e "$WORK/$name/routing-saw.txt" ]] && grep -q "$next: not started" "$WORK/$name/ex/gpu-case/verdict.txt"; then
		ok "$v: $next was not started"
	else
		bad "$v: $next started on cards the pool may still hold: $(head -1 "$WORK/$name/ex/gpu-case/verdict.txt")"
	fi
done

say "a stopped routing study's rows are copied out of its collector before the collector is deleted"
ROUTING_STOPS=1 run_case routing-stopped "routing pool" >/dev/null
x="$WORK/routing-stopped/ex/prefix-route-study/collector-export"
if [[ -s "$x/live-raw-c1.jsonl" && -s "$x/raw-c1.jsonl.status.json" && -s "$x/replay-c1.log" ]]; then
	ok "the live rows, the sidecar and the log are in prefix-route-study/collector-export"
else
	bad "collector-export holds: $(ls "$x" 2>/dev/null | tr '\n' ' ')"
fi
cp_at=$(grep -n "prefix-route-collector cp collector:/study/live-raw-c1.jsonl" "$WORK/routing-stopped/calls" | head -1 | cut -d: -f1)
del_at=$(grep -n -- "-n prefix-route-collector delete pod collector" "$WORK/routing-stopped/calls" | head -1 | cut -d: -f1)
[[ -n "$cp_at" && -n "$del_at" ]] && ((cp_at < del_at)) && ok "copied (call $cp_at) before the delete (call $del_at)" ||
	bad "the copy (call '$cp_at') did not precede the delete (call '$del_at')"
kill_at=$(grep -n "prefix-route-collector exec collector -- pkill" "$WORK/routing-stopped/calls" | head -1 | cut -d: -f1)
[[ -n "$kill_at" && -n "$cp_at" ]] && ((kill_at < cp_at)) && ok "its replay was stopped (call $kill_at) before the copy" ||
	bad "the replay was not stopped (call '$kill_at') before the copy (call '$cp_at')"
ROUTING_REPLAY_STUCK=1 ROUTING_STOPS=1 run_case replay-stuck "routing pool" >/dev/null
if ! grep -q -- "-n prefix-route-collector delete pod collector" "$WORK/replay-stuck/calls" &&
	[[ ! -e "$WORK/replay-stuck/pool-saw.txt" ]] &&
	grep -q '"outcome": "failed: ' "$WORK/replay-stuck/ex/prefix-route-study/cells/c1/cell.json" &&
	[[ -s "$WORK/replay-stuck/ex/prefix-route-study/collector-export/live-raw-c1.jsonl" ]] &&
	grep -q "partial" "$WORK/replay-stuck/ex/prefix-route-study/collector-export/PARTIAL" 2>/dev/null; then
	ok "a replay that cannot be stopped keeps the collector, fails the running cell, and blocks the pool study"
else
	bad "a replay that could not be stopped: $(grep -c "delete pod collector" "$WORK/replay-stuck/calls") deletes, cell $(cat "$WORK/replay-stuck/ex/prefix-route-study/cells/c1/cell.json"), export: $(ls "$WORK/replay-stuck/ex/prefix-route-study/collector-export" 2>/dev/null | tr '\n' ' ')"
fi
FAIL_EXPORT=1 ROUTING_STOPS=1 run_case export-failed "routing pool" >/dev/null

say "a stopped study's export ends inside the reserve, and copies only what the runner did not"
# 100 s before the deadline is less than the 150 s the deletion keeps, so nothing may be copied and the collector stays.
# The runner spends all but 100 s of its phase's 7,710 s, so the export has 100 s before the phase's hard deadline.
CASE_LEFT=7810 ROUTING_RUNS_LEFT=100 ROUTING_STOPS=1 run_case export-late routing >/dev/null
# The phase may make no kubectl call at all, and then there is no call log.
touch "$WORK/export-late/calls"
late_cp=$(grep -c -- "-n prefix-route-collector cp " "$WORK/export-late/calls")
if [[ "$late_cp" == 0 ]] && ! grep -q -- "-n prefix-route-collector delete pod collector" "$WORK/export-late/calls" &&
	grep -q '"outcome": "failed: the reserve ran out' "$WORK/export-late/ex/prefix-route-study/cells/c1/cell.json"; then
	ok "with 100 s left nothing was copied, the collector was kept and the running cell failed"
else
	bad "with 100 s left: $late_cp copies, cell $(cat "$WORK/export-late/ex/prefix-route-study/cells/c1/cell.json")"
fi
ROUTING_DONE_CELL=1 ROUTING_STOPS=1 run_case export-skip routing >/dev/null
skipped=$(grep -c -- "-n prefix-route-collector cp collector:/study/[a-z-]*c0" "$WORK/export-skip/calls")
copied=$(grep -c -- "-n prefix-route-collector cp collector:/study/[a-z-]*c1" "$WORK/export-skip/calls")
[[ "$skipped" == 0 && "$copied" == 3 ]] && ok "the complete cell's three files were skipped and the stopped cell's three copied" ||
	bad "$skipped of the complete cell's files and $copied of the stopped cell's were copied"
glob=$(cat "$TREE"/hack/eks-serve/gpu-case/{run.sh,collector-lib.sh} 2>/dev/null | grep -oE "for f in [a-z*. -]+; do \[ -e" | head -1)
[[ "$glob" == "for f in live-raw-"* ]] && ok "the live rows are listed first: $glob" || bad "the live rows are not listed first: '$glob'"
# The worst case: the export ends by the earlier of EXPORT_S from its start and RELEASE_TAIL before what the phases after
# it keep, and the deletion is bounded by RELEASE_TAIL, so both end by STUDY_DEADLINE less those phases' time.
# Inside the 600 s reserve the pool runner's own stop spends at most 541 s, so this export gets at most 59 s, and with
# less than RELEASE_TAIL left it copies nothing and keeps the collector rather than spend past the deadline.
src="$TREE/hack/eks-serve/gpu-case/run.sh"
e=$(sed -nE 's/^EXPORT_S=([0-9]+)$/\1/p' "$src")
t=$(sed -nE 's/^RELEASE_TAIL=([0-9]+)$/\1/p' "$src")
if [[ -n "$e" && -n "$t" ]] && grep -q 'within "$RELEASE_TAIL" -n "$1" delete pod collector' "$src" &&
	grep -q 'STUDY_DEADLINE - $3 - RELEASE_TAIL' "$src"; then
	ok "export end <= min(start + $e, STUDY_DEADLINE - later - $t), deletion <= $t: both end by STUDY_DEADLINE - later"
else
	bad "the export or the deletion is not bounded by the deadline (EXPORT_S '$e', RELEASE_TAIL '$t')"
fi
if ! grep -q -- "-n prefix-route-collector delete pod collector" "$WORK/export-failed/calls" &&
	[[ ! -e "$WORK/export-failed/pool-saw.txt" ]]; then
	ok "a copy that failed keeps the collector, and the pool study does not start beside it"
else
	bad "the collector was deleted, or the pool study started, after the copy failed"
fi

say "a copy whose rename fails is a failed export, so the collector is kept"
FAIL_MV_TO=live-raw-c1.jsonl ROUTING_STOPS=1 run_case export-mv-failed routing >/dev/null
if ! grep -q -- "-n prefix-route-collector delete pod collector" "$WORK/export-mv-failed/calls" &&
	grep -q "prefix-route-collector" "$WORK/export-mv-failed/ex/gpu-case/collectors-left.txt" 2>/dev/null &&
	[[ ! -e "$WORK/export-mv-failed/ex/prefix-route-study/collector-export/live-raw-c1.jsonl" ]]; then
	ok "the live rows never landed, and the collector holding them was kept and listed for export-left.sh"
else
	bad "after a failed rename: $(grep -c "delete pod collector" "$WORK/export-mv-failed/calls") deletes, left: $(cat "$WORK/export-mv-failed/ex/gpu-case/collectors-left.txt" 2>/dev/null)"
fi

say "the collector's deletion ends by its phase's hard deadline, not a fresh RELEASE_TAIL past it"
# The routing study ran to 60 s before its phase's hard deadline, and the pool phase after it keeps its own time,
# so the deletion may have 60 s and no more.
CASE_LEFT=100000 ROUTING_RUNS_LEFT=60 run_case release-late "routing pool" >/dev/null
b=$(grep -- "-n prefix-route-collector delete pod collector" "$WORK/release-late/bounds" 2>/dev/null | head -1 | cut -d' ' -f1)
[[ -n "$b" ]] && ((b <= 60)) && ok "the deletion was given $b s, inside the 60 s left in its phase" ||
	bad "the deletion was given '${b}' s with 60 s left in its phase"

say "a stopped pool study's collector is kept when its rows cannot be copied out"
POOL_STOPS=1 run_case pool-stopped pool >/dev/null
[[ -s "$WORK/pool-stopped/ex/pool-study/collector-export/live-raw-851-Dedicated2.jsonl" ]] &&
	grep -q -- "-n pool-study-collector delete pod collector" "$WORK/pool-stopped/calls" &&
	ok "the rows were copied to pool-study/collector-export, then the collector was released" ||
	bad "pool-study/collector-export holds: $(ls "$WORK/pool-stopped/ex/pool-study/collector-export" 2>/dev/null | tr '\n' ' ')"
FAIL_EXPORT=1 POOL_STOPS=1 run_case pool-export-failed "pool routing" >/dev/null
if ! grep -q -- "-n pool-study-collector delete pod collector" "$WORK/pool-export-failed/calls" &&
	[[ ! -e "$WORK/pool-export-failed/routing-saw.txt" ]]; then
	ok "a copy that failed keeps the pool collector, and the routing study does not start beside it"
else
	bad "the pool collector was deleted, or routing started, after the copy failed"
fi

say "engines a stopped pool study never created do not hold back the next phase"
POOL_MISSING=1 POOL_STOPS=1 run_case pool-missing "pool routing" >/dev/null
[[ -e "$WORK/pool-missing/routing-saw.txt" ]] && ok "routing started, since no pool Pod was left" ||
	bad "routing did not start: $(head -1 "$WORK/pool-missing/ex/gpu-case/verdict.txt")"
! grep -q -- "-n pool-premium patch inferencedeployment" "$WORK/pool-missing/calls" &&
	ok "no patch was sent to an engine that does not exist" || bad "a missing engine was patched"

say "a phase before the pool study keeps back the pool's release of the cards on both sides and its collector's deletion"
# The pool is its guard, release in, first start and cells (9,060 s), its release out (300 s) and its collector's 150 s;
# the routing study before it keeps its own 150 s, and a 2x2 after the pool its 13,710 s.
for c in "routing pool:9660" "routing pool routing2x2:23370"; do
	name="before-pool-$(tr ' ' - <<<"${c%%:*}")"
	run_case "$name" "${c%%:*}" >/dev/null
	read -r reserve sd <"$WORK/$name/routing-reserve.txt" 2>/dev/null
	kept=$(($(cat "$WORK/$name/deadline") - ${sd:-0}))
	[[ "$reserve" == 0 && "$kept" == "${c#*:}" ]] && ok "${c%%:*}: the routing runner ends $kept s before the case's deadline" ||
		bad "${c%%:*}: the routing runner got reserve '${reserve:-}' and ends $kept s before the deadline, not ${c#*:}"
done

say "the cards' handoff after the pool ends by its wall-clock bound, however slow each read is"
# Each read of the pool namespaces takes 30 s and the Pods never leave, so only the clock can end the wait.
SLOW_POOL_READ=30 POOL_PODS_STUCK=1 run_case slow-handoff "pool routing" >/dev/null
reads=$(grep -cE -- "-n pool-(premium|contender|shared) get pod -o name" "$WORK/slow-handoff/calls")
spent=$(cat "$WORK/slow-handoff/clock" 2>/dev/null)
# 300 s of handoff at three 30 s reads and a 5 s pause a round is four rounds, so at most twelve reads and a few more
# seconds than the bound for the read that was under way.
if ((reads <= 15)) && [[ ! -e "$WORK/slow-handoff/routing-saw.txt" ]]; then
	ok "the handoff made $reads reads in $spent fake seconds, then held the cards"
else
	bad "the handoff made $reads reads in $spent fake seconds"
fi

say "the cards' handoff before the pool is one RELEASE_BUDGET, the deletion and the policy cleanup included"
# The routing engines' deletion takes 200 s and their Pods never leave, so only one shared deadline ends the handoff.
SLOW_ROUTING_DELETE=200 ROUTING_PODS_STUCK=1 run_case slow-delete pool >/dev/null
spent=$(cat "$WORK/slow-delete/clock" 2>/dev/null)
((${spent:-0} <= 335)) && [[ ! -e "$WORK/slow-delete/pool-saw.txt" ]] &&
	ok "the deletion and the wait took $spent fake seconds together, and the pool did not start" ||
	bad "the deletion and the wait took ${spent:-no} fake seconds, past the 300 s the start check kept"
# The pool's allowance is exactly 9,510 s, and the deletion's 200 s and the policy's 200 s overrun its 60 s guard and
# 300 s handoff together, so the study no longer fits its time.
CASE_LEFT=9510 SLOW_ROUTING_DELETE=200 SLOW_POLICY_DELETE=200 run_case slow-policy pool >/dev/null
[[ ! -e "$WORK/slow-policy/pool-saw.txt" ]] && grep -q "pool: not started" "$WORK/slow-policy/ex/gpu-case/verdict.txt" &&
	ok "a handoff that ran past its 300 s does not start a study that no longer fits" ||
	bad "the pool started after a $(cat "$WORK/slow-policy/clock" 2>/dev/null) s handoff with 9,510 s left"

say "a failed export is tried again for the missing files, and the session copies what is left before the destroy"
FAIL_CP_ONCE=replay-c1.log ROUTING_STOPS=1 run_case export-retry routing >/dev/null
x="$WORK/export-retry/ex/prefix-route-study/collector-export"
live_cps=$(grep -c -- "-n prefix-route-collector cp collector:/study/live-raw-c1.jsonl" "$WORK/export-retry/calls")
if [[ -s "$x/replay-c1.log" && "$live_cps" == 1 ]] && grep -q -- "-n prefix-route-collector delete pod collector" "$WORK/export-retry/calls"; then
	ok "the second try copied only the log the first could not, and the collector was then released"
else
	bad "after one failed copy: log $(ls "$x" 2>/dev/null | tr '\n' ' '), live rows copied $live_cps times"
fi
# The case kept a collector; the session's last export copies the files still missing and never fails the destroy.
FAIL_EXPORT=1 ROUTING_STOPS=1 run_case export-kept routing >/dev/null
d="$WORK/export-kept"
if [[ -x "$TREE/hack/eks-serve/gpu-case/export-left.sh" && -s "$d/ex/gpu-case/collectors-left.txt" ]]; then
	PATH="$WORK/bin:$PATH" FAKE_CLOCK="$d/clock" CALLS="$d/calls-left" STATE="$d/state" WORK_CASE="$d" CONTEXT_NAME=stub \
		CONTEXT=stub EXDIR="$d/ex" EXPORT_LEFT_S=60 bash "$TREE/hack/eks-serve/gpu-case/export-left.sh" >"$d/left.out" 2>&1
	rc=$?
	[[ $rc == 0 && -s "$d/ex/prefix-route-study/collector-export/live-raw-c1.jsonl" ]] &&
		ok "export-left.sh copied the kept collector's live rows and exited 0" ||
		bad "export-left.sh exited $rc and left: $(ls "$d/ex/prefix-route-study/collector-export" 2>/dev/null | tr '\n' ' ')"
	FAIL_EXPORT=1 PATH="$WORK/bin:$PATH" FAKE_CLOCK="$d/clock" CALLS="$d/calls-left2" STATE="$d/state" WORK_CASE="$d" \
		CONTEXT_NAME=stub CONTEXT=stub EXDIR="$d/ex" EXPORT_LEFT_S=60 bash "$TREE/hack/eks-serve/gpu-case/export-left.sh" \
		>>"$d/left.out" 2>&1
	rc=$?
	[[ $rc == 0 ]] && ok "export-left.sh exits 0 when its copies fail, so it never holds up the destroy" ||
		bad "export-left.sh exited $rc when its copies failed"
else
	bad "no export-left.sh, or the kept collector was not listed in collectors-left.txt"
fi
session=hack/eks-gitops-session.sh
td=$(awk '/^train_down\(\) \{/ { inside = 1 } inside { print } inside && /^\}/ { exit }' "$session")
if grep -qE 'timeout -k [0-9]+ [0-9]+ env .*export-left\.sh' <<<"$td" && grep -qE '^\s+>>.*\|\| true$' <<<"$td"; then
	ok "the session's train_down runs export-left.sh under a timeout that cannot fail the destroy"
else
	bad "train_down does not run export-left.sh under a timeout with || true"
fi

say "a partial export is copied again once its replay is confirmed stopped, and only then loses PARTIAL"
# The first export's 95 s of signals do not end the replay, so its copy is PARTIAL, and a failed copy makes it try again.
# The replay ends during the second try, so every file must be copied again from the stopped replay.
REPLAY_KILL_AFTER=25 FAIL_CP_ONCE=replay-c1.log ROUTING_STOPS=1 run_case partial-refresh routing >/dev/null
x="$WORK/partial-refresh/ex/prefix-route-study/collector-export"
if [[ ! -e "$x/PARTIAL" ]] && grep -q '"ended"' "$x/live-raw-c1.jsonl" 2>/dev/null &&
	grep -q -- "-n prefix-route-collector delete pod collector" "$WORK/partial-refresh/calls"; then
	ok "the live rows were copied after the replay ended, PARTIAL was removed and the collector released"
else
	bad "PARTIAL $([[ -e "$x/PARTIAL" ]] && echo kept || echo removed), live rows: $(cat "$x/live-raw-c1.jsonl" 2>/dev/null)"
fi
# A replay still running on the second try keeps the export PARTIAL and the collector.
REPLAY_KILL_AFTER=1000 FAIL_CP_ONCE=replay-c1.log ROUTING_STOPS=1 run_case partial-kept routing >/dev/null
x="$WORK/partial-kept/ex/prefix-route-study/collector-export"
[[ -e "$x/PARTIAL" ]] && ! grep -q -- "-n prefix-route-collector delete pod collector" "$WORK/partial-kept/calls" &&
	ok "a replay never confirmed stopped leaves the export PARTIAL and the collector kept" ||
	bad "a replay never confirmed stopped: PARTIAL $([[ -e "$x/PARTIAL" ]] && echo kept || echo removed)"

say "no phase starts on the gateway or engines a replay not confirmed stopped may still be using"
# The routing replay ignores every signal, so the export ends PARTIAL and the collector is kept with the replay in it.
# Mutation that turns these red: drop the replay guard from the owui or the pool phase.
for next in owui pool routing2x2; do
	ROUTING_REPLAY_STUCK=1 ROUTING_STOPS=1 run_case "replay-left-$next" "routing $next" >/dev/null
	d="$WORK/replay-left-$next"
	if [[ ! -e "$d/owui-saw" && ! -e "$d/pool-saw.txt" ]] &&
		grep -q "$next: not started, the replay in prefix-route-collector was not confirmed stopped" "$d/ex/gpu-case/verdict.txt"; then
		ok "$next was not started, and the verdict says the replay may still be running"
	else
		bad "$next after an unconfirmed stop: $(cat "$d/ex/gpu-case/verdict.txt" 2>/dev/null || echo 'no verdict')"
	fi
done
# A routing2x2 after routing is refused by the session, so its line above is the replay guard's, not the shared directory's.
# A stop the export confirmed leaves nothing running, so Open WebUI starts as before.
ROUTING_STOPS=1 run_case replay-stopped-owui "routing owui" >/dev/null
[[ -e "$WORK/replay-stopped-owui/owui-saw" ]] && ok "after a confirmed stop Open WebUI started" ||
	bad "after a confirmed stop Open WebUI did not start: $(cat "$WORK/replay-stopped-owui/ex/gpu-case/verdict.txt")"
say "Open WebUI starts after a pool or Triton phase only when a routing phase between them brought the engines back"
# Mutations that turn these red: drop engines_gone's check from the owui phase, or clear it whatever the routing phase did.
for phases in "pool routing owui" "triton routing owui" "pool routing2x2 owui"; do
	run_case "back-${phases// /-}" "$phases" >/dev/null
	[[ -e "$WORK/back-${phases// /-}/owui-saw" ]] && ok "$phases: Open WebUI started" ||
		bad "$phases: Open WebUI did not start: $(cat "$WORK/back-${phases// /-}/ex/gpu-case/verdict.txt")"
done
gone() {
	local d="$WORK/$1"
	[[ ! -e "$d/owui-saw" ]] && grep -q "owui: not started, the $2 phase deleted the routing engines" "$d/ex/gpu-case/verdict.txt" &&
		ok "$3" || bad "$3: $(cat "$d/ex/gpu-case/verdict.txt" 2>/dev/null || echo 'no verdict')"
}
POOL_PODS_STUCK=1 run_case gone-held "pool routing owui" >/dev/null
gone gone-held pool "a routing phase skipped after a pool cleanup failure leaves Open WebUI unstarted"
ROUTING_STOPS=1 run_case gone-stopped "triton routing owui" >/dev/null
gone gone-stopped triton "a routing phase that stopped did not bring the engines back, so Open WebUI does not start"
run_case gone-order "routing pool owui" >/dev/null
gone gone-order pool "a pool phase after the routing phase leaves Open WebUI unstarted"
# The rule is pinned once over every phase run.sh knows: each guards first, or is named here with why it need not.
# Triton runs its own engines in its own namespace, reaches them without the gateway, and deletes the routing engines
# and waits for their Pods to go before it starts, so a replay left running reaches no engine of its.
unguarded=""
for phase in $(sed -nE 's/^    ([a-z0-9]+)\)$/\1/p' hack/eks-serve/gpu-case/run.sh); do
	[[ "$phase" == triton ]] && continue
	awk -v p="$phase" '$0 == "    " p ")" { getline a; getline b; exit !(a ~ /admit / && b == "      replay_guard " p " || continue") }' \
		hack/eks-serve/gpu-case/run.sh || unguarded+=" $phase"
done
phases_seen=$(sed -nE 's/^    ([a-z0-9]+)\)$/\1/p' hack/eks-serve/gpu-case/run.sh | tr '\n' ' ')
[[ -z "$unguarded" && "$phases_seen" == *"owui "* && "$phases_seen" == *"pool "* ]] &&
	ok "every phase but Triton checks the replay first: $phases_seen" || bad "phases without the replay guard:$unguarded (saw: $phases_seen)"

say "the last export copies a replay it cannot stop as PARTIAL, inside a window shorter than the stop's 95 s"
# The case kept the collector with nothing copied, and the session's last try has 90 s, less than the stop's own budget.
# A stop that spent the whole window would leave the only copy of the completed requests in a cluster about to go.
FAIL_EXPORT=1 ROUTING_REPLAY_STUCK=1 ROUTING_STOPS=1 run_case stuck-left routing >/dev/null
d="$WORK/stuck-left"
ROUTING_REPLAY_STUCK=1 PATH="$WORK/bin:$PATH" FAKE_CLOCK="$d/clock" CALLS="$d/calls-left" STATE="$d/state" WORK_CASE="$d" \
	CONTEXT_NAME=stub CONTEXT=stub EXDIR="$d/ex" EXPORT_LEFT_S=90 bash "$TREE/hack/eks-serve/gpu-case/export-left.sh" \
	>"$d/left.out" 2>&1
rc=$?
x="$d/ex/prefix-route-study/collector-export"
if [[ $rc == 0 && -s "$x/live-raw-c1.jsonl" ]] && grep -q partial "$x/PARTIAL" 2>/dev/null; then
	ok "the live rows were copied and marked PARTIAL with 90 s left"
else
	bad "with 90 s left and a replay that will not stop: exit $rc, export holds: $(ls -A "$x" 2>/dev/null | tr '\n' ' ')"
fi

say "export-left.sh says when the collector is already gone"
d="$WORK/export-kept"
COLLECTOR_GONE=1 PATH="$WORK/bin:$PATH" FAKE_CLOCK="$d/clock" CALLS="$d/calls-gone" STATE="$d/state" WORK_CASE="$d" \
	CONTEXT_NAME=stub CONTEXT=stub EXDIR="$d/ex" EXPORT_LEFT_S=60 bash "$TREE/hack/eks-serve/gpu-case/export-left.sh" \
	>"$d/gone.out" 2>&1
rc=$?
if [[ $rc == 0 ]] && grep -q "no collector is left" "$d/gone.out" && ! grep -q "every file the collector" "$d/gone.out"; then
	ok "it logs that no collector is left"
else
	bad "with the collector gone it exited $rc and logged: $(cat "$d/gone.out")"
fi

say "no phase starts while a Pod of an earlier phase may still hold a card"
for next in routing pool; do
	TRITON_PODS_LEFT=1 run_case "triton-left-$next" "triton $next" >/dev/null
	if [[ ! -e "$WORK/triton-left-$next/$next-saw.txt" ]] &&
		grep -q "$next: not started" "$WORK/triton-left-$next/ex/gpu-case/verdict.txt"; then
		ok "Triton's Pods left: $next was not started"
	else
		bad "Triton's Pods left: $next started: $(head -1 "$WORK/triton-left-$next/ex/gpu-case/verdict.txt" 2>/dev/null)"
	fi
done
run_case triton-gone-routing "triton routing" >/dev/null
[[ -e "$WORK/triton-gone-routing/routing-saw.txt" ]] && ok "with Triton's Pods gone, routing starts" ||
	bad "routing did not start after Triton's Pods were gone: $(head -1 "$WORK/triton-gone-routing/ex/gpu-case/verdict.txt")"

say "a runner killed before it wrote STOPPED still has its collector exported, and kept when the export fails"
ROUTING_KILLED=1 run_case routing-killed "routing pool" >/dev/null
x="$WORK/routing-killed/ex/prefix-route-study/collector-export"
cp_at=$(grep -n "prefix-route-collector cp collector:/study/live-raw-c1.jsonl" "$WORK/routing-killed/calls" | head -1 | cut -d: -f1)
del_at=$(grep -n -- "-n prefix-route-collector delete pod collector" "$WORK/routing-killed/calls" | head -1 | cut -d: -f1)
[[ -s "$x/live-raw-c1.jsonl" && -n "$cp_at" && -n "$del_at" ]] && ((cp_at < del_at)) &&
	ok "the live rows were copied (call $cp_at) before the collector was deleted (call $del_at)" ||
	bad "after a kill: copy at call '$cp_at', delete at call '$del_at'"
FAIL_EXPORT=1 ROUTING_KILLED=1 run_case routing-killed-noexport "routing pool" >/dev/null
d="$WORK/routing-killed-noexport"
if ! grep -q -- "-n prefix-route-collector delete pod collector" "$d/calls" && [[ ! -e "$d/pool-saw.txt" ]] &&
	grep -q "prefix-route-collector" "$d/ex/gpu-case/collectors-left.txt" 2>/dev/null; then
	ok "a failed export after a kill keeps the collector, lists it for the session and blocks the next study"
else
	bad "a failed export after a kill: $(grep -c "delete pod collector" "$d/calls") deletes, list: $(cat "$d/ex/gpu-case/collectors-left.txt" 2>/dev/null)"
fi
POOL_KILLED=1 run_case pool-killed pool >/dev/null
grep -q -- "-n pool-study-collector cp collector:/study/" "$WORK/pool-killed/calls" &&
	ok "a pool runner killed outright has its collector exported" || bad "a killed pool runner's collector was not exported"

say "a handoff needs the engines' owners gone or idle, not only an empty Pod list"
FAIL_ROUTING_DELETE=1 ROUTING_OWNERS_LEFT=1 run_case owners-left-pool "routing pool" >/dev/null
[[ ! -e "$WORK/owners-left-pool/pool-saw.txt" ]] && grep -q "pool: not started" "$WORK/owners-left-pool/ex/gpu-case/verdict.txt" &&
	ok "a failed delete with the InferenceDeployment still there does not start the pool" ||
	bad "the pool started with the routing InferenceDeployment still there"
ROUTING_OWNERS_LEFT=1 run_case owners-left-triton "routing triton" >/dev/null
grep -q "triton: not started, the routing engines" "$WORK/owners-left-triton/ex/gpu-case/verdict.txt" &&
	ok "nor Triton" || bad "Triton started with the routing InferenceDeployment still there: $(head -1 "$WORK/owners-left-triton/ex/gpu-case/verdict.txt")"
POOL_DEPLOY_UP=1 run_case deploy-up "pool routing" >/dev/null
[[ ! -e "$WORK/deploy-up/routing-saw.txt" ]] && grep -q "routing: not started" "$WORK/deploy-up/ex/gpu-case/verdict.txt" &&
	ok "a pool Deployment still asking for a replica keeps routing from starting" ||
	bad "routing started with a pool Deployment still asking for a replica"

say "a collector whose runner never launched a replay is released, and the next study starts"
FAIL_EXPORT=1 ROUTING_NEVER_LAUNCHED=1 ROUTING_STOPS=1 run_case never-launched "routing pool" >/dev/null
d="$WORK/never-launched"
if grep -q -- "-n prefix-route-collector delete pod collector" "$d/calls" && ! grep -q -- "-n prefix-route-collector cp " "$d/calls" &&
	[[ -e "$d/pool-saw.txt" ]]; then
	ok "the empty collector was released without an export, and the pool study started"
else
	bad "never launched: $(grep -c "delete pod collector" "$d/calls") deletes, pool $([[ -e "$d/pool-saw.txt" ]] && echo started || echo 'not started')"
fi
for runner in hack/eks-serve/pool-study/run.sh hack/eks-serve/prefix-route-study/run.sh; do
	mark=$(grep -n 'touch "$OUT/replay-launched"' "$runner" | head -1 | cut -d: -f1)
	launch=$(grep -n 'nohup ./benchharness replay' "$runner" | head -1 | cut -d: -f1)
	[[ -n "$mark" && -n "$launch" ]] && ((mark < launch)) && ok "$runner touches replay-launched (line $mark) before the launch (line $launch)" ||
		bad "$runner: replay-launched at line '$mark', the launch at line '$launch'"
done

say "a phase that spends its whole allowance leaves every later phase its own, in every order of the phases"
# The whole chain in one place: the watchdog's GPU deadline, the session's scale-down before it, the case's deadline the
# session passes, each phase's hard deadline inside that, and each phase's runner, handoffs and calls inside its own.
# Every term is read from the session and run.sh, so a link that moves in either file is checked here.
session=hack/eks-gitops-session.sh
session_waits="$(grep -E '^(WAIT_GPU_NODE|WAIT_GPU_PLUGIN|WAIT_GPU_GONE)=|^SESSION_SCALE_DOWN_EXTRA=' "$session")"
# The minutes are computed once, before the cost check, and the arming takes that value; both lines are read, so a
# deadline armed from anything else is not found.
gpu_min_line="$(grep -m1 -E '^ +GPUCASE_GPU_MIN=\$\(\(\(PREFIX_GPU_BUDGET' "$session" | sed 's/^ *//')"
grep -qE '^ +gpu_min="\$GPUCASE_GPU_MIN"$' "$session" && gpu_min_line="$gpu_min_line; gpu_min=\$GPUCASE_GPU_MIN" || gpu_min_line=""
case_deadline_lines="$(grep -E '^ +GPUCASE_DEADLINE=' "$session" | sed 's/^ *//')"
case_deadline_expr="$(grep -B1 'bash hack/eks-serve/gpu-case/run.sh' "$session" | sed -nE 's/.*STUDY_DEADLINE="([^"]+)".*/\1/p')"
[[ -n "$session_waits" && -n "$gpu_min_line" && -n "$case_deadline_expr" ]] ||
	bad "the session's waits, GPU deadline or case deadline were not found in $session"
# Every order the session admits: routing and routing2x2 never together, and owui after pool or Triton only with a
# routing phase between them.
orders=()
perm() {
	local pre=$1 rest=$2 p
	[[ -n "$pre" ]] && orders+=("${pre# }")
	for p in $rest; do perm "$pre $p" "$(tr ' ' '\n' <<<"$rest" | grep -vx "$p" | tr '\n' ' ')"; done
}
perm "" "routing routing2x2 owui triton pool"
admitted=0 refused=0
for o in "${orders[@]}"; do
	[[ " $o " == *" routing "* && " $o " == *" routing2x2 "* ]] && continue
	# What stands before owui, from the last routing phase on, must hold no phase that deletes the routing engines.
	before="${o%%owui*}"
	[[ "$o" == *owui* && "${before##*routing}" =~ (pool|triton) ]] && continue
	admitted=$((admitted + 1))
	# Each phase starts the second the one before reaches its hard deadline, the case starting as late as the session
	# allows, and spends every term of its allowance; the internal deadlines must nest inside it.
	why=$(HERE=hack/eks-serve/gpu-case PHASES="$o" GPUCASE_PHASES="$o" bash -c "$session_waits"'
		die() { echo "die: $*"; exit 1; }
		'"$session_block"'
		'"$run_block"'
		total=0; for p in $PHASES; do total=$((total + $(phase_cost "$p"))); done
		# The watchdog removes the nodes at GPU_DEADLINE, armed gpu_min minutes before it, just before the purchase.
		GPU_DEADLINE=1000000000
		'"$gpu_min_line"'
		armed=$((GPU_DEADLINE - gpu_min * 60))
		'"$case_deadline_lines"'
		D='"$case_deadline_expr"'
		# The scale-down the session runs after the case must end before the watchdog takes the nodes.
		((D + WAIT_GPU_GONE + SESSION_SCALE_DOWN_EXTRA <= GPU_DEADLINE)) ||
			{ echo "the case may run to $((D + WAIT_GPU_GONE + SESSION_SCALE_DOWN_EXTRA - GPU_DEADLINE)) s into the scale-down the watchdog cuts"; exit 1; }
		# Exactly once on each side: the case gives up one scale-down, and the budget bought one, no more and no less.
		((GPU_DEADLINE - D == WAIT_GPU_GONE + SESSION_SCALE_DOWN_EXTRA)) ||
			{ echo "the case deadline keeps $((GPU_DEADLINE - D)) s for the scale-down, not $((WAIT_GPU_GONE + SESSION_SCALE_DOWN_EXTRA))"; exit 1; }
		bought=$PREFIX_GPU_BUDGET gone=$WAIT_GPU_GONE
		WAIT_GPU_GONE=0
		'"$session_block"'
		((bought - PREFIX_GPU_BUDGET == gone)) ||
			{ echo "the budget counts $((bought - PREFIX_GPU_BUDGET)) s of scale-down, not WAIT_GPU_GONE once"; exit 1; }
		WAIT_GPU_GONE=$gone PREFIX_GPU_BUDGET=$bought
		# The case starts once the nodes have joined and qualified, at worst, and still fits every phase it was bought for.
		((armed + WAIT_GPU_NODE + WAIT_GPU_PLUGIN + total <= D)) ||
			{ echo "the phases do not fit between the nodes qualifying and the case deadline"; exit 1; }
		STUDY_DEADLINE=$D
		now=$((D - total))
		for p in $PHASES; do
			phase_admits "$p" "$now" || { echo "$p refused at $now"; exit 1; }
			h=$((now + CARDS_GUARD_S + $(phase_entry "$p")))
			line=$(($(runner_end "$p") - TEARDOWN_RESERVE))
			((h + $(phase_budget "$p") <= line)) || { echo "$p: its runner gets less than its budget"; exit 1; }
			if [[ "$p" == triton ]]; then
				(($(runner_end "$p") - TEARDOWN_RESERVE + 330 <= $(phase_end "$p") - $(phase_post "$p"))) ||
					{ echo "triton: its release runs past its hard deadline"; exit 1; }
			fi
			if [[ "$p" == pool ]]; then
				(($(runner_end "$p") + RELEASE_BUDGET <= $(phase_end "$p") - RELEASE_TAIL)) ||
					{ echo "pool: its exit handoff runs into its collector'"'"'s deletion"; exit 1; }
			fi
			now=$(phase_end "$p")
		done
		((now <= D)) || { echo "the last phase ends $((now - D)) s past the deadline"; exit 1; }
		echo fits' 2>&1)
	[[ "$why" == fits ]] || { refused=$((refused + 1)); bad "$o: $why"; }
done
((admitted > 0 && refused == 0)) && ok "all $admitted orders fit, each phase spending its whole allowance" ||
	bad "$refused of $admitted orders do not fit"
# And in the case itself: a routing study and a pool study that each spend their whole time, stop included, leave Triton
# its start, with the session's 600 s reserve.
CASE_RESERVE=600 RUNNERS_USE_ALL=1 run_case use-all "routing pool triton" >/dev/null
d="$WORK/use-all"
if [[ -e "$d/pool-saw.txt" ]] && ! grep -q "not started" "$d/ex/gpu-case/verdict.txt"; then
	ok "after both studies spent their whole time, the pool and Triton both started"
else
	bad "after the studies spent their whole time: $(head -1 "$d/ex/gpu-case/verdict.txt")"
fi

echo
if ((failures)); then
	echo "check-gpucase-pool-phase: $failures failure(s)" >&2
	exit 1
fi
echo "check-gpucase-pool-phase: every check passed"
