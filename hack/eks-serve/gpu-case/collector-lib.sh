# shellcheck shell=bash
# collector-lib.sh: the GPU case's bounded calls and its export of a stopped study's collector.
# It is sourced by run.sh and by export-left.sh, which defines the same k(), CALL_END, K_CAP, OUT and log().
# within SECS ARGS... runs k ARGS with its cap lowered to SECS, so k's own timeout ends the kubectl after SECS.
# A second timeout around k would kill only the shell, and leave the kubectl running and holding its output open.
within() {
  local secs=$1
  shift
  ((secs < K_CAP)) || secs=$K_CAP
  K_CAP=$secs k "$@"
}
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
  local start end sig
  start=$(date +%s)
  end=$((start + 95))
  ((end > $2)) && end=$2
  while b="$(bound "$end" 15)"; do
    if [[ "$(within "$b" -n "$1" exec collector -- sh -c "$probe" 2>>"$OUT/run.log")" == stopped ]]; then
      return 0
    fi
    b="$(bound "$end" 15)" || return 1
    # TERM first lets the replay end its rows cleanly; KILL after 45 s ends one that ignores TERM.
    sig=TERM
    (($(date +%s) - start >= 45)) && sig=KILL
    within "$b" -n "$1" exec collector -- pkill "-$sig" -f '[b]enchharness replay' >>"$OUT/run.log" 2>&1 || true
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
# It returns 4 without copying when there is no collector, which the caller tells apart from an export.
# A replay that could not be confirmed stopped still has its rows copied, since the session destroys the cluster and
# the collector with it, but the export is marked PARTIAL and the call returns 2, so no cell built on it is complete.
# A later export that confirms the replay stopped copies every file again, since the earlier copies may end mid-write
# and miss rows written after them, and only then removes PARTIAL.
# It returns 3 when END came first, and 1 when a call failed.
# The stop ends COPY_RESERVE_S before END, so a replay that will not stop still leaves the listing and the live rows' copy
# their time: a stop that spent the whole window would end the session's last export with nothing copied.
COPY_RESERVE_S=80
export_collector() {
  local n files f b partial="" refresh=""
  b="$(bound "$4" 30)" || return 3
  n="$(within "$b" -n "$1" get pod collector --ignore-not-found -o name 2>>"$OUT/run.log")" || return 1
  [[ -n "$n" ]] || return 4
  if stop_replay "$1" "$(($4 - COPY_RESERVE_S))"; then
    [[ -e "$2/PARTIAL" ]] && refresh=1
  else
    partial=1
    # Rows appended since an earlier partial export exist only in the collector, so every partial export copies again.
    refresh=1
    # Without the marker the copies below would read as whole, so a marker that cannot be written is a failed export.
    mkdir -p "$2" && echo "partial: the replay could not be confirmed stopped, so these rows may end mid-write and miss any written after" \
      >"$2/PARTIAL" || return 1
  fi
  # The listing keeps to 20 s, so the reserve still holds one full copy, the live rows', after it.
  b="$(bound "$4" 20)" || return 3
  # shellcheck disable=SC2016
  files="$(within "$b" -n "$1" exec collector -- sh -c \
    'cd /study && for f in live-raw-*.jsonl raw-*.jsonl* replay-*.log replay-*.rc; do [ -e "$f" ] && echo "$f"; done; true' \
    2>>"$OUT/run.log")" || return 1
  mkdir -p "$2" || return 1
  for f in $files; do
    saved "$3" "$f" && continue
    # A file exported after a confirmed stop is whole, since each copy lands under a temporary name and is renamed only
    # once complete, so such an export copies only what the earlier one could not.
    [[ -z "$refresh" && -s "$2/$f" ]] && continue
    b="$(bound "$4" 60)" || return 3
    within "$b" -n "$1" cp "collector:/study/$f" "$2/.$f.part" >>"$OUT/run.log" 2>&1 || { rm -f "$2/.$f.part"; return 1; }
    # The rows only grow, so a copy shorter than the one held lost rows on the way, and the held copy is kept.
    if [[ -s "$2/$f" ]] && (($(wc -c <"$2/.$f.part") < $(wc -c <"$2/$f"))); then
      echo "export: the copy of $f is shorter than the one already held, so the held copy is kept" >>"$OUT/run.log"
      rm -f "$2/.$f.part"
      return 1
    fi
    # A copy that is not renamed is not exported, and the caller deletes the collector only after a whole export.
    mv "$2/.$f.part" "$2/$f" || { rm -f "$2/.$f.part"; return 1; }
  done
  [[ -z "$partial" ]] || return 2
  # Every file was copied after the replay was confirmed stopped, so the export is whole.
  [[ -z "$refresh" ]] || rm -f "$2/PARTIAL"
}
