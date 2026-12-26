#!/usr/bin/env bash
#
# Turns the measurements a session left behind into saved captures, and says what it could not capture.
#
# Run directories are gitignored and get deleted; the numbers in them are the expensive part of this
# repository. This writes a tracked summary of what a run measured into docs/captures/ and draws the device
# series while it is still there to draw.
#
# What it does NOT do, stated here because the header claimed otherwise until 2026-09-30: it does not copy
# measurement rows. A device series and a card listing are inlined into numbers.md, so those survive. The
# .jsonl records are inventoried -- name, digest, row count -- and their bytes stay in the run directory and
# die with it. So a capture is a record of what existed, not a thing a fresh clone can recompute a p99 from.
# The distinction matters because it was the sharpest finding of an external audit of this repository.
#
# The logic lives here rather than in .claude/hooks/ because .claude/ is gitignored: a capture step that
# nobody can review or test is exactly the kind of automation this repository does not trust. The hook is a
# caller; this is the thing it calls.
#
# It is deliberately picky about what counts. A run directory with no device series, no records and no card
# listing is a session that failed before it measured anything, and manufacturing a capture for it would put
# a picture of nothing next to pictures of something.
#
# Wiring, written down here because the hook that calls this lives in .claude/ and .claude/ is gitignored --
# so on a fresh clone the automation is absent and only this comment says it ever existed. In
# .claude/settings.local.json:
#
#   "Stop": [{"hooks": [{"type": "command",
#             "command": "bash <repo>/.claude/hooks/capture-evidence.sh"}]}]
#
# The wrapper must not end in `2>/dev/null` or `|| true`. A hook that discards its stderr cannot be told
# apart from a hook that never ran.
set -uo pipefail

REPO="${REPO:-$(git rev-parse --show-toplevel 2>/dev/null || pwd)}"
cd "$REPO" || { echo "capture-evidence: cannot enter $REPO" >&2; exit 1; }

EVIDENCE="${EVIDENCE:-docs/captures}"
PLOT="${PLOT:-hack/plot-device-observation.py}"
CHECK_ONLY=0
[ "${1:-}" = "--check" ] && CHECK_ONLY=1

captured=0
skipped=0
problems=0

note() { printf 'capture-evidence: %s\n' "$*"; }
warn() { printf 'capture-evidence: %s\n' "$*" >&2; problems=$((problems + 1)); }

# The globs that name a run. Each is a directory a runner created and .gitignore hides.
shopt -s nullglob
RUNS=(hack/qlgpu-*/ hack/m5b-run-*/ hack/pop-*/ hack/microtest-*/ hack/m5c-run-*/)
shopt -u nullglob

if [ "${#RUNS[@]}" -eq 0 ]; then
  note "no run directories; nothing to capture"
  exit 0
fi

for run in "${RUNS[@]}"; do
  id=$(basename "$run")
  dest="$EVIDENCE/$id"

  # What makes a run worth capturing. Both are things only a real measurement produces.
  series=""
  for cand in "$run/device-util.tsv.gz" "$run/device-util.tsv"; do
    [ -s "$cand" ] && series="$cand" && break
  done
  # .jsonl as well as .json, which is not a detail.
  #
  # The first version of this glob matched only *.json and silently skipped every M5-b run in the tree --
  # the price-of-protection and scheduler measurements, which are the most expensive numbers here. They are
  # written as raw-*.jsonl and trace-*.jsonl. A capture step that quietly omits the best evidence is worse
  # than no capture step, because the directory it produces looks complete.
  #
  # evidence/ is in the list for the second half of that same lesson. The price-of-protection runner ships
  # its rows home as an archive and unpacks them into a subdirectory, so the 2026-09-07 pilot captured its
  # one-line run.json and none of the four raw files the run was bought for -- and the capture it produced
  # said "1 record(s)" rather than saying anything was missing.
  shopt -s nullglob
  records=("$run"/runs/*.json "$run"/session/*.json "$run"/evidence/*.jsonl "$run"/*.json "$run"/*.jsonl)
  shopt -u nullglob

  # nvidia-smi on real cards is a measurement too, and it is sometimes the only one a session got far enough
  # to make. Keeping it is how a failed session still says what hardware it saw.
  cards=""
  [ -s "$run/preflight-nvidia-smi.csv" ] && cards="$run/preflight-nvidia-smi.csv"

  if [ -z "$series" ] && [ -z "$cards" ] && [ "${#records[@]}" -eq 0 ]; then
    skipped=$((skipped + 1))
    continue
  fi

  # Up to date already, judged by what the sources hold and not by when a file was written.
  #
  # This compared the capture's time with one source file: the series, else the card list, else the first record.
  # A record that changed later was never captured again, and a copy or a restore that moved that one file's
  # time captured an unchanged run again under a new stamp.
  # The digest covers every file the capture reads, so it moves when any of them does and only then.
  src_digest=$(
    for f in "$series" "$cards" "${records[@]}" "$run/commit.txt" "$run/instance-id" "$run/preflight-why.txt"; do
      [ -n "$f" ] && [ -f "$f" ] || continue
      printf '%s %s\n' "$(sha256sum <"$f" 2>/dev/null | cut -d' ' -f1 || echo unreadable)" "${f#"$run"}"
    done | LC_ALL=C sort -u | sha256sum | cut -c1-32
  )
  if [ -f "$dest/numbers.md" ] && grep -qxF "source digest: $src_digest" "$dest/numbers.md"; then
    skipped=$((skipped + 1))
    continue
  fi
  # The run's own time, which a runner writes into the directory's name as UTC.
  stamp=$(sed -nE 's/.*-([0-9]{4})([0-9]{2})([0-9]{2})[-T]([0-9]{2})([0-9]{2})([0-9]{2})Z?$/\1-\2-\3T\4:\5:\6Z/p' <<<"$id")

  if [ "$CHECK_ONLY" = "1" ]; then
    note "WOULD capture $id (series=${series:-none}, cards=${cards:-none}, records=${#records[@]})"
    captured=$((captured + 1))
    continue
  fi

  mkdir -p "$dest" || { warn "cannot create $dest"; continue; }

  # The numbers, first, because they survive a drawing that fails.
  {
    echo "# $id"
    echo
    # Stamped from the EVIDENCE, not from the clock.
    #
    # `date -u` here made every recapture of an unchanged run produce different bytes, so the Stop hook
    # dirtied the working tree on any session that rebuilt a capture -- and the session runner refuses to
    # launch from a dirty tree, which means the automation could block the very thing it exists to record.
    # A capture of evidence that has not changed must not change.
    # A file's modification time is not the evidence either: it moved with every copy, restore and re-download.
    if [ -n "$stamp" ]; then
      echo "captured $stamp from $run (stamped from the run's name, not the clock or a file's time)"
    else
      echo "captured from $run (the run's name carries no time, so none is stated)"
    fi
    echo "source digest: $src_digest"
    [ -s "$run/commit.txt" ] && echo "session commit: $(cat "$run/commit.txt")"
    [ -s "$run/instance-id" ] && echo "instance: $(cat "$run/instance-id")"
    echo
    if [ -s "$run/preflight-nvidia-smi.csv" ]; then
      echo "## cards"; echo; cat "$run/preflight-nvidia-smi.csv"; echo
    fi
    if [ "${#records[@]}" -gt 0 ]; then
      # An inventory, not a copy, and now labelled as one.
      #
      # This block used to print bare basenames under the heading "records", and a test called that "rows
      # are captured". No row is captured here: the .jsonl files stay in the gitignored run directory and
      # are deleted with it, so a fresh clone cannot recompute any figure from what this writes. An audit
      # led with that, and it was right to.
      #
      # The sha256 and line count are what an inventory can honestly carry: they identify the exact bytes a
      # later replay must be given, and they make it checkable whether a file someone still has is the one
      # this run measured. They do not make the capture self-contained.
      echo "## record inventory"; echo
      echo "${#records[@]} record(s). Filenames, digests and row counts only -- **the rows themselves are"
      echo "not copied here**, and the run directory that holds them is gitignored. To recompute a figure,"
      echo "the file matching the digest below has to be supplied."; echo
      echo '| record | sha256 | rows |'
      echo '|---|---|---:|'
      for r in "${records[@]}"; do
        printf '| `%s` | `%s` | %s |\n' \
          "$(basename "$r")" \
          "$(sha256sum "$r" 2>/dev/null | cut -c1-16 || echo unreadable)" \
          "$(wc -l <"$r" 2>/dev/null || echo '?')"
      done
      echo
    fi
    if [ -s "$run/preflight-why.txt" ]; then
      echo "## why a preflight refused"; echo
      head -40 "$run/preflight-why.txt"
      echo
    fi
  } > "$dest/numbers.md"

  if [ -n "$series" ]; then
    # Not silenced. A drawing that fails must say so here rather than leave the previous run's picture in
    # place looking current -- which is the failure mode this whole directory exists to make impossible.
    if python3 "$PLOT" "$series" -o "$dest/device.svg" --png --title "$id" > "$dest/.plot.log" 2>&1; then
      note "captured $id: $(head -1 "$dest/.plot.log")"
      captured=$((captured + 1))
    else
      warn "could not draw the series for $id:"
      sed 's/^/  /' "$dest/.plot.log" >&2
      # A refused drawing is a fact about the run, kept beside the numbers rather than only in a log.
      cp "$dest/.plot.log" "$dest/device-NOT-DRAWN.txt"
      rm -f "$dest/device.svg" "$dest/device.png"
    fi
    rm -f "$dest/.plot.log"
  else
    note "captured $id: numbers only, no device series in this run"
    captured=$((captured + 1))
  fi
done

# The index is rewritten from what is on disk, never appended to, so a capture that was deleted stops being
# listed instead of becoming a line pointing at nothing.
if [ "$CHECK_ONLY" = "0" ] && [ -d "$EVIDENCE" ]; then
  {
    echo "# Captured evidence"
    echo
    echo "Written by \`hack/capture-evidence.sh\`. Each entry is what a session left behind, kept because the"
    echo "run directory it came from is gitignored and does not survive."
    echo
    shopt -s nullglob
    any=0
    for d in "$EVIDENCE"/*/; do
      any=1
      n=$(basename "$d")
      drawn="no device series"
      [ -f "$d/device.svg" ] && drawn="[device.svg]($n/device.svg)"
      [ -f "$d/device-NOT-DRAWN.txt" ] && drawn="**series present but not drawable** — see \`$n/device-NOT-DRAWN.txt\`"
      echo "- \`$n\` — [numbers]($n/numbers.md) · $drawn"
    done
    shopt -u nullglob
    [ "$any" = "0" ] && echo "_Nothing captured yet._"
  } > "$EVIDENCE/INDEX.md"
fi

note "$captured captured, $skipped skipped, $problems problem(s)"
[ "$problems" -eq 0 ]
