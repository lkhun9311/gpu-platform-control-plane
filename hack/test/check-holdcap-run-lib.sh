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
trap 'rm -rf "$work"' EXIT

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
SERVE_NS=serve-a
mkdir -p "$OUT" "$work/collector"
# Only cp is answered: "cp collector:/study/<file> <dest>" copies from the stand-in collector; anything else fails.
# It is a program on PATH, not a function, because the runner bounds each copy with timeout.
cat >"$work/bin/kubectl" <<STUB
#!/usr/bin/env bash
while ((\$#)); do
  if [[ "\$1" == cp ]]; then
    src="\${2#collector:/study/}"
    echo "\$src" >>"$work/cp-calls"
    sleep "\${STUB_SLEEP:-0}"
    # STUB_BREAK names a file whose copy is cut off part way: it writes a fragment and fails, as a dropped stream does.
    if [[ "\$src" == "\${STUB_BREAK:-}" ]]; then echo fragment >"\$3"; exit 1; fi
    exec cp "$work/collector/\$src" "\$3"
  fi
  shift
done
exit 1
STUB
PATH="$work/bin:$PATH"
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

# The repeat runs three repetitions, each a run directory of its own that score.py reads as it reads run 3's.
# Every earlier study keeps one repetition laid out as before, so its runner and its archives read as they did.
if [[ "$(holdcap_repeats holdcap-product-repeat-2026-12-06)" == 3 &&
  "$(holdcap_repeats holdcap-product-transfer-bound-off-2026-10-21)" == 1 &&
  "$(holdcap_repeats holdcap-product-split-2026-12-07-r1)" == 1 && "$(holdcap_repeats holdcap-product-split-2026-12-07-r3)" == 1 &&
  "$(repetition_dir /o 2 3)" == /o/repeat-2 && "$(repetition_dir /o 1 1)" == /o &&
  "$(collector_name 851-Off 2 3)" == r2-851-Off && "$(collector_name 851-Off 1 1)" == 851-Off ]]; then
  ok "the repeat lays out three repetitions and every earlier study one, as before"
else
  bad "repetition layout: $(holdcap_repeats holdcap-product-repeat-2026-12-06) $(repetition_dir /o 2 3) $(collector_name 851-Off 2 3)"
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

if ((fails)); then
  echo "$fails check(s) failed"
  exit 1
fi
echo "all checks passed"
