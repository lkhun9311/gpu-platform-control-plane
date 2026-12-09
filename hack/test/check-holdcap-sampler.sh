#!/usr/bin/env bash
# Drives the HoldCap study's sample tick (hack/eks-serve/holdcap-study/run.sh) without a cluster.
#
# WHY THIS EXISTS
#
# Session 3 of the split HoldCap repeat, 2026-12-08, finished its six cells and was scored inconclusive.
# Block 851's HoldCap cell had one interval of 15.2 s between samples, past the scorer's 15 s line.
# The sampler read four things one after another and then slept 5 s, so an interval was the sum of four reads plus 5 s.
# The prefix study's sampler had the same defect and was fixed on 2026-12-07; this runner was not.
#
# WHAT IT REFUSES
#
#   - a tick whose reads run in sequence, so that its length is their sum rather than the slowest one
#   - a tick that leaves no per-read elapsed time and exit status in sampler-reads.tsv
#   - a tick whose sample line does not have the keys score.py reads
#   - a failed read that is not written as the unreadable value the sequential sampler wrote
#   - a sampler loop that sleeps a flat 5 s after the tick instead of the rest of 5 s from its start
#   - a cell checksum list that leaves out sampler-reads.tsv
#
# WHAT IT DOES NOT ESTABLISH
#
# That kubectl and the gateway behave as these stubs do.
# That concurrent reads stay under the gap line on a real cluster; this only shows the tick waits for its slowest read.
set -uo pipefail

cd "$(dirname "$0")/../.."

failures=0
say() { echo; echo "== $*"; }
ok() { echo "   ok: $*"; }
bad() {
	echo "   FAIL: $*" >&2
	failures=$((failures + 1))
}

SRC=${SRC:-hack/eks-serve/holdcap-study/run.sh}
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT

extract() {
	awk -v fn="$1" '
		$0 ~ "^" fn "\\(\\) \\{" { inside = 1 }
		inside { print }
		inside && /^\}/ { exit }
	' "$SRC"
}

for fn in timed_read modes_read tick_value sample_line sample_tick; do
	extract "$fn" >>"$WORK/fn.sh"
	grep -q "^$fn() {" "$WORK/fn.sh" || bad "$fn was not extracted from $SRC; the harness is testing nothing"
done
for fn in engine_read gateway_read status_read; do
	grep "^$fn() {" "$SRC" >>"$WORK/fn.sh" || bad "$fn was not found in $SRC"
done

# ---------------------------------------------------------------------------------------------------------------------
say "(a) the loop and the checksum list"
grep -qE '^\s+sample_tick "\$t" \|\|$' "$SRC" && ok "the sampler loop calls sample_tick" ||
	bad "the sampler loop does not call sample_tick"
reads=$(extract sample_tick | grep -c '^\s*timed_read ')
backgrounded=$(extract sample_tick | grep -cE '^\s*timed_read .*&$')
[[ $reads == 4 && $backgrounded == 4 ]] && ok "all four of sample_tick's reads run in the background" ||
	bad "sample_tick has $reads reads, $backgrounded of them in the background"
# The sampler loop alone; other loops in the runner may sleep a flat interval.
# [[:space:]] rather than \s, which mawk does not read as whitespace and so would run the extract to the end of the file.
loop="$(awk '/while \[\[ ! -f "\$D\/\.stop-sampling" \]\]; do/ { inside = 1 } inside { print } inside && /^[[:space:]]+done$/ { exit }' "$SRC")"
[[ -n "$loop" ]] || bad "the sampler loop was not found in $SRC"
n=$(wc -l <<<"$loop")
((n < 20)) && ok "the sampler loop alone was extracted ($n lines)" || bad "the loop extract ran to $n lines; it is not the sampler loop alone"
grep -qE '^[[:space:]]+if \(\(rest_ms < 1000\)\); then rest_ms=1000; fi$' <<<"$loop" &&
	ok "at least 1 s is kept between ticks" || bad "the 1 s floor between ticks is gone"
grep -qF 'sleep "$((rest_ms / 1000)).$(printf '"'"'%03d'"'"' $((rest_ms % 1000)))"' <<<"$loop" &&
	ok "the sleep is the computed rest in seconds and milliseconds" || bad "the sleep is not the computed rest"
grep -qE '^  local bm left retry_end=\$\(\(SECONDS \+ 4\)\)$' <(extract modes_read) &&
	ok "the gateway modes read keeps its 4 s deadline" || bad "the gateway modes read no longer has its 4 s deadline"
grep -qE '^\s+sleep 5$' <<<"$loop" && bad "the sampler loop still sleeps a flat 5 s; the tick's own length is added to it" ||
	ok "no flat 5 s sleep after the tick"
grep -qE 'rest_ms=\$\(\(5000 - ' <<<"$loop" && ok "the loop sleeps the rest of 5 s from the tick's start" ||
	bad "the loop does not compute the rest of 5 s"
grep -qE 'sha256sum .*samples\.jsonl sampler-reads\.tsv ' "$SRC" && ok "SHA256SUMS lists sampler-reads.tsv" ||
	bad "SHA256SUMS does not list sampler-reads.tsv"

# ---------------------------------------------------------------------------------------------------------------------
say "(b) one tick's reads run at once"
# Every read sleeps READ_SLEEP; in sequence a tick would take four times that.
run_tick() {
	local d="$WORK/b-$1"
	rm -rf "$d"
	mkdir -p "$d"
	printf 'tick_unix_ns\tread\telapsed_ms\texit\n' >"$d/sampler-reads.tsv"
	D="$d" READ_SLEEP="$2" FAIL_GATEWAY="${3:-}" FAIL_MODES="${4:-}" bash -c '
		set -euo pipefail
		SERVE_NS=serve SERVE_INFD=qwen GW_IP=10.0.0.9
		engine_pods_json() { sleep "$READ_SLEEP"; echo engine; }
		gateway_pods_json() { sleep "$READ_SLEEP"; [[ -n "$FAIL_GATEWAY" ]] && return 1; echo gateway; }
		live_one() { read -r e; echo "$e-pod uid-$e 10.0.0.1 0 ready node"; }
		k() { sleep "$READ_SLEEP"; echo "HoldCap 3 3"; }
		backend_modes() { sleep "$READ_SLEEP"; [[ -n "$FAIL_MODES" ]] && { echo "- -"; return 0; }; echo "HoldCap HoldCap"; }
		. "$1"
		sample_tick 1796742653014652483
	' _ "$WORK/fn.sh"
}
t0=$(date +%s%N)
run_tick par 2 && rc=0 || rc=$?
took=$((($(date +%s%N) - t0) / 1000000))
# Every read sleeps 2 s, so any two of them run in sequence make the tick at least 4 s.
[[ $rc == 0 ]] && ((took < 3500)) && ok "a tick whose reads sleep 2 s took ${took} ms" ||
	bad "a tick whose reads sleep 2 s took ${took} ms (rc $rc); some read ran in sequence"
python3 -c '
import json, sys
lines = open(sys.argv[1]).read().splitlines()
assert len(lines) == 1, lines
d = json.loads(lines[0])
assert set(d) == {"t", "statusMode", "statusObservedGeneration", "generation", "backendMode", "processMode",
                  "engineUID", "engineRestarts", "gatewayUID", "gatewayRestarts"}, sorted(d)
assert d["t"] == 1796742653014652483 and d["engineUID"] == "uid-engine" and d["gatewayUID"] == "uid-gateway", d
assert d["statusMode"] == "HoldCap" and d["generation"] == "3" and d["backendMode"] == "HoldCap", d
' "$WORK/b-par/samples.jsonl" && ok "the sample line has score.py's keys and the tick's values" ||
	bad "sample line: $(cat "$WORK/b-par/samples.jsonl")"
python3 -c '
import sys
rows = [l.split("\t") for l in open(sys.argv[1]).read().splitlines()]
assert rows[0] == ["tick_unix_ns", "read", "elapsed_ms", "exit"], rows[0]
body = rows[1:]
assert sorted(r[1] for r in body) == ["admission-status", "engine-pod", "gateway-modes", "gateway-pod"], body
for r in body:
    assert r[0] == "1796742653014652483" and r[3] == "0" and int(r[2]) >= 1900, r
' "$WORK/b-par/sampler-reads.tsv" && ok "sampler-reads.tsv has one timed row per read" ||
	bad "sampler-reads.tsv: $(cat "$WORK/b-par/sampler-reads.tsv")"

# ---------------------------------------------------------------------------------------------------------------------
say "(c) a failed read is written as unreadable, as before"
run_tick fail 0 yes yes && rc=0 || rc=$?
python3 -c '
import json, sys
d = json.loads(open(sys.argv[1]).read())
assert d["gatewayUID"] == "-" and d["gatewayRestarts"] == "-", d
assert d["backendMode"] == "-" and d["processMode"] == "-", d
assert d["engineUID"] == "uid-engine" and d["statusMode"] == "HoldCap", d
' "$WORK/b-fail/samples.jsonl" && ok "a failed gateway read and a modes read that never answered are written as -" ||
	bad "failed reads: rc $rc, $(cat "$WORK/b-fail/samples.jsonl" 2>/dev/null)"
grep -qP '\tgateway-pod\t\d+\t1$' "$WORK/b-fail/sampler-reads.tsv" &&
	grep -qP '\tgateway-modes\t\d+\t1$' "$WORK/b-fail/sampler-reads.tsv" &&
	ok "the two failed reads are recorded with exit 1" || bad "failed reads not recorded: $(cat "$WORK/b-fail/sampler-reads.tsv")"

echo
if ((failures)); then
	echo "check-holdcap-sampler: $failures failure(s)" >&2
	exit 1
fi
echo "check-holdcap-sampler: all checks passed"
