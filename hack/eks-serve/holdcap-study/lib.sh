# shellcheck shell=bash
# Functions run.sh sources, kept apart so hack/test/check-holdcap-run-lib.sh can run them against a stub kubectl.
#
# The caller defines k (kubectl bound to the context), log, stop, meta and engine_pods_json, and sets CONTEXT, OUT,
# COLLECTOR_NS, SERVE_NS and SERVE_INFD.

# The GPU-hours-saved study reuses this runner with arms of its own, registered in
# docs/superpowers/specs/2026-12-12-gpu-hours-saved-registration.md.
# The functions below that take a study ID answer, for the hold-cap study's runs, what the runner hard-coded before.
SAVED_STUDY_ID=gpu-hours-saved-2026-12-12
# The capacity study adds, per block, the shared card without admission and a second rung at 1.5 times the load,
# registered in docs/superpowers/specs/2026-12-12-holdcap-capacity-registration.md.
CAPACITY_STUDY_ID=holdcap-capacity-2026-12-12
# The reproduction study runs only the shared card under HoldCap and under Off, per block, to test on a fresh card the
# lines fixed from earlier sessions, registered in docs/superpowers/specs/2026-12-13-holdcap-reproduce-registration.md.
REPRODUCE_STUDY_ID=holdcap-reproduce-2026-12-13

# holdcap_repeats prints how many repetitions of a block set a study registers, and fails for a study it does not know.
# The repeat registers three (docs/superpowers/specs/2026-12-06-holdcap-repeat-run-plan.md); every earlier run one,
# and so does each session of the split repeat that replaced it.
holdcap_repeats() {
  case "$1" in
    holdcap-product-repeat-2026-12-06) echo 3 ;;
    holdcap-product-transfer-2026-10-15 | holdcap-product-transfer-r2-2026-10-15 | holdcap-product-transfer-bound-off-2026-10-21) echo 1 ;;
    holdcap-product-split-2026-12-07-r1 | holdcap-product-split-2026-12-07-r2 | holdcap-product-split-2026-12-07-r3 | holdcap-product-split-2026-12-07-r4) echo 1 ;;
    "$SAVED_STUDY_ID" | "$CAPACITY_STUDY_ID" | "$REPRODUCE_STUDY_ID") echo 1 ;;
    *) return 1 ;;
  esac
}

# holdcap_arms prints the arms each block of a study runs, before the registered order is applied.
holdcap_arms() {
  case "$1" in
    "$SAVED_STUDY_ID") echo "Shared DedicatedPremium DedicatedContender" ;;
    "$CAPACITY_STUDY_ID") echo "Shared SharedOff DedicatedPremium DedicatedContender Shared-x150 SharedOff-x150 DedicatedContender-x150" ;;
    "$REPRODUCE_STUDY_ID") echo "Off HoldCap" ;;
    *) holdcap_repeats "$1" >/dev/null && echo "Off HoldCap" ;;
  esac
}

# holdcap_registered_order prints every block's arms in the order the registration states, for the runner to compare
# with the order it computes, so a renamed arm cannot silently reorder the cells.
holdcap_registered_order() {
  case "$1" in
    "$SAVED_STUDY_ID") echo "DedicatedContender DedicatedPremium Shared DedicatedContender DedicatedPremium Shared DedicatedPremium Shared DedicatedContender " ;;
    "$CAPACITY_STUDY_ID") echo "DedicatedContender-x150 SharedOff DedicatedContender DedicatedPremium Shared-x150 SharedOff-x150 Shared SharedOff-x150 DedicatedContender-x150 Shared-x150 SharedOff DedicatedContender DedicatedPremium Shared Shared-x150 DedicatedPremium SharedOff DedicatedContender-x150 Shared DedicatedContender SharedOff-x150 " ;;
    "$REPRODUCE_STUDY_ID") echo "Off HoldCap HoldCap Off HoldCap Off " ;;
    *) holdcap_repeats "$1" >/dev/null && echo "Off HoldCap HoldCap Off HoldCap Off " ;;
  esac
}

# arm_mode prints the admission mode an arm's engine runs in.
# The dedicated arms are Off because a tenant alone on its card has nobody to be admitted against.
# SharedOff is the shared card with no admission between the tenants, the capacity study's control for HoldCap.
arm_mode() {
  case "$1" in
    Off | DedicatedPremium | DedicatedContender | SharedOff | SharedOff-x150 | DedicatedContender-x150) echo Off ;;
    HoldCap | Shared | Shared-x150) echo HoldCap ;;
    *) return 1 ;;
  esac
}

# arm_trace prints the trace an arm replays in block i (1 to 3).
# A dedicated arm replays only its own tenant's rows of the block's trace, at their original offsets, which is what that
# tenant would send to a card of its own; derive_traces.py makes them and checks them against saved/derived-traces.sha256.
# An arm named -x150 replays its trace at 1.5 times the load, as scale_traces.py derives it against
# capacity/scaled-traces.sha256.
arm_trace() {
  case "$1" in
    DedicatedPremium) echo "trace-premium-$2.jsonl" ;;
    DedicatedContender) echo "trace-contender-$2.jsonl" ;;
    DedicatedContender-x150) echo "trace-contender-$2-x150.jsonl" ;;
    Shared-x150 | SharedOff-x150) echo "trace-off-$2-x150.jsonl" ;;
    *) echo "trace-off-$2.jsonl" ;;
  esac
}

# holdcap_cell_budget prints the seconds one cell may take.
# The saved study's nine cells get 1,200 s each, not 1,500, so the session's TTL, and with it the worst-case bill, fits
# the owner's $10; the registration's cost section derives it.
# Every cell of the 2026-12-09 session took 638 to 654 s with its engine Ready 158 to 174 s after the cell began, and
# 1,200 s still leaves the engine about 400 s.
# The capacity study keeps 1,200 s for its 1.5x cells too, whose replay is a third shorter, so one budget covers both rungs
# and its own cost section prices every cell at it.
holdcap_cell_budget() {
  case "$1" in
    "$SAVED_STUDY_ID" | "$CAPACITY_STUDY_ID" | "$REPRODUCE_STUDY_ID") echo 1200 ;;
    *) echo 1500 ;;
  esac
}

# holdcap_scorer prints the scorer that applies a study's registered rules.
holdcap_scorer() {
  case "$1" in
    "$SAVED_STUDY_ID") echo score_saved.py ;;
    "$CAPACITY_STUDY_ID") echo score_capacity.py ;;
    "$REPRODUCE_STUDY_ID") echo score_reproduce.py ;;
    *) echo score.py ;;
  esac
}

# holdcap_max_spot prints the most an hour of the card may cost for a study whose registration fixes it, or nothing.
holdcap_max_spot() {
  case "$1" in
    "$SAVED_STUDY_ID" | "$CAPACITY_STUDY_ID" | "$REPRODUCE_STUDY_ID") echo 0.68 ;;
  esac
}

# holdcap_max_ttl prints the longest TTL a study's cost ceiling was computed for, or nothing.
holdcap_max_ttl() {
  case "$1" in
    "$SAVED_STUDY_ID") echo 320 ;;
    # 21 cells of 1,200 s with the same waits need 560 minutes, and the capacity registration's $20 ceiling is for that.
    "$CAPACITY_STUDY_ID") echo 560 ;;
    # Six cells of 1,200 s with the same waits need 260 minutes, and the reproduction registration prices that TTL.
    "$REPRODUCE_STUDY_ID") echo 260 ;;
  esac
}

# repetition_dir is where one repetition's run is written: the study's own directory when there is one repetition,
# as every earlier run was laid out, and repeat-<k> beneath it otherwise, so score.py reads each as a run of its own.
repetition_dir() {
  local out=$1 rep=$2 repeats=$3
  if ((repeats == 1)); then echo "$out"; else echo "$out/repeat-$rep"; fi
}

# collector_name is a cell's name on the collector, which every repetition shares, so the replay's files and request
# IDs of one repetition never meet another's; the evidence keeps the registered cell name.
collector_name() {
  local name=$1 rep=$2 repeats=$3
  if ((repeats == 1)); then echo "$name"; else echo "r$rep-$name"; fi
}

# refuse_used_output fails when a directory the study writes into already holds anything.
# The cells are written under fixed names, so a second attempt into the same directory would overwrite the first in
# place and leave six directories that mix the two.
refuse_used_output() {
  local dir=$1
  if [[ -n "$(ls -A "$dir" 2>/dev/null)" ]]; then
    printf 'refusing %s: it already holds an earlier attempt'"'"'s files, and every attempt is kept\n' "$dir" >&2
    return 1
  fi
}

# export_replay_files copies a cell's replay outputs off the collector into its directory, by an epoch deadline.
# It tries every file even after one fails, so a cell that fails still keeps whatever the collector holds.
# Every copy is bounded by what is left of the one deadline, because kubectl cp streams through exec, the request
# timeout does not end a stalled stream, and a fresh timeout per file would let four stalls run past the cell's end.
# A file is copied beside its destination and moved in only when whole, so a retry cut off part way never replaces
# rows an earlier copy already brought back.
# The files the scorer reads come first, so a deadline that runs out costs the logs before the rows or the samples.
# A file already in place was verified when it was moved there, so a recovery after a partial export skips it.
export_replay_files() {
  local name=$1 dir=$2 deadline=$3 pair rc=0
  for pair in "raw-$name.jsonl:raw.jsonl" "raw-$name.jsonl.sender.json:raw.jsonl.sender.json" \
    "raw-$name.jsonl.status.json:raw.jsonl.status.json" "samples-$name.jsonl:samples.jsonl" \
    "sampler-reads-$name.tsv:sampler-reads.tsv" "replay-$name.log:replay.log" "sampler-$name.err:sampler.err"; do
    [[ -e "$dir/${pair##*:}" ]] && continue
    copy_verified "${pair%%:*}" "$dir/${pair##*:}" "$deadline" || rc=1
  done
  return "$rc"
}

# metrics_whole reads a /metrics page through the collector into out, trying up to three times.
# Each read is one exec through the API server, and before this a single reset of one ended the study.
# A page is kept only from a read that exited 0 with something in it, so a cut-off read never becomes the cell's page;
# the scorer still refuses a page that lacks a series it needs.
metrics_whole() {
  local target=$1 out=$2 attempt
  for attempt in 1 2 3; do
    if metrics_of "$target" >"$out.part" 2>>"$OUT/run.log" && [[ -s "$out.part" ]]; then
      mv -f "$out.part" "$out"
      return 0
    fi
    log "metrics of $target, attempt $attempt failed"
    rm -f "$out.part"
    ((attempt < 3)) && sleep 2
  done
  return 1
}

# copy_verified copies one file off the collector to dest, trying up to three times by the shared deadline, and keeps
# a copy only when its sha256 is the one the collector computes for its own file.
# On 2026-12-12 one API-server stream reset during a copy stopped a registered study; a reset is retried, and since a
# dropped stream can also end in a short file with a zero exit, the checksum, not kubectl's status, decides.
# A copy that never matches is removed, so a partial file is never kept and an earlier whole one is never replaced.
# Each attempt is also capped at COPY_ATTEMPT_MAX seconds, because a stalled stream would otherwise hold the whole
# deadline and leave its retries none; a whole raw file copies in seconds, so the cap cuts off only a stall.
copy_verified() {
  local src=$1 dest=$2 deadline=$3 attempt left cap want got
  for attempt in 1 2 3; do
    left=$((deadline - $(date +%s)))
    ((left > 0)) || return 1
    cap=$((left < ${COPY_ATTEMPT_MAX:-90} ? left : ${COPY_ATTEMPT_MAX:-90}))
    # kubectl itself, not the k wrapper, because timeout runs a program and k is a shell function.
    if timeout -k 5 "$cap" kubectl --context "$CONTEXT" --request-timeout=30s -n "$COLLECTOR_NS" \
      cp "collector:/study/$src" "$dest.part" >>"$OUT/run.log" 2>&1; then
      left=$((deadline - $(date +%s)))
      ((left > 0)) || { rm -f "$dest.part"; return 1; }
      cap=$((left < ${COPY_ATTEMPT_MAX:-90} ? left : ${COPY_ATTEMPT_MAX:-90}))
      want="$(timeout -k 5 "$cap" kubectl --context "$CONTEXT" --request-timeout=30s -n "$COLLECTOR_NS" \
        exec collector -- sha256sum "/study/$src" 2>>"$OUT/run.log" | cut -d' ' -f1)"
      got="$(sha256sum <"$dest.part" | cut -d' ' -f1)"
      if [[ -n "$want" && "$want" == "$got" ]]; then
        mv -f "$dest.part" "$dest"
        return 0
      fi
      log "copy of $src, attempt $attempt: sha256 ${got:0:12} against the collector's ${want:-unreadable}"
    else
      log "copy of $src, attempt $attempt: kubectl cp failed"
    fi
    rm -f "$dest.part"
    ((attempt < 3)) && sleep 2
  done
  return 1
}

# fail_cell records the cell as failed and ends the study.
# Once its replay has started, the rows it measured are copied off first: the session's teardown deletes the
# collector, and a failure after the replay would otherwise leave no evidence of what was measured.
# The copy runs by the caller's deadline or RECOVERY_EXPORT_SECONDS from now, whichever is later, because the failure
# may be the normal export itself running out the cell's deadline, which would leave the recovery no time at all.
# RECOVERY_EXPORT_SECONDS is the 120 s collector_budget keeps back from every cell for this export.
# A recovery that still cannot copy every file marks EXPORT-INCOMPLETE, so release_collector salvages the collector's
# files before deleting it.
# The optional sixth argument is the cell's name on the collector, when a repetition gives it one of its own.
fail_cell() {
  local name=$1 dir=$2 replay_started=$3 deadline=$4 why=$5 on_collector=${6:-$1} recovery
  meta "{\"cell\":\"$name\",\"outcome\":\"failed: $why\"}"
  if [[ "$replay_started" == 1 ]]; then
    recovery=$(($(date +%s) + ${RECOVERY_EXPORT_SECONDS:-120}))
    ((deadline > recovery)) && recovery=$deadline
    if ! export_replay_files "$on_collector" "$dir" "$recovery"; then
      log "cell $name: not every replay file could be copied off the collector after the failure"
      echo "$on_collector" >>"$OUT/EXPORT-INCOMPLETE" || true
    fi
  fi
  { engine_pods_json; k -n "$SERVE_NS" get events --sort-by=.lastTimestamp; } >"$dir/failure-state.txt" 2>&1 || true
  failure_diagnostics "$dir"
  stop "cell $name: $why"
}

# failure_diagnostics keeps what the session's teardown would otherwise delete with the cluster: every namespace's
# events, the nodes with their capacity type, zone and instance, and the engine Pods' logs.
# On 2026-12-07 852-Off's engine Pod was on another GPU node than the earlier cells', and the cluster-wide events and
# node details that might say why were not kept.
# The runner makes no AWS calls of its own, so each node's providerID is what names its instance here.
# Every capture may fail on its own, and under set -e a failure would exit before stop records why the cell ended.
failure_diagnostics() {
  local dir=$1 pod
  k get events -A --sort-by=.lastTimestamp >"$dir/events-all.txt" 2>&1 || true
  k get nodes -o wide -L eks.amazonaws.com/capacityType -L karpenter.sh/capacity-type -L topology.kubernetes.io/zone \
    -L node.kubernetes.io/instance-type -L eks.amazonaws.com/nodegroup >"$dir/nodes.txt" 2>&1 || true
  k get nodes -o custom-columns=NAME:.metadata.name,PROVIDER:.spec.providerID,CREATED:.metadata.creationTimestamp \
    >>"$dir/nodes.txt" 2>&1 || true
  : >"$dir/engine-logs.txt" || true
  # Every engine Pod the label still lists, because the one that failed to come up need not be the only one.
  for pod in $(k -n "$SERVE_NS" get pod -l "app.kubernetes.io/instance=$SERVE_INFD" -o name 2>>"$dir/engine-logs.txt" || true); do
    { echo "=== $pod"; k -n "$SERVE_NS" logs "$pod" --all-containers --tail=300; } >>"$dir/engine-logs.txt" 2>&1 || true
    { echo "=== $pod --previous"; k -n "$SERVE_NS" logs "$pod" --all-containers --previous --tail=300; } >>"$dir/engine-logs.txt" 2>&1 || true
  done
}

# engine_node_moved succeeds when the engine Pod is scheduled on a node other than the one the study started on.
# A replaced GPU node is a card the frozen identity does not name, so the cell would be void after its replay anyway.
# On 2026-12-07 session 2's card was replaced while cell 852-Off waited for its engine, and the wait ran out 702 s later
# on new nodes still pulling the engine image, with a stop that named the wait and not the node.
# An unscheduled Pod ("-") and an unknown study node are not a move, because neither shows a different card.
engine_node_moved() {
  local study_node=$1 node=$2
  [[ -n "$study_node" && -n "$node" && "$node" != "-" && "$node" != "$study_node" ]]
}

# same_identity succeeds when two identity records freeze the same Argo revisions, node and Pods.
# It compares everything score.py compares, so the runner stops at the change that would void every later cell,
# instead of buying their engine starts first.
same_identity() {
  python3 -c '
import json, sys
a, b = (json.load(open(p)) for p in sys.argv[1:3])
sys.exit(0 if a == b else 1)
' "$1" "$2"
}

# release_collector deletes the collector Pod and waits up to 90 s for it to be gone, and never fails.
# It holds a whole CPU of the node, and on 2026-12-12 it kept running after the study stopped, into the phases that
# shared that node; run.sh calls it on every exit, after any failed cell has copied its files off.
release_collector() {
  kubectl --context "$CONTEXT" --request-timeout=30s -n "$COLLECTOR_NS" delete pod collector --ignore-not-found \
    --wait=false >>"$OUT/run.log" 2>&1 || true
  timeout 100 kubectl --context "$CONTEXT" --request-timeout=30s -n "$COLLECTOR_NS" wait --for=delete pod/collector \
    --timeout=90s >>"$OUT/run.log" 2>&1 || true
}

# warmup_served reads a warm-up's event stream on stdin and succeeds when the engine reports exactly $1 completion tokens
# and the stream ends with one [DONE]; otherwise it prints why and fails.
# It counts the engine's usage chunk, not content events, because the study's served definition does: a stream that
# falls behind sends two tokens in one event, and a whole answer then shows fewer events than tokens.
warmup_served() {
  python3 -c '
import json, sys
want, tokens, done = int(sys.argv[1]), None, 0
for line in sys.stdin:
    line = line.strip()
    if line == "data: [DONE]":
        done += 1
    elif line.startswith("data: "):
        try:
            usage = json.loads(line[6:]).get("usage")
        except ValueError:
            continue
        if usage and "completion_tokens" in usage:
            tokens = usage["completion_tokens"]
if tokens != want or done != 1:
    print(f"completion tokens {tokens}, want {want}; [DONE] lines {done}")
    sys.exit(1)
' "$1"
}

# salvage_collector streams the collector's study directory as one tar to collector-salvage.tar, and keeps it only when
# every file the collector's own sha256 manifest lists comes out of the tar with that checksum.
# A stream cut between two tar members lists cleanly and exits 0, so neither tar nor kubectl can say the tar is whole.
salvage_collector() {
  local end attempt left check
  end=$(($(date +%s) + ${SALVAGE_SECONDS:-180}))
  check="$(mktemp -d "$OUT/.salvage-check.XXXXXX")" || return 1
  for attempt in 1 2; do
    left=$((end - $(date +%s)))
    ((left > 0)) || break
    ((attempt == 1 && left > 1)) && left=$((left / 2))
    rm -rf "${check:?}"/* 2>/dev/null || true
    # The manifest read takes what the budget has left after the stream, so the salvage never outlasts SALVAGE_SECONDS.
    if timeout -k 5 "$left" kubectl --context "$CONTEXT" --request-timeout=30s -n "$COLLECTOR_NS" \
      exec collector -- tar cf - -C /study . >"$OUT/collector-salvage.tar.part" 2>>"$OUT/run.log" &&
      left=$((end - $(date +%s))) && ((left > 0)) && timeout -k 5 "$((left < 30 ? left : 30))" kubectl --context "$CONTEXT" --request-timeout=30s -n "$COLLECTOR_NS" \
        exec collector -- sh -c 'cd /study && for f in *; do [ -f "$f" ] && sha256sum "$f"; done' \
        >"$check/MANIFEST" 2>>"$OUT/run.log" && [[ -s "$check/MANIFEST" ]] &&
      tar xf "$OUT/collector-salvage.tar.part" -C "$check" 2>>"$OUT/run.log" &&
      (cd "$check" && sha256sum -c --quiet MANIFEST) >>"$OUT/run.log" 2>&1; then
      rm -rf "$check"
      mv -f "$OUT/collector-salvage.tar.part" "$OUT/collector-salvage.tar"
      log "salvaged the collector's files to collector-salvage.tar for $(tr '\n' ' ' <"$OUT/EXPORT-INCOMPLETE")"
      return 0
    fi
    log "salvage of the collector's files, attempt $attempt failed or did not match the collector's manifest"
  done
  rm -rf "$check" "$OUT/collector-salvage.tar.part"
  return 1
}

# finish_study runs on every exit of run.sh once the collector exists: it releases the collector, and when the run ended
# before its own scoring, scores each repetition's completed cells, so a verdict those cells already support is written
# instead of a bare stop (the 2026-12-13 cold review, P2-4).
# The stop reason stays in STOPPED and is repeated beside each verdict, so an apparatus failure and the verdict of the
# cells before it are both on record and neither stands in for the other.
# An exit no stop recorded, set -e on a failed read for one, is named in STOPPED, since otherwise nothing says why.
# A run that reached its own scoring has verdicts.txt, and is not scored a second time.
finish_study() {
  local rc=$1 rep rd scorer why src
  release_collector
  if [[ "$rc" != 0 && ! -s "$OUT/STOPPED" ]]; then
    printf 'the runner exited %s without a recorded stop; see run.log\n' "$rc" >"$OUT/STOPPED"
  fi
  [[ -e "$OUT/verdicts.txt" || ! -s "$OUT/STOPPED" ]] && return 0
  why="$(head -1 "$OUT/STOPPED")"
  scorer="$(holdcap_scorer "$STUDY_ID")"
  : >"$OUT/verdicts.txt"
  for ((rep = 1; rep <= REPEATS; rep++)); do
    rd="$(repetition_dir "$OUT" "$rep" "$REPEATS")"
    # A repetition with no cell record measured nothing, and a verdict of all-missing cells would say nothing more.
    src="$(find "$rd/cells" -mindepth 2 -maxdepth 2 -name cell.json 2>/dev/null | head -1)"
    [[ -n "$src" ]] || continue
    timeout 600 python3 "$HERE/$scorer" "$rd" >"$rd/verdict.txt" 2>"$rd/score.err" || true
    printf 'repetition %s: %s (scored after a stop: %s)\n' "$rep" "$(head -1 "$rd/verdict.txt")" "$why" >>"$OUT/verdicts.txt"
  done
  cat "$OUT/verdicts.txt" >>"$OUT/run.log" 2>/dev/null || true
}

# collector_budget prints the seconds a call may take: what the current cell has left, or outside a cell what the study
# has before its teardown reserve, less 120 s kept for the failure export, and never under 5.
# kubectl's --request-timeout does not end an exec stream, so without this a stalled exec held a cell past its end.
collector_budget() {
  local end left
  if [[ -n "${CELL_END:-}" ]]; then end=$CELL_END; else end=$((STUDY_DEADLINE - ${TEARDOWN_RESERVE:-2400})); fi
  left=$((end - $(date +%s) - 120))
  ((left < 5)) && left=5
  echo "$left"
}

# bounded runs its arguments for at most collector_budget seconds, and returns 124 when it had to stop them.
bounded() {
  timeout -k 5 "$(collector_budget)" "$@"
}

# release_collector deletes the collector Pod and waits up to 90 s for it to be gone, and never fails.
# It holds a whole CPU of the node, and on 2026-12-12 it kept running after the study stopped, into the phases that
# shared that node; run.sh calls it on every exit, after any failed cell has copied its files off.
# It also removes the sampler's Roles and account, so a stopped study leaves no grant behind, and says so if it cannot.
# When a failed cell's files could not all be copied off (EXPORT-INCOMPLETE), the collector's whole study directory is
# first streamed to collector-salvage.tar on the operator's disk, because deleting the Pod deletes its emptyDir and with
# it the only copy of what was measured.
# The salvage has a budget of its own, SALVAGE_SECONDS, in attempts of at most half of it, so one stall cannot take it.
release_collector() {
  local ns left="" pod_left=""
  if [[ -s "$OUT/EXPORT-INCOMPLETE" ]]; then
    salvage_collector || left+=" a salvage of the collector's files (see run.log);"
  fi
  kubectl --context "$CONTEXT" --request-timeout=30s -n "$COLLECTOR_NS" delete pod collector --ignore-not-found \
    --wait=false >>"$OUT/run.log" 2>&1 || pod_left=1
  timeout 100 kubectl --context "$CONTEXT" --request-timeout=30s -n "$COLLECTOR_NS" wait --for=delete pod/collector \
    --timeout=90s >>"$OUT/run.log" 2>&1 || pod_left=1
  # A failed delete or wait can leave the whole-CPU Pod behind, so report it beside leaked grants.
  [[ -n "$pod_left" ]] && left+=" collector Pod in $COLLECTOR_NS;"
  # The sampler's grants live in the serving and gateway namespaces, which the study never deletes, and its account in
  # the study's own namespace, which the study leaves in place too.
  # Deleting the account as well means a binding left behind names no one, so no later Pod in that namespace can use it.
  # A failed deletion is said where the operator sees it, not only in run.log, since it leaves a read grant behind.
  for ns in "$SERVE_NS" "$GW_NS"; do
    kubectl --context "$CONTEXT" --request-timeout=30s -n "$ns" delete rolebinding,role holdcap-sampler \
      --ignore-not-found >>"$OUT/run.log" 2>&1 || left+=" Role and RoleBinding holdcap-sampler in $ns;"
  done
  kubectl --context "$CONTEXT" --request-timeout=30s -n "$COLLECTOR_NS" delete serviceaccount holdcap-sampler \
    --ignore-not-found >>"$OUT/run.log" 2>&1 || left+=" ServiceAccount holdcap-sampler in $COLLECTOR_NS;"
  if [[ -n "$left" ]]; then
    echo "WARNING: the study could not delete:$left delete them by hand" | tee -a "$OUT/run.log" "$OUT/RELEASE-INCOMPLETE" >&2
  fi
}
