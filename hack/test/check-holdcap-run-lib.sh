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
if [[ "$rc" != 0 ]] && grep -q "already holds cells" "$work/reuse.out" &&
  [[ "$(cat "$work/ex/holdcap-study/study-id.txt")" == earlier-study ]]; then
  ok "run.sh refuses a used output directory and leaves it as it was"
else
  bad "run.sh did not refuse a used output directory untouched (exit $rc): $(tail -3 "$work/reuse.out")"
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
  if [[ "\$1" == cp ]]; then exec cp "$work/collector/\${2#collector:/study/}" "\$3"; fi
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
fail_cell 851-Off "$CELL_DIR" 1 "the replay exited '1'"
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
fail_cell 852-HoldCap "$CELL_DIR" 0 "no fresh engine"
if [[ ! -e "$CELL_DIR/raw.jsonl" ]] && grep -q '"outcome":"failed: no fresh engine"' "$CELL_DIR/cell.json"; then
  ok "a cell that fails before its replay records the failure and copies nothing"
else
  bad "a cell that failed before its replay was not recorded as such"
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
