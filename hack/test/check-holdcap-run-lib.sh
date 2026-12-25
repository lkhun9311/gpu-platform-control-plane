#!/usr/bin/env bash
#
# Checks the hold-cap study runner's evidence guards without a cluster (#783).
#
#   bash hack/test/check-holdcap-run-lib.sh
#
# kubectl is a stub that copies from a directory standing in for the collector, so a test can leave a file out and
# see what the runner keeps.
set -uo pipefail
cd "$(dirname "$0")/../.." || exit 1

fails=0
ok() { echo "ok: $*"; }
bad() { echo "FAIL: $*"; fails=$((fails + 1)); }
work=$(mktemp -d)
trap '[[ -n "${KEEP_WORK:-}" ]] || rm -rf "$work"' EXIT

# The runner itself refuses an output directory an earlier attempt used, before it writes anything there.
# The stub kubectl on PATH fails every call, so nothing reaches a cluster even if the guard is gone.
mkdir -p "$work/bin" "$work/ex/holdcap-study/cells/851-Off"
printf '#!/bin/sh\nexit 1\n' >"$work/bin/kubectl"
chmod +x "$work/bin/kubectl"
echo earlier >"$work/ex/holdcap-study/cells/851-Off/cell.json"
echo earlier-study >"$work/ex/holdcap-study/study-id.txt"
PATH="$work/bin:$PATH" CONTEXT=no-such-context EXDIR="$work/ex" STUDY_DEADLINE=0 \
  timeout 120 bash hack/eks-serve/holdcap-study/run.sh >"$work/reuse.out" 2>&1
rc=$?
if [[ "$rc" != 0 ]] && grep -q "already holds" "$work/reuse.out" &&
  [[ "$(cat "$work/ex/holdcap-study/study-id.txt")" == earlier-study ]]; then
  ok "run.sh refuses a used output directory and leaves it as it was"
else
  bad "run.sh did not refuse a used output directory untouched (exit $rc): $(tail -3 "$work/reuse.out")"
fi
# The repeat's layout puts its cells under repeat-<k>, so it must still see the earlier run's cells beside them.
PATH="$work/bin:$PATH" CONTEXT=no-such-context EXDIR="$work/ex" STUDY_DEADLINE=0 STUDY_ID=holdcap-product-repeat-2026-12-06 \
  timeout 120 bash hack/eks-serve/holdcap-study/run.sh >"$work/reuse-repeat.out" 2>&1
rc=$?
if [[ "$rc" != 0 ]] && grep -q "already holds" "$work/reuse-repeat.out" &&
  [[ "$(cat "$work/ex/holdcap-study/study-id.txt")" == earlier-study && ! -e "$work/ex/holdcap-study/repeat-1" ]]; then
  ok "the repeat refuses a directory an earlier single run used, and leaves it as it was"
else
  bad "the repeat wrote into an earlier run's directory (exit $rc): $(tail -3 "$work/reuse-repeat.out")"
fi

# shellcheck source=hack/eks-serve/holdcap-study/lib.sh
source hack/eks-serve/holdcap-study/lib.sh
OUT="$work/out"
COLLECTOR_NS=holdcap-study
COLLECTOR_RUN=run0
SERVE_NS=serve-a
GW_NS=gpu-platform-control-plane-system
SERVE_INFD=qwen25-3b-holdcap
mkdir -p "$OUT" "$work/collector"
# Only cp is answered: "cp collector:/study/<file> <dest>" copies from the stand-in collector; anything else fails.
# The one exception lists a single engine Pod by name, so the failure diagnostics have a Pod whose logs they ask for.
# Every call is recorded, so a test can see which captures were attempted even though they all fail.
# It is a program on PATH, not a function, because the runner bounds each copy with timeout.
cat >"$work/bin/kubectl" <<STUB
#!/usr/bin/env bash
echo "\$*" >>"$work/kubectl-calls"
if [[ "\$*" == *" get pod "*"-o name"* ]]; then echo pod/engine-1; exit 0; fi
# The collector's own checksum of a file, which the copy is verified against.
if [[ "\$*" == *" exec collector -- sha256sum /study/"* ]]; then
  all="\$*"
  f="\${all##*/study/}"
  [[ -e "$work/collector/\$f" ]] || exit 1
  echo "\$(sha256sum <"$work/collector/\$f" | cut -d' ' -f1)  /study/\$f"
  exit 0
fi
# The salvage streams the collector's whole study directory as one tar through exec; STUB_SALVAGE_FAIL refuses it.
if [[ "\$*" == *" exec collector -- tar cf - -C /study ."* ]]; then
  [[ -z "\${STUB_SALVAGE_FAIL:-}" ]] || exit 1
  # STUB_SALVAGE_SHORT leaves the last file out and still exits 0, as a stream dropped between members does.
  if [[ -n "\${STUB_SALVAGE_SHORT:-}" ]]; then
    exec tar cf - -C "$work/collector" \$(cd "$work/collector" && ls | sort | head -n -1)
  fi
  exec tar cf - -C "$work/collector" .
fi
# The collector's manifest of its study directory, which the salvage is checked against.
if [[ "\$*" == *" exec collector -- sh -c "* ]]; then
  sleep "\${STUB_MANIFEST_SLEEP:-0}"
  cd "$work/collector" && for f in *; do [ -f "\$f" ] && sha256sum "\$f"; done
  exit 0
fi
while ((\$#)); do
  if [[ "\$1" == cp ]]; then
    src="\${2#collector:/study/}"
    echo "\$src" >>"$work/cp-calls"
    sleep "\${STUB_SLEEP:-0}"
    # STUB_STALL_ONCE stalls the first copy of a file for 30 s, as a stream that stops moving does, and lets the next through.
    if [[ "\$src" == "\${STUB_STALL_ONCE:-}" && ! -e "$work/stalled-\$src" ]]; then
      : >"$work/stalled-\$src"; sleep 30
    fi
    # STUB_BREAK names a file whose copy is cut off part way: it writes a fragment and fails, as a dropped stream does.
    if [[ "\$src" == "\${STUB_BREAK:-}" ]]; then echo fragment >"\$3"; exit 1; fi
    # STUB_RESET_ONCE cuts the first copy of a file off as a dropped stream does, and lets the next one through.
    # The marker is written by the shell itself, not by touch, so a process that fails to start cannot reset twice.
    if [[ "\$src" == "\${STUB_RESET_ONCE:-}" && ! -e "$work/reset-\$src" ]]; then
      : >"$work/reset-\$src"; echo fragment >"\$3"; exit 1
    fi
    # STUB_TRUNCATE writes a fragment and reports success, a partial copy no exit status reveals.
    if [[ "\$src" == "\${STUB_TRUNCATE:-}" ]]; then echo fragment >"\$3"; exit 0; fi
    exec cp "$work/collector/\$src" "\$3"
  fi
  shift
done
exit 1
STUB
PATH="$work/bin:$PATH"
# A touch that always fails, put first on PATH for the reset-once cases.
# On 2026-12-12 one run counted three metrics reads for one reset, and a stub whose reset marker was never written
# gives exactly that, with the failure hidden in run.log; a stub must keep its state without a process that can fail.
mkdir -p "$work/failbin"
printf '#!/bin/sh\necho "touch: refused by the check" >&2\nexit 126\n' >"$work/failbin/touch"
chmod +x "$work/failbin/touch"
CONTEXT=stub
k() { kubectl --context "$CONTEXT" "$@"; }
log() { echo "$*" >>"$OUT/run.log"; }
stop() { echo "$*" >"$OUT/STOPPED"; }
meta() { echo "$1" >"$CELL_DIR/cell.json"; }
engine_pods_json() { echo '{}'; }

# A replay that wrote its rows and then failed: the rows are copied off before the cell is recorded as failed.
CELL_DIR="$OUT/cells/851-Off"
mkdir -p "$CELL_DIR"
echo '{"index":0}' >"$work/collector/raw-851-Off.jsonl"
echo '{}' >"$work/collector/raw-851-Off.jsonl.sender.json"
echo 'replay log' >"$work/collector/replay-851-Off.log"
fail_cell 851-Off "$CELL_DIR" 1 "$(($(date +%s) + 60))" "the replay exited '1'"
if [[ -s "$CELL_DIR/raw.jsonl" && -s "$CELL_DIR/raw.jsonl.sender.json" && -s "$CELL_DIR/replay.log" ]] &&
  grep -q '"outcome":"failed' "$CELL_DIR/cell.json" && grep -q "851-Off" "$OUT/STOPPED"; then
  ok "a cell that fails after its replay keeps the rows, the sender record and the replay log"
else
  bad "a cell that failed after its replay lost its evidence: $(ls "$CELL_DIR")"
fi
if grep -q "not every replay file" "$OUT/run.log"; then
  ok "the missing status file is logged, and the copies after it still ran"
else
  bad "a missing file was not logged"
fi

# A cell that fails before its replay has nothing on the collector to copy, and none is attempted.
CELL_DIR="$OUT/cells/852-HoldCap"
mkdir -p "$CELL_DIR"
fail_cell 852-HoldCap "$CELL_DIR" 0 "$(($(date +%s) + 60))" "no fresh engine"
if [[ ! -e "$CELL_DIR/raw.jsonl" ]] && grep -q '"outcome":"failed: no fresh engine"' "$CELL_DIR/cell.json"; then
  ok "a cell that fails before its replay records the failure and copies nothing"
else
  bad "a cell that failed before its replay was not recorded as such"
fi

# A retry after a copy that already succeeded never replaces the good file with a broken one.
CELL_DIR="$OUT/cells/853-HoldCap"
mkdir -p "$CELL_DIR"
for f in raw-853-HoldCap.jsonl raw-853-HoldCap.jsonl.sender.json replay-853-HoldCap.log; do echo whole >"$work/collector/$f"; done
export_replay_files 853-HoldCap "$CELL_DIR" "$(($(date +%s) + 60))"
STUB_BREAK=raw-853-HoldCap.jsonl fail_cell 853-HoldCap "$CELL_DIR" 1 "$(($(date +%s) + 60))" "copy the replay files off the collector"
if [[ "$(cat "$CELL_DIR/raw.jsonl")" == whole ]] && ! ls "$CELL_DIR" | grep -q part; then
  ok "a copy cut off on the retry leaves the rows already copied whole"
else
  bad "a copy cut off on the retry replaced the rows with $(cat "$CELL_DIR/raw.jsonl")"
fi

# 2026-12-12's capacity session lost its study to one API-server stream reset during a copy; a transient reset is
# retried, every copy is accepted only when its checksum is the collector's own, and a partial copy is never kept.
CELL_DIR="$OUT/cells/853-DedicatedPremium"
mkdir -p "$CELL_DIR"
for f in raw-853-DedicatedPremium.jsonl raw-853-DedicatedPremium.jsonl.sender.json raw-853-DedicatedPremium.jsonl.status.json \
  replay-853-DedicatedPremium.log samples-853-DedicatedPremium.jsonl sampler-reads-853-DedicatedPremium.tsv \
  sampler-853-DedicatedPremium.err; do
  printf 'whole %s\n' "$f" >"$work/collector/$f"
done
: >"$work/cp-calls"
PATH="$work/failbin:$PATH" STUB_RESET_ONCE=raw-853-DedicatedPremium.jsonl export_replay_files 853-DedicatedPremium "$CELL_DIR" "$(($(date +%s) + 60))"
rc=$?
if [[ "$rc" == 0 && "$(cat "$CELL_DIR/raw.jsonl")" == "whole raw-853-DedicatedPremium.jsonl" ]] &&
  [[ "$(grep -c '^raw-853-DedicatedPremium.jsonl$' "$work/cp-calls")" == 2 ]] && ! ls "$CELL_DIR" | grep -q part; then
  ok "a copy cut off once by a stream reset is retried and kept whole"
else
  bad "a transient reset was not survived (exit $rc, $(grep -c '^raw-853-DedicatedPremium.jsonl$' "$work/cp-calls") copies): $(cat "$CELL_DIR/raw.jsonl" 2>/dev/null)"
fi
rm -f "$CELL_DIR/raw.jsonl"
: >"$work/cp-calls"
STUB_TRUNCATE=raw-853-DedicatedPremium.jsonl export_replay_files 853-DedicatedPremium "$CELL_DIR" "$(($(date +%s) + 60))"
rc=$?
if [[ "$rc" != 0 && ! -e "$CELL_DIR/raw.jsonl" ]] && ! ls "$CELL_DIR" | grep -q part &&
  [[ "$(grep -c '^raw-853-DedicatedPremium.jsonl$' "$work/cp-calls")" == 3 ]]; then
  ok "a copy whose checksum is not the collector's is refused after three attempts and never kept"
else
  bad "a truncated copy was accepted or not retried (exit $rc, $(grep -c '^raw-853-DedicatedPremium.jsonl$' "$work/cp-calls") copies): $(ls "$CELL_DIR")"
fi

# A whole copy that cannot be moved to its place is not an export, or the runner would delete the collector over a missing file.
rm -f "$CELL_DIR/raw.jsonl"
(mv() { return 1; }; export_replay_files 853-DedicatedPremium "$CELL_DIR" "$(($(date +%s) + 60))" || exit 1)
rc=$?
if [[ "$rc" != 0 && ! -e "$CELL_DIR/raw.jsonl" ]] && ! ls "$CELL_DIR" | grep -q part && grep -q 'could not be moved' "$OUT/run.log"; then
  ok "a copy that could not be renamed into place is reported as failed"
else
  bad "a failed rename was reported with exit $rc: $(ls "$CELL_DIR")"
fi

# Every copy shares the one deadline it is given, so stalled copies cannot run past the cell's end one timeout each.
CELL_DIR="$OUT/cells/851-HoldCap"
mkdir -p "$CELL_DIR"
: >"$work/cp-calls"
t0=$SECONDS
STUB_SLEEP=30 export_replay_files 851-HoldCap "$CELL_DIR" "$(($(date +%s) + 2))"
rc=$?
if ((rc != 0 && SECONDS - t0 < 10)); then
  ok "four stalled copies with 2s left end within 10s, reported as failed"
else
  bad "four stalled copies took $((SECONDS - t0))s against a 2s deadline (exit $rc)"
fi
: >"$work/cp-calls"
export_replay_files 851-HoldCap "$CELL_DIR" "$(($(date +%s) - 1))"
rc=$?
if ((rc != 0)) && [[ ! -s "$work/cp-calls" ]]; then
  ok "no copy starts once the deadline has passed"
else
  bad "a copy started after the deadline (exit $rc, $(wc -l <"$work/cp-calls") call(s))"
fi

# The 2026-12-13 cold review (P1-3): one stalled copy could take the whole deadline, leaving its retries no time.
# Each attempt is capped, so a stall is cut off and retried while the deadline still has room.
CELL_DIR="$OUT/cells/854-Off"
mkdir -p "$CELL_DIR"
for f in raw-854-Off.jsonl raw-854-Off.jsonl.sender.json raw-854-Off.jsonl.status.json samples-854-Off.jsonl; do
  echo "{\"f\":\"$f\"}" >"$work/collector/$f"
done
: >"$work/cp-calls"
t0=$SECONDS
COPY_ATTEMPT_MAX=2 STUB_STALL_ONCE=raw-854-Off.jsonl copy_verified raw-854-Off.jsonl "$CELL_DIR/raw.jsonl" "$(($(date +%s) + 40))"
rc=$?
if ((rc == 0 && SECONDS - t0 < 15)) && cmp -s "$CELL_DIR/raw.jsonl" "$work/collector/raw-854-Off.jsonl" &&
  (($(grep -c '^raw-854-Off.jsonl$' "$work/cp-calls") == 2)); then
  ok "a stalled copy is cut off at its attempt cap and retried within the deadline"
else
  bad "a stalled copy was not retried within its cap (exit $rc, $((SECONDS - t0))s, $(grep -c '^raw-854-Off.jsonl$' "$work/cp-calls") copies)"
fi

# The files the scorer reads go first, so a deadline that runs out costs the logs before it costs the rows or samples.
order="$(sed -n '/^export_replay_files() {$/,/^}$/p' hack/eks-serve/holdcap-study/lib.sh | tr -s ' \\\n' ' ')"
if [[ "$order" =~ raw-\$name\.jsonl:raw\.jsonl.*sender\.json.*status\.json.*samples-\$name\.jsonl.*sampler-reads.*replay-\$name\.log ]]; then
  ok "the export copies the rows, sender, status and samples before the logs"
else
  bad "the export does not put the scoring files first: $order"
fi

# A failed cell's recovery has a budget of its own: the normal export may have used the whole cell deadline already.
rm -f "$CELL_DIR"/raw.jsonl "$OUT/EXPORT-INCOMPLETE"
RECOVERY_EXPORT_SECONDS=20 fail_cell 854-Off "$CELL_DIR" 1 "$(($(date +%s) - 1))" "copy the replay files off the collector"
if [[ -s "$CELL_DIR/raw.jsonl" && -s "$CELL_DIR/samples.jsonl" && -s "$CELL_DIR/raw.jsonl.status.json" ]]; then
  ok "a failed cell's recovery export runs on its own budget after the cell deadline has passed"
else
  bad "the recovery export had no time once the cell deadline had passed: $(ls "$CELL_DIR")"
fi

# When even the recovery cannot copy the files, the collector's whole study directory is salvaged in one stream before
# the collector and its emptyDir are deleted, and the salvage is kept on the operator's disk.
CELL_DIR="$OUT/cells/855-Off"
mkdir -p "$CELL_DIR"
echo '{"index":3}' >"$work/collector/raw-855-Off.jsonl"
rm -f "$OUT/EXPORT-INCOMPLETE" "$OUT/collector-salvage.tar"
t0=$SECONDS
STUB_SLEEP=30 COPY_ATTEMPT_MAX=1 RECOVERY_EXPORT_SECONDS=3 fail_cell 855-Off "$CELL_DIR" 1 "$(($(date +%s) - 1))" "the replay exited '1'"
if ((SECONDS - t0 < 15)) && grep -q '855-Off' "$OUT/EXPORT-INCOMPLETE" 2>/dev/null; then
  ok "a recovery export that cannot finish is bounded and marks the evidence as left on the collector"
else
  bad "the failed recovery took $((SECONDS - t0))s or left no EXPORT-INCOMPLETE mark"
fi
: >"$work/kubectl-calls"
(SALVAGE_SECONDS=20 release_collector)
salvage_line=$(grep -n 'exec collector -- tar cf - -C /study .' "$work/kubectl-calls" | head -1 | cut -d: -f1)
delete_line=$(grep -n 'delete pod -l holdcap-run=run0' "$work/kubectl-calls" | head -1 | cut -d: -f1)
if tar tf "$OUT/collector-salvage.tar" 2>/dev/null | grep -q 'raw-855-Off.jsonl' &&
  [[ -n "$salvage_line" && -n "$delete_line" ]] && ((salvage_line < delete_line)); then
  ok "release salvages the collector's files to collector-salvage.tar before deleting it"
else
  bad "no salvage before the collector was deleted: $(cat "$work/kubectl-calls")"
fi
# A stream cut between two tar members lists cleanly and exits 0, so only the collector's own manifest shows it short
# (the review of 676a6ed0).
rm -f "$OUT/collector-salvage.tar" "$OUT/RELEASE-INCOMPLETE"
(STUB_SALVAGE_SHORT=1 SALVAGE_SECONDS=6 release_collector)
if [[ ! -e "$OUT/collector-salvage.tar" ]] && grep -q 'salvage' "$OUT/RELEASE-INCOMPLETE" 2>/dev/null; then
  ok "a salvage missing a file is refused against the collector's manifest, not kept as whole"
else
  bad "a salvage missing its last file was kept as whole"
fi
# The manifest read is bounded by the salvage's own budget too, so a slow one cannot hold the teardown past it
# (the review of 2d0261a6).
rm -f "$OUT/collector-salvage.tar" "$OUT/RELEASE-INCOMPLETE"
t0=$SECONDS
(STUB_MANIFEST_SLEEP=8 SALVAGE_SECONDS=2 release_collector)
if ((SECONDS - t0 < 6)) && [[ ! -e "$OUT/collector-salvage.tar" ]]; then
  ok "a slow manifest read ends with the salvage budget"
else
  bad "the salvage ran $((SECONDS - t0))s against a 2s budget"
fi
rm -f "$OUT/collector-salvage.tar" "$OUT/RELEASE-INCOMPLETE"
(STUB_SALVAGE_FAIL=1 SALVAGE_SECONDS=5 release_collector)
if [[ ! -e "$OUT/collector-salvage.tar" && ! -e "$OUT/collector-salvage.tar.part" ]] &&
  grep -q 'salvage' "$OUT/RELEASE-INCOMPLETE" 2>/dev/null; then
  ok "a failed salvage keeps no partial tar and is said in RELEASE-INCOMPLETE"
else
  bad "a failed salvage left a partial tar or was not reported"
fi
rm -f "$OUT/EXPORT-INCOMPLETE" "$OUT/RELEASE-INCOMPLETE"

# The repeat runs three repetitions, each a run directory of its own that score.py reads as it reads run 3's.
# Every earlier study keeps one repetition laid out as before, so its runner and its archives read as they did.
if [[ "$(holdcap_repeats holdcap-product-repeat-2026-12-06)" == 3 &&
  "$(holdcap_repeats holdcap-product-transfer-bound-off-2026-10-21)" == 1 &&
  "$(holdcap_repeats holdcap-product-split-2026-12-07-r1)" == 1 && "$(holdcap_repeats holdcap-product-split-2026-12-07-r3)" == 1 &&
  "$(holdcap_repeats holdcap-product-split-2026-12-07-r4)" == 1 &&
  "$(repetition_dir /o 2 3)" == /o/repeat-2 && "$(repetition_dir /o 1 1)" == /o &&
  "$(collector_name 851-Off 2 3)" == r2-851-Off && "$(collector_name 851-Off 1 1)" == 851-Off ]]; then
  ok "the repeat lays out three repetitions and every earlier study one, as before"
else
  bad "repetition layout: $(holdcap_repeats holdcap-product-repeat-2026-12-06) $(repetition_dir /o 2 3) $(collector_name 851-Off 2 3)"
fi
# The hold-cap runs get what the runner hard-coded before the GPU-hours-saved study, and that study its registered arms.
if [[ "$(holdcap_arms holdcap-product-split-2026-12-07-r4)" == "Off HoldCap" &&
  "$(holdcap_cell_budget holdcap-product-repeat-2026-12-06)" == 1500 &&
  "$(holdcap_scorer holdcap-product-split-2026-12-07-r4)" == score.py &&
  -z "$(holdcap_max_spot holdcap-product-split-2026-12-07-r4)$(holdcap_max_ttl holdcap-product-split-2026-12-07-r4)" &&
  "$(arm_mode Off) $(arm_mode HoldCap) $(arm_trace Off 2) $(arm_trace HoldCap 3)" == "Off HoldCap trace-off-2.jsonl trace-off-3.jsonl" &&
  "$(holdcap_repeats gpu-hours-saved-2026-12-12)" == 1 &&
  "$(holdcap_arms gpu-hours-saved-2026-12-12)" == "Shared DedicatedPremium DedicatedContender" &&
  "$(arm_mode Shared) $(arm_mode DedicatedPremium) $(arm_mode DedicatedContender)" == "HoldCap Off Off" &&
  "$(arm_trace DedicatedPremium 1) $(arm_trace DedicatedContender 2) $(arm_trace Shared 3)" == "trace-premium-1.jsonl trace-contender-2.jsonl trace-off-3.jsonl" &&
  "$(holdcap_cell_budget gpu-hours-saved-2026-12-12) $(holdcap_scorer gpu-hours-saved-2026-12-12)" == "1200 score_saved.py" &&
  "$(holdcap_max_spot gpu-hours-saved-2026-12-12) $(holdcap_max_ttl gpu-hours-saved-2026-12-12)" == "0.68 320" ]] &&
  ! arm_mode Dedicated >/dev/null 2>&1 && [[ -z "$(holdcap_arms no-such-study)" ]]; then
  ok "the hold-cap runs keep their arms and budget, and the saved study gets its registered ones"
else
  bad "study parameters: $(holdcap_arms gpu-hours-saved-2026-12-12) / $(holdcap_cell_budget gpu-hours-saved-2026-12-12) / $(arm_mode DedicatedPremium)"
fi
# The capacity study's seven arms per block, their modes and traces, and the limits its cost section was computed for.
if [[ "$(holdcap_repeats holdcap-capacity-2026-12-12)" == 1 &&
  "$(holdcap_arms holdcap-capacity-2026-12-12 | wc -w)" == 7 &&
  "$(arm_mode SharedOff) $(arm_mode Shared-x150) $(arm_mode SharedOff-x150) $(arm_mode DedicatedContender-x150)" == "Off HoldCap Off Off" &&
  "$(arm_trace Shared-x150 1) $(arm_trace SharedOff-x150 2) $(arm_trace DedicatedContender-x150 3)" == "trace-off-1-x150.jsonl trace-off-2-x150.jsonl trace-contender-3-x150.jsonl" &&
  "$(holdcap_cell_budget holdcap-capacity-2026-12-12) $(holdcap_scorer holdcap-capacity-2026-12-12)" == "1200 score_capacity.py" &&
  "$(holdcap_max_spot holdcap-capacity-2026-12-12) $(holdcap_max_ttl holdcap-capacity-2026-12-12)" == "0.68 560" ]]; then
  ok "the capacity study gets its registered arms, modes, traces and limits"
else
  bad "capacity study parameters: $(holdcap_arms holdcap-capacity-2026-12-12) / $(arm_mode SharedOff) / $(holdcap_max_ttl holdcap-capacity-2026-12-12)"
fi
# The reproduction study's two shared arms per block, their order, scorer and the limits its cost section was computed for.
if [[ "$(holdcap_repeats holdcap-reproduce-2026-12-13)" == 1 &&
  "$(holdcap_arms holdcap-reproduce-2026-12-13)" == "Off HoldCap" &&
  "$(holdcap_registered_order holdcap-reproduce-2026-12-13)" == "Off HoldCap HoldCap Off HoldCap Off " &&
  "$(holdcap_cell_budget holdcap-reproduce-2026-12-13) $(holdcap_scorer holdcap-reproduce-2026-12-13)" == "1200 score_reproduce.py" &&
  "$(holdcap_max_spot holdcap-reproduce-2026-12-13) $(holdcap_max_ttl holdcap-reproduce-2026-12-13)" == "0.68 260" ]]; then
  ok "the reproduction study gets its registered arms, order, scorer and limits"
else
  bad "reproduction study parameters: $(holdcap_arms holdcap-reproduce-2026-12-13) / $(holdcap_max_ttl holdcap-reproduce-2026-12-13)"
fi
if ! holdcap_repeats no-such-study >/dev/null 2>&1; then
  ok "a study the runner does not know has no repetition count"
else
  bad "an unknown study was given a repetition count"
fi

# A repetition's cell keeps its registered name in the evidence, and its own name only on the collector, so two
# repetitions of 851-Off never share a replay file there.
CELL_DIR="$OUT/repeat-2/cells/851-Off"
mkdir -p "$CELL_DIR"
for f in raw-r2-851-Off.jsonl raw-r2-851-Off.jsonl.sender.json replay-r2-851-Off.log; do echo r2 >"$work/collector/$f"; done
fail_cell 851-Off "$CELL_DIR" 1 "$(($(date +%s) + 60))" "the replay exited '1'" r2-851-Off
if [[ "$(cat "$CELL_DIR/raw.jsonl")" == r2 ]] && grep -q '"cell":"851-Off"' "$CELL_DIR/cell.json"; then
  ok "a failed repetition cell is recorded under its registered name with its own collector files"
else
  bad "a failed repetition cell copied $(cat "$CELL_DIR/raw.jsonl" 2>/dev/null) or was recorded as $(cat "$CELL_DIR/cell.json")"
fi

# The runner stops on the identity the scorer compares, Pods included, rather than buying cells the scorer will void.
printf '{"argo": {"a": "1"}, "node": "n", "pods": {"gateway": {"uid": "g", "restarts": 0}}}' >"$work/start.json"
printf '{"argo": {"a": "1"}, "node": "n", "pods": {"gateway": {"uid": "g", "restarts": 1}}}' >"$work/restarted.json"
cp "$work/start.json" "$work/same.json"
if same_identity "$work/start.json" "$work/same.json" && ! same_identity "$work/start.json" "$work/restarted.json"; then
  ok "a gateway restart with the same Argo revision and node is an identity change"
else
  bad "same_identity does not compare the frozen Pods"
fi

# A failed cell keeps the cluster-wide evidence the teardown deletes, and every capture failing under the runner's
# set -e still lets stop record the reason: the stub fails every call but the Pod listing.
CELL_DIR="$OUT/cells/852-Off"
mkdir -p "$CELL_DIR"
rm -f "$OUT/STOPPED"
: >"$work/kubectl-calls"
(
  set -e
  fail_cell 852-Off "$CELL_DIR" 0 "$(($(date +%s) + 60))" "no fresh engine"
)
calls="$(cat "$work/kubectl-calls")"
if grep -q "852-Off: no fresh engine" "$OUT/STOPPED" 2>/dev/null; then
  ok "a failed cell under set -e still records why it stopped when every diagnostic capture fails"
else
  bad "under set -e a failed capture ended fail_cell before stop: $(cat "$OUT/STOPPED" 2>/dev/null || echo 'no STOPPED')"
fi
if [[ "$calls" == *"get events -A"* && "$calls" == *"get nodes -o wide -L eks.amazonaws.com/capacityType"* &&
  "$calls" == *"topology.kubernetes.io/zone"* && "$calls" == *".spec.providerID"* &&
  "$calls" == *"logs pod/engine-1 --all-containers --tail=300"* &&
  "$calls" == *"logs pod/engine-1 --all-containers --previous --tail=300"* &&
  -e "$CELL_DIR/events-all.txt" && -e "$CELL_DIR/nodes.txt" && -e "$CELL_DIR/engine-logs.txt" ]]; then
  ok "a failed cell asks for every namespace's events, the nodes with capacity type, zone and instance, and the engine logs"
else
  bad "a failed cell did not attempt every diagnostic capture: $(tr '\n' ';' <"$work/kubectl-calls")"
fi

# set_arm is taken from run.sh itself, so the checks below run the runner's own wait rather than a copy of it.
# The stubs answer just enough of the InferenceDeployment and the engine Pod for the wait to see a fresh engine or not.
set_arm_src="$(sed -n '/^set_arm() {$/,/^}$/p' hack/eks-serve/holdcap-study/run.sh)"
if [[ -z "$set_arm_src" ]]; then
  bad "set_arm could not be found in run.sh"
fi
# run_set_arm runs set_arm in a subshell with stub answers and prints
# "<rc> <ENGINE_WAIT> <ENGINE_READY_AT> <ENGINE_MOVED>".
# Its arguments are the seconds left before the cell's end, the mode the stub reports, whether the patch succeeds, and
# optionally the node the study started on; the stub's engine Pod is always on node-b.
run_set_arm() {
  (
    left=$1 stub_mode=$2 patch_rc=$3 STUDY_NODE=${4:-}
    STUDY_REHEARSAL="" WAIT_ENGINE=1200 CELL_END=$(($(date +%s) + left)) OUT="$work/out"
    eval "$set_arm_src"
    k() {
      case "$*" in
        *"{.spec.admission.mode}"*) echo Off ;;
        *patch*) return "$patch_rc" ;;
        *EngineInForce*) printf 'True 2' ;;
        *"{.status.admission.mode}"*) printf '%s 2 2' "$stub_mode" ;;
        *) return 1 ;;
      esac
    }
    engine_pods_json() { echo '{}'; }
    live_one() { echo "engine-2 uid-2 10.0.0.2 0 ready node-b"; }
    set_arm HoldCap uid-1
    echo "$? ${ENGINE_WAIT:--} ${ENGINE_READY_AT:--} ${ENGINE_MOVED:--}"
  )
}

# The stop quotes set_arm's wait budget, which on 2026-12-07 was about 700 s while the message said WAIT_ENGINE's 1200 s.
# 803 s before the cell's end leaves at most 3 s after the 800 s the rest of the cell needs, and the mode never arrives.
# The budget is 1 to 3 s, not exactly 3, because the clock may tick between the test's date and set_arm's.
read -r rc waited _ <<<"$(run_set_arm 803 Off 0)"
if [[ "$rc" == 1 && "$waited" =~ ^[1-3]$ ]]; then
  ok "set_arm reports its wait budget of ${waited}s, not WAIT_ENGINE's 1200s"
else
  bad "set_arm with 803s left reported rc $rc and a wait of '$waited'"
fi
read -r rc waited _ <<<"$(run_set_arm 100 Off 0)"
if [[ "$rc" == 1 && "$waited" == 0 ]]; then
  ok "a cell with no time left to wait reports a wait of 0s"
else
  bad "set_arm with 100s left reported rc $rc and a wait of '$waited'"
fi
read -r rc waited _ <<<"$(run_set_arm 1500 Off 1)"
if [[ "$rc" == 1 && "$waited" == - ]]; then
  ok "a patch that fails is not reported as a wait that ran out"
else
  bad "set_arm with a failing patch reported rc $rc and a wait of '$waited'"
fi
# The runner's stop must quote that wait; a grep, because the cell loop is not a function the check can call.
run_sh="$(cat hack/eks-serve/holdcap-study/run.sh)"
if [[ "$run_sh" == *'no fresh engine in mode $mode within its wait budget of ${ENGINE_WAIT}s'* && "$run_sh" != *'within ${WAIT_ENGINE}s'* ]]; then
  ok "the cell's stop quotes the wait budget set_arm applied"
else
  bad "the cell's stop does not quote ENGINE_WAIT, or still quotes WAIT_ENGINE as the wait"
fi

# A replaced GPU node stops the wait at once and names the node, instead of waiting out the budget on a new card.
# On 2026-12-07 session 2's engine was rescheduled onto two new GPU nodes and the stop named only the wait.
read -r rc _ ready_at moved <<<"$(run_set_arm 1500 HoldCap 0 node-a)"
if [[ "$rc" == 1 && "$moved" == node-b && "$ready_at" == - ]]; then
  ok "set_arm stops when the engine Pod is on another node than the study's"
else
  bad "set_arm with the engine on node-b and the study on node-a gave rc $rc, moved '$moved', ready at '$ready_at'"
fi
# The mode never arrives here, as while a replacement Pod pulls its image, and the move must still be seen.
read -r rc _ ready_at moved <<<"$(run_set_arm 825 Off 0 node-a)"
if [[ "$rc" == 1 && "$moved" == node-b ]]; then
  ok "set_arm sees the move before the engine reports its mode"
else
  bad "set_arm with the mode never arriving and the engine on node-b gave rc $rc, moved '$moved'"
fi
read -r rc _ _ moved <<<"$(run_set_arm 1500 HoldCap 0 node-b)"
if [[ "$rc" == 0 && "$moved" == - ]]; then
  ok "an engine on the study's own node is not a move"
else
  bad "set_arm with the engine on the study's node gave rc $rc, moved '$moved'"
fi
if engine_node_moved node-a node-b && ! engine_node_moved node-a node-a && ! engine_node_moved node-a - &&
  ! engine_node_moved "" node-b; then
  ok "engine_node_moved counts only a scheduled Pod on a known, different node"
else
  bad "engine_node_moved misjudged a scheduled, unscheduled or unknown node"
fi
if [[ "$run_sh" == *'the GPU node changed: the study'"'"'s engine ran on $STUDY_NODE and the new engine Pod is on $ENGINE_MOVED'* &&
  "$run_sh" == *'STUDY_NODE="$E_NODE"'* ]]; then
  ok "the runner's stop names the study's node and the one the engine moved to"
else
  bad "the runner does not set STUDY_NODE from the starting identity or does not name the node change in its stop"
fi

# Each cell logs how long its engine took to be seen ready, from the cell's start, in one run.log line.
t0=$(date +%s)
read -r rc _ ready_at _ <<<"$(run_set_arm 1500 HoldCap 0)"
if [[ "$rc" == 0 && "$ready_at" =~ ^[0-9]+$ ]] && ((ready_at >= t0 && ready_at <= $(date +%s))); then
  ok "set_arm records when it saw the fresh engine ready"
else
  bad "set_arm with a ready engine reported rc $rc and a ready time of '$ready_at'"
fi
ready_line="$(grep -m1 'after the cell start' hack/eks-serve/holdcap-study/run.sh)"
: >"$OUT/run.log"
(
  CELL_BUDGET=1500 CELL_END=$((ready_at - 200 + 1500)) ENGINE_READY_AT=$ready_at name=852-Off E_POD=engine-2 E_NODE=node-b
  eval "$ready_line"
)
if [[ "$(grep -c . "$OUT/run.log")" == 1 ]] && grep -q "852-Off.*engine-2.*node-b.* 200s after the cell start" "$OUT/run.log"; then
  ok "the cell logs its engine's readiness as 200 s after a cell start 200 s before it"
else
  bad "the readiness line logged: $(cat "$OUT/run.log")"
fi

# The warm-up is judged by the engine's own token count, as the study's served definition is, because a stream that falls
# behind sends two tokens in one event and a whole answer then shows fewer content frames than tokens.
stream() { # $1 content events, $2 completion tokens in the usage chunk ("" for none), $3 DONE lines
  local i
  for ((i = 0; i < $1; i++)); do printf 'data: {"choices":[{"delta":{"content":"a"}}]}\n\n'; done
  [[ -n "$2" ]] && printf 'data: {"choices":[],"usage":{"prompt_tokens":9,"completion_tokens":%s}}\n\n' "$2"
  for ((i = 0; i < $3; i++)); do printf 'data: [DONE]\n\n'; done
}
if out="$(stream 63 64 1 | warmup_served 64)"; then
  ok "a warm-up whose 64 tokens arrived in 63 events is complete"
else
  bad "a merged-frame warm-up was refused: $out"
fi
for c in "64 63 1:one token short" "64 - 1:no usage chunk" "64 64 0:no DONE" "64 64 2:two DONE lines"; do
  read -r ev tok dn <<<"${c%%:*}"
  [[ "$tok" == - ]] && tok=""
  if out="$(stream "$ev" "$tok" "$dn" | warmup_served 64)"; then
    bad "a warm-up with ${c#*:} was accepted"
  else
    ok "a warm-up with ${c#*:} is refused: $out"
  fi
done

# Every collector call is bounded by what its phase has left, so a stalled exec cannot carry a cell past its end.
start=$(date +%s)
CELL_END=$((start + 125)) bounded sleep 30
rc=$?
if [[ "$rc" == 124 ]] && (($(date +%s) - start <= 8)); then
  ok "a stalled collector call ends 120 s before its cell's end, here after 5 s"
else
  bad "a stalled collector call returned $rc after $(($(date +%s) - start)) s"
fi
got="$(CELL_END="" STUDY_DEADLINE=$(($(date +%s) + 1000)) TEARDOWN_RESERVE=600 collector_budget)"
if ((got >= 278 && got <= 280)); then
  ok "outside a cell the bound is the study deadline less its teardown reserve and 120 s: $got s"
else
  bad "outside a cell the bound was $got s, not 280"
fi
if grep -q '^in_collector() { bounded kubectl' hack/eks-serve/holdcap-study/run.sh; then
  ok "run.sh bounds every collector exec"
else
  bad "run.sh's in_collector is not bounded"
fi

# The collector asks for a whole CPU, and on 2026-12-12 it kept running after the study stopped, into the phases that
# shared the node; the runner removes it on every exit and waits until it is gone.
: >"$work/kubectl-calls"
(COLLECTOR_RUN=mine release_collector)
if grep -q -- "-n holdcap-study delete pod -l holdcap-run=mine" "$work/kubectl-calls" &&
  grep -q -- "-n holdcap-study wait --for=delete pod -l holdcap-run=mine" "$work/kubectl-calls" && ! grep -q "pod.collector" "$work/kubectl-calls"; then
  ok "release_collector deletes only the Pod that carries this run's label and waits for it to be gone"
else
  bad "release_collector did not delete and wait: $(cat "$work/kubectl-calls")"
fi
# The label is on the Pod it creates, and the Pod is created and not applied, so one of another run is never taken over.
pod="$(sed -n '/^cat <<EOF | k .* "collector Pod/,/^EOF$/p' hack/eks-serve/holdcap-study/run.sh)"
if [[ "$pod" == 'cat <<EOF | k create -f -'* && "$pod" == *'labels: {holdcap-run: "$COLLECTOR_RUN"}'* ]]; then
  ok "the collector is created under this run's label and never applied over another's"
else
  bad "the collector Pod is made by: $(head -n 9 <<<"$pod")"
fi
if grep -q "^trap 'finish_study \$?' EXIT$" hack/eks-serve/holdcap-study/run.sh; then
  ok "run.sh finishes the study, releasing the collector, on every exit, a stop included"
else
  bad "run.sh does not finish the study on exit"
fi

# The 2026-12-13 cold review (P2-4): a stop ended the run before any scoring, so a registered verdict the completed cells
# already supported was left as a bare stop; every exit after the study began now scores what it has.
fh="$work/finish"
mkdir -p "$fh/here" "$fh/out/cells/851-HoldCap"
cat >"$fh/here/score_reproduce.py" <<'PY'
import os, sys
print("verdict: not reproduced")
print("cells seen: " + " ".join(sorted(os.listdir(os.path.join(sys.argv[1], "cells")))))
PY
echo '{"outcome":"complete"}' >"$fh/out/cells/851-HoldCap/cell.json"
finish_case() { # $1 exit status, $2 stop reason or ""; prints nothing, leaves $fh/out as the exit left it
  rm -f "$fh/out/STOPPED" "$fh/out/verdicts.txt" "$fh/out/verdict.txt"
  [[ -z "$2" ]] || echo "$2" >"$fh/out/STOPPED"
  (OUT="$fh/out"; HERE="$fh/here"; STUDY_ID="$REPRODUCE_STUDY_ID"; REPEATS=1; release_collector() { :; }
   finish_study "$1")
}
finish_case 1 "cell 852-Off: the replay exited '1'"
if grep -q '^verdict: not reproduced$' "$fh/out/verdict.txt" 2>/dev/null &&
  grep -q "repetition 1: verdict: not reproduced (scored after a stop: cell 852-Off: the replay exited '1')" "$fh/out/verdicts.txt" &&
  grep -q "cell 852-Off: the replay exited '1'" "$fh/out/STOPPED"; then
  ok "a stopped study scores its completed cells and keeps the stop reason beside the verdict"
else
  bad "a stop left no verdict: $(cat "$fh/out/verdicts.txt" "$fh/out/verdict.txt" 2>&1)"
fi
finish_case 1 ""
if grep -q 'exited 1 without a recorded stop' "$fh/out/STOPPED" 2>/dev/null && grep -q '^verdict: ' "$fh/out/verdict.txt"; then
  ok "an exit no stop recorded is named as such and still scored"
else
  bad "an unrecorded exit was not named: $(cat "$fh/out/STOPPED" 2>&1)"
fi
finish_case 0 ""
echo 'repetition 1: verdict: reproduced' >"$fh/out/verdicts.txt"
(OUT="$fh/out"; HERE="$fh/here"; STUDY_ID="$REPRODUCE_STUDY_ID"; REPEATS=1; release_collector() { :; }; finish_study 0)
if [[ "$(cat "$fh/out/verdicts.txt")" == 'repetition 1: verdict: reproduced' && ! -e "$fh/out/STOPPED" ]]; then
  ok "a study that finished and scored itself is not scored again"
else
  bad "a finished study was rescored or marked stopped: $(cat "$fh/out/verdicts.txt")"
fi

# The sampler's reads are checked from the collector before the replay is started, so a grant or route it lacks stops
# the cell before the replay is bought rather than voiding it after (the 2026-12-13 cold review, P2-5).
check_line=$(grep -n 'benchharness holdcap-sample --check' hack/eks-serve/holdcap-study/run.sh | head -1 | cut -d: -f1)
launch_line=$(grep -n 'nohup ./benchharness replay --manifest' hack/eks-serve/holdcap-study/run.sh | head -1 | cut -d: -f1)
if [[ -n "$check_line" && -n "$launch_line" ]] && ((check_line < launch_line)) &&
  grep -q 'cell_failed "the sampler cannot make its reads' hack/eks-serve/holdcap-study/run.sh; then
  ok "run.sh checks the sampler's reads before it starts the replay, and fails the cell when they cannot be made"
else
  bad "run.sh starts the replay without checking the sampler can read"
fi

# The sampler's fault flag is the rehearsal's alone: run.sh sets it only behind STUDY_REHEARSAL=1, so a registered run
# cannot inject failures into its own samples from a stray environment variable.
fault_src="$(sed -n '/^SAMPLER_FAULT=""$/,/^fi$/p' hack/eks-serve/holdcap-study/run.sh)"
for env in "STUDY_REHEARSAL=1 STUDY_INJECT_SAMPLER_EVERY=3" "STUDY_INJECT_SAMPLER_EVERY=3" "STUDY_REHEARSAL=1 STUDY_INJECT_SAMPLER_EVERY=x"; do
  got="$(env -i $env bash -c "$fault_src"'; echo "[$SAMPLER_FAULT]"')"
  case "$env" in
  "STUDY_REHEARSAL=1 STUDY_INJECT_SAMPLER_EVERY=3") want="[--fail-every 3]" ;;
  *) want="[]" ;;
  esac
  if [[ -n "$fault_src" && "$got" == "$want" ]]; then
    ok "with $env the sampler's fault flag is $want"
  else
    bad "with $env the sampler's fault flag is $got, want $want"
  fi
done
if (($(grep -c -- '--fail-every' hack/eks-serve/holdcap-study/run.sh) == 1)); then
  ok "run.sh names the fault flag in one place only"
else
  bad "run.sh names --fail-every outside its rehearsal guard"
fi

# The reads inside a cell that may fail transiently are guarded, so set -e cannot end the run before stop says why.
if grep -q 'modes="$(backend_modes "$GW_IP")" || modes=""' hack/eks-serve/holdcap-study/run.sh &&
  grep -q 'E_IMAGE="$(engine_image)" || cell_failed "read the engine image"' hack/eks-serve/holdcap-study/run.sh; then
  ok "the gateway-mode and engine-image reads in a cell are guarded against set -e"
else
  bad "a transient read in a cell can still end the run under set -e without a stop"
fi

# Another study's Pod must stop this run before the exit trap is set, or the stop would remove the sampler's grants under it.
look_line=$(grep -n 'get pod collector --ignore-not-found -o name' hack/eks-serve/holdcap-study/run.sh | head -1 | cut -d: -f1)
stop_line=$(grep -n '^\[\[ -z "$found" \]\] || stop' hack/eks-serve/holdcap-study/run.sh | head -1 | cut -d: -f1)
trap_line=$(grep -n "^trap 'finish_study" hack/eks-serve/holdcap-study/run.sh | head -1 | cut -d: -f1)
if [[ -n "$look_line" && -n "$stop_line" && -n "$trap_line" ]] && ((look_line < stop_line && stop_line < trap_line)); then
  ok "run.sh stops on a collector that is already there before its exit trap is set"
else
  bad "run.sh can release another study's grants: look $look_line, stop $stop_line, trap $trap_line"
fi

# The sampler's grants live in the serving and gateway namespaces, which the study does not delete, so release removes them.
if grep -q -- "-n serve-a delete rolebinding,role -l holdcap-run=mine" "$work/kubectl-calls" &&
  grep -q -- "-n gpu-platform-control-plane-system delete rolebinding,role -l holdcap-run=mine" "$work/kubectl-calls"; then
  ok "release_collector removes the sampler's Roles in both namespaces"
else
  bad "release_collector left the sampler's Roles: $(grep rolebinding "$work/kubectl-calls")"
fi

# Every object of the grant carries this run's label and is created, not applied, so the removal above reaches no other run's.
grant="$(sed -n '/^cat <<EOF | k .* "sampler account/,/^EOF$/p' hack/eks-serve/holdcap-study/run.sh)"
if [[ "$grant" == 'cat <<EOF | k create -f -'* ]] && (($(grep -c '^kind:' <<<"$grant") == 5)) &&
  (($(grep -cF '  labels: {holdcap-run: "$COLLECTOR_RUN"}' <<<"$grant") == 5)); then
  ok "the sampler's account and Roles are created under this run's label"
else
  bad "the sampler's grant is not all this run's: $(grep -E '^(cat|kind|  labels)' <<<"$grant")"
fi

# The account goes too, so a binding left behind names no one; the stub fails every delete, which must be said aloud.
if grep -q -- "-n holdcap-study delete serviceaccount -l holdcap-run=mine" "$work/kubectl-calls"; then
  ok "release_collector deletes the sampler's account"
else
  bad "release_collector leaves the sampler's account"
fi
if grep -q "collector Pod in holdcap-study;" "$OUT/RELEASE-INCOMPLETE" 2>/dev/null &&
  grep -q "Role and RoleBinding holdcap-sampler in serve-a;" "$OUT/RELEASE-INCOMPLETE" &&
  grep -q "ServiceAccount holdcap-sampler in holdcap-study;" "$OUT/RELEASE-INCOMPLETE"; then
  ok "a release that cannot delete the Pod or grants writes RELEASE-INCOMPLETE naming each"
else
  bad "failed deletions were not reported: $(cat "$OUT/RELEASE-INCOMPLETE" 2>/dev/null)"
fi

# The in-cluster sampler's files travel with the rows, through the same verified copy.
CELL_DIR="$OUT/cells/852-Off"
mkdir -p "$CELL_DIR"
for f in raw-852-Off.jsonl raw-852-Off.jsonl.sender.json raw-852-Off.jsonl.status.json replay-852-Off.log \
  samples-852-Off.jsonl sampler-reads-852-Off.tsv sampler-852-Off.err; do
  printf 'whole %s\n' "$f" >"$work/collector/$f"
done
STUB_RESET_ONCE=samples-852-Off.jsonl export_replay_files 852-Off "$CELL_DIR" "$(($(date +%s) + 60))"
rc=$?
if [[ "$rc" == 0 && "$(cat "$CELL_DIR/samples.jsonl")" == "whole samples-852-Off.jsonl" &&
  "$(cat "$CELL_DIR/sampler-reads.tsv")" == "whole sampler-reads-852-Off.tsv" ]]; then
  ok "the sampler's samples and read timings are copied off with the rows, a reset retried"
else
  bad "the sampler's files were not copied (exit $rc): $(ls "$CELL_DIR")"
fi

# Each before and after metrics page is one exec through the API server; a reset is retried and never kept half read.
# metrics_whole calls metrics_of in this shell, so the reset is kept in a variable, which no failed process can lose.
metrics_of() {
  echo "$1" >>"$work/metrics-calls"
  if [[ -z "$metrics_reset" ]]; then
    metrics_reset=1
    echo 'partial'
    return 1
  fi
  echo 'vllm:num_requests_running 0'
}
: >"$work/metrics-calls"
metrics_reset=""
if PATH="$work/failbin:$PATH" metrics_whole 192.0.2.1:8000 "$work/engine.prom" && [[ "$(cat "$work/engine.prom")" == "vllm:num_requests_running 0" ]] &&
  [[ "$(wc -l <"$work/metrics-calls")" == 2 && ! -e "$work/engine.prom.part" ]]; then
  ok "a metrics read cut off once is retried and the whole page kept"
else
  bad "metrics_whole did not survive one reset: $(cat "$work/engine.prom" 2>/dev/null), $(wc -l <"$work/metrics-calls") calls"
fi
metrics_of() {
  echo "$1" >>"$work/metrics-calls"
  return 1
}
: >"$work/metrics-calls"
rm -f "$work/gw.prom"
if ! metrics_whole 192.0.2.2:8081 "$work/gw.prom" && [[ ! -e "$work/gw.prom" && ! -e "$work/gw.prom.part" ]] &&
  [[ "$(wc -l <"$work/metrics-calls")" == 3 ]]; then
  ok "a metrics read that never succeeds fails after three attempts and leaves no page"
else
  bad "metrics_whole kept a page or did not try three times: $(wc -l <"$work/metrics-calls") calls"
fi
if ! grep -qE '^\s+metrics_of "\$(E|GW)_IP:[0-9]+" >"\$D/metrics-' hack/eks-serve/holdcap-study/run.sh &&
  [[ "$(grep -cE '^\s+metrics_whole "\$(E|GW)_IP:[0-9]+" "\$D/metrics-(engine|gateway)-(before|after)\.prom"' hack/eks-serve/holdcap-study/run.sh)" == 4 ]]; then
  ok "all four before and after metrics pages are read with metrics_whole"
else
  bad "run.sh still reads a cell's metrics page with a single exec"
fi

if ((fails)); then
  echo "$fails check(s) failed"
  exit 1
fi
echo "all checks passed"
