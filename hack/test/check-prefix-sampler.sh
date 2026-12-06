#!/usr/bin/env bash
# Drives the prefix study's load sampler (hack/eks-serve/prefix-route-study/run.sh) without a cluster.
#
# WHY THIS EXISTS
#
# On 2026-12-06 the paid GPU case lost the cell shared-942-LeastQueue to "a gap over 15 s between samples".
# The sampler had written 56 samples where the other cells wrote about 85, and run.log held five tracebacks:
# ValueError: could not convert string to float: '-\n-' (and once '1.0\n-').
# engine_load ran `metrics_of | python3 ... || echo -` under pipefail, so a read that timed out after python had
# printed its answer printed a second "-", the sample line crashed, and `|| true` dropped the whole sample silently.
#
# WHAT IT REFUSES
#
#   - an engine load read that prints anything but exactly one line
#   - a load taken from a read that failed, even when the bytes before the failure held both gauges
#   - a failed read that leaves no line in sampler.err saying which engine and which exit status
#   - a sample that is not written: every tick must leave one JSON line, with null for what it could not read
#
# WHAT IT DOES NOT ESTABLISH
#
# Why the reads in that cell timed out: the evidence holds no stderr for them, which is what the new sampler.err line
# records next time.
# That the scorer still fails closed on such samples is test_score.py's job.
set -uo pipefail

cd "$(dirname "$0")/../.."

failures=0
say() { echo; echo "== $*"; }
ok() { echo "   ok: $*"; }
bad() {
	echo "   FAIL: $*" >&2
	failures=$((failures + 1))
}

SRC=hack/eks-serve/prefix-route-study/run.sh
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT

extract() {
	awk -v fn="$1" '
		$0 ~ "^" fn "\\(\\) \\{" { inside = 1 }
		inside { print }
		inside && /^\}/ { exit }
	' "$SRC"
}

for fn in engine_load sample_line; do
	extract "$fn" >>"$WORK/fn.sh"
	grep -q "^$fn() {" "$WORK/fn.sh" || bad "$fn was not extracted from $SRC; the harness is testing nothing"
done

# metrics_of is stubbed: STUB_BODY is what the read printed before it ended, STUB_RC how it ended.
run_load() {
	STUB_BODY="$1" STUB_RC="$2" OUT="$WORK" bash -c '
		set -euo pipefail
		metrics_of() { printf "%s" "$STUB_BODY"; return "$STUB_RC"; }
		. "$1"
		engine_load 10.0.0.7
	' _ "$WORK/fn.sh"
}
GAUGES=$'vllm:num_requests_running{engine="0"} 1.0\nvllm:num_requests_waiting{engine="0"} 2.0\n'

say "a read that succeeds"
out="$(run_load "$GAUGES" 0)"
[[ "$out" == 3.0 ]] && ok "running plus waiting, one line" || bad "got $(printf '%q' "$out") for a good read"

say "a read that timed out with nothing read: the run's '-\\n-'"
: >"$WORK/sampler.err"
out="$(run_load "" 124)"
[[ "$out" == - ]] && ok "one '-'" || bad "got $(printf '%q' "$out"), not one '-'"
grep -q '10.0.0.7.*124' "$WORK/sampler.err" && ok "sampler.err names the engine and the exit status" ||
	bad "sampler.err does not record the failed read: $(cat "$WORK/sampler.err")"

say "a read that timed out after both gauges arrived: the run's '1.0\\n-'"
out="$(run_load "$GAUGES" 124)"
[[ "$out" == - ]] && ok "one '-': a failed read gives no load, whatever arrived before it failed" ||
	bad "got $(printf '%q' "$out"), not one '-'"

say "a read that succeeds without the gauges"
out="$(run_load $'vllm:other 1\n' 0)"
[[ "$out" == - ]] && ok "one '-'" || bad "got $(printf '%q' "$out")"

say "a sample line is written for every tick"
line_for() {
	OUT="$WORK" "$BASH" -c '. "$1"; shift; sample_line "$@"' _ "$WORK/fn.sh" "$@"
}
check_line() {
	python3 -c '
import json, sys
lines = sys.stdin.read().splitlines()
assert len(lines) == 1, lines
d = json.loads(lines[0])
want = json.loads(sys.argv[1])
for k, v in want.items():
    assert d.get(k) == v, (k, d.get(k), v)
' "$2" <<<"$1"
}
good="p uid-a 10.0.0.7 0 ready n"
out="$(line_for 17 "$good" "$good" "$good" 3.0 1.5)"
check_line "$out" '{"t": 17, "engineAUID": "uid-a", "engineALoad": 3.0, "engineBLoad": 1.5}' &&
	ok "a complete sample" || bad "a complete sample: $out"
out="$(line_for 18 "$good" "$good" "$good" $'-\n-' $'1.0\n-')"
check_line "$out" '{"t": 18, "engineAUID": "uid-a", "engineALoad": null, "engineBLoad": null}' &&
	ok "the run's two-line loads are written as null, and the sample is kept" || bad "two-line loads: $out"
out="$(line_for 19 "- - - - - -" "$good" "$good" 3.0 1.0)"
check_line "$out" '{"t": 19, "engineAUID": "-", "engineALoad": 3.0}' &&
	ok "an unreadable Pod is written as '-'" || bad "unreadable Pod: $out"
out="$(line_for 20 "short" "" "$good" 3.0 1.0)"
check_line "$out" '{"t": 20, "engineAUID": "-", "engineBUID": "-"}' &&
	ok "a malformed Pod line is written as '-', not dropped" || bad "malformed Pod line: $out"
out="$(PATH=/nonexistent line_for 21 "$good" "$good" "$good" 3.0 1.0 2>/dev/null)"
check_line "$out" '{"t": 21, "samplerError": "the sample could not be written"}' &&
	ok "a sample python could not write still leaves a marker line" || bad "no marker when python is missing: $out"

echo
if ((failures)); then
	echo "check-prefix-sampler: $failures failure(s)" >&2
	exit 1
fi
echo "check-prefix-sampler: every check passed"
