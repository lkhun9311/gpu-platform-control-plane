# shellcheck shell=bash
# Functions run.sh sources, kept apart so hack/test/check-holdcap-run-lib.sh can run them against a stub kubectl.
#
# The caller defines k (kubectl bound to the context), log, stop, meta and engine_pods_json, and sets CONTEXT, OUT,
# COLLECTOR_NS and SERVE_NS.

# refuse_used_output fails when the study's cells directory already holds anything.
# The cells are written under fixed names, so a second attempt into the same directory would overwrite the first in
# place and leave six directories that mix the two.
refuse_used_output() {
  local cells=$1
  if [[ -n "$(ls -A "$cells" 2>/dev/null)" ]]; then
    printf 'refusing %s: it already holds cells from an earlier attempt, and every attempt is kept\n' "$cells" >&2
    return 1
  fi
}

# export_replay_files copies a cell's replay outputs off the collector into its directory, by an epoch deadline.
# It tries every file even after one fails, so a cell that fails still keeps whatever the collector holds.
# Every copy is bounded by what is left of the one deadline, because kubectl cp streams through exec, the request
# timeout does not end a stalled stream, and a fresh timeout per file would let four stalls run past the cell's end.
# A file is copied beside its destination and moved in only when whole, so a retry cut off part way never replaces
# rows an earlier copy already brought back.
export_replay_files() {
  local name=$1 dir=$2 deadline=$3 pair dest left rc=0
  for pair in "raw-$name.jsonl:raw.jsonl" "raw-$name.jsonl.sender.json:raw.jsonl.sender.json" \
    "raw-$name.jsonl.status.json:raw.jsonl.status.json" "replay-$name.log:replay.log"; do
    dest="$dir/${pair##*:}"
    left=$((deadline - $(date +%s)))
    if ((left <= 0)); then
      rc=1
      continue
    fi
    # kubectl itself, not the k wrapper, because timeout runs a program and k is a shell function.
    if timeout "$left" kubectl --context "$CONTEXT" --request-timeout=30s -n "$COLLECTOR_NS" \
      cp "collector:/study/${pair%%:*}" "$dest.part" >>"$OUT/run.log" 2>&1; then
      mv -f "$dest.part" "$dest"
    else
      rm -f "$dest.part"
      rc=1
    fi
  done
  return "$rc"
}

# fail_cell records the cell as failed and ends the study.
# Once its replay has started, the rows it measured are copied off first, by the deadline the caller gives: the
# session's teardown deletes the collector, and a failure after the replay would otherwise leave no evidence of what
# was measured.
fail_cell() {
  local name=$1 dir=$2 replay_started=$3 deadline=$4 why=$5
  meta "{\"cell\":\"$name\",\"outcome\":\"failed: $why\"}"
  if [[ "$replay_started" == 1 ]]; then
    export_replay_files "$name" "$dir" "$deadline" ||
      log "cell $name: not every replay file could be copied off the collector after the failure"
  fi
  { engine_pods_json; k -n "$SERVE_NS" get events --sort-by=.lastTimestamp; } >"$dir/failure-state.txt" 2>&1 || true
  stop "cell $name: $why"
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
