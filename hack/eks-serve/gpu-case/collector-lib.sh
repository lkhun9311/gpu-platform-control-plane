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
#
# What it guarantees about each file of DEST, a file the runner saved as part of a complete cell aside:
#   - A file is replaced only by a copy that ended with success, holds at least the bytes the collector's file had when
#     it was listed, and is no shorter than the copy already held, since the rows only grow.
#     Any other copy is discarded and the held copy stays, so an export never leaves fewer rows than it found.
#   - PARTIAL is written before anything is copied when the replay cannot be confirmed stopped, and removed only by an
#     export that confirmed the stop and then copied every file again with success.
#     So a DEST without PARTIAL holds only copies made after the replay ended, and each of them is whole.
#   - While the replay is not confirmed stopped, or PARTIAL is there from an earlier export, every file is copied again,
#     because rows appended since the earlier copy exist only in the collector.
#     After a confirmed stop with no PARTIAL, a file already held is whole and is not copied again.
#   - A copy that fails does not stop the others, so one dropped connection does not cost the files after it.
#   - A file not yet copied when END comes is absent, not partial, since copies land under a temporary name.
# Its status, in order of precedence:
#   4 there is no collector, and nothing was copied, which the caller tells apart from an export;
#   3 END came before every file was copied;
#   1 a call failed or a copy was discarded, so at least one file is older than the collector's or absent;
#   2 every file was copied, but the replay was not confirmed stopped, so PARTIAL stays and no cell built on it is complete;
#   0 every file is whole.
# The stop ends COPY_RESERVE_S before END, so a replay that will not stop still leaves the listing and the live rows' copy
# their time: a stop that spent the whole window would end the session's last export with nothing copied.
# hack/test/check-collector-export.sh runs every combination of stop, earlier copy, copy result and time against this.
COPY_RESERVE_S=80
export_collector() {
  local n files f size b got held partial="" refresh="" failed=""
  b="$(bound "$4" 30)" || return 3
  n="$(within "$b" -n "$1" get pod collector --ignore-not-found -o name 2>>"$OUT/run.log")" || return 1
  [[ -n "$n" ]] || return 4
  if stop_replay "$1" "$(($4 - COPY_RESERVE_S))"; then
    [[ -e "$2/PARTIAL" ]] && refresh=1
  else
    partial=1
    refresh=1
    # Without the marker the copies below would read as whole, so a marker that cannot be written is a failed export.
    mkdir -p "$2" && echo "partial: the replay could not be confirmed stopped, so these rows may end mid-write and miss any written after" \
      >"$2/PARTIAL" || return 1
  fi
  # The listing keeps to 20 s, so the reserve still holds one full copy, the live rows', after it.
  # It gives each file's size, so a copy that ends short but reports success is told apart from a whole one.
  b="$(bound "$4" 20)" || return 3
  # shellcheck disable=SC2016
  files="$(within "$b" -n "$1" exec collector -- sh -c \
    'cd /study && for f in live-raw-*.jsonl raw-*.jsonl* replay-*.log replay-*.rc; do [ -e "$f" ] && echo "$f $(wc -c <"$f")"; done; true' \
    2>>"$OUT/run.log")" || return 1
  mkdir -p "$2" || return 1
  # The list is read on its own descriptor, because a kubectl in the loop would otherwise read the rest of it as input.
  while read -r f size <&3; do
    [[ -n "$f" ]] || continue
    saved "$3" "$f" && continue
    [[ -z "$refresh" && -s "$2/$f" ]] && continue
    b="$(bound "$4" 60)" || return 3
    if [[ ! "$size" =~ ^[0-9]+$ ]]; then
      echo "export: the collector listed $f without a size, so a copy of it could not be checked" >>"$OUT/run.log"
      failed=1
      continue
    fi
    if ! within "$b" -n "$1" cp "collector:/study/$f" "$2/.$f.part" >>"$OUT/run.log" 2>&1; then
      rm -f "$2/.$f.part"
      failed=1
      continue
    fi
    got=$(wc -c <"$2/.$f.part")
    held=0
    [[ -e "$2/$f" ]] && held=$(wc -c <"$2/$f")
    if ((got < size || got < held)); then
      echo "export: the copy of $f holds $got bytes, the collector listed $size and $held are held, so it is discarded" >>"$OUT/run.log"
      rm -f "$2/.$f.part"
      failed=1
      continue
    fi
    # A copy that is not renamed is not exported, and the caller deletes the collector only after a whole export.
    mv "$2/.$f.part" "$2/$f" || { rm -f "$2/.$f.part"; failed=1; }
  done 3<<<"$files"
  [[ -z "$failed" ]] || return 1
  [[ -z "$partial" ]] || return 2
  # Every file was copied after the replay was confirmed stopped, so the export is whole.
  [[ -z "$refresh" ]] || rm -f "$2/PARTIAL"
}
