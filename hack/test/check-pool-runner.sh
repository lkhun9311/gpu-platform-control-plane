#!/usr/bin/env bash
# Drives parts of the pool study's runner (hack/eks-serve/pool-study/run.sh) without a cluster.
#
# WHY THIS EXISTS
#
# The runner samples each cell's Pods in the background during the replay, and the scorer judges those samples.
# A runner that ends without stopping the sampler leaves it calling kubectl and appending samples after teardown, while
# the stopped run is being scored.
#
# WHAT IT REFUSES
#
#   - a sampler still running after the runner ends on TERM, on HUP, or on an unexpected error during the replay
#
# WHAT IT DOES NOT ESTABLISH
#
# That the real sampler's kubectl calls return; sample_tick is replaced by a stub that only appends a line.
set -uo pipefail

cd "$(dirname "$0")/../.." || exit 1

failures=0
say() { echo; echo "== $*"; }
ok() { echo "   ok: $*"; }
bad() {
	echo "   FAIL: $*" >&2
	failures=$((failures + 1))
}

SRC=hack/eks-serve/pool-study/run.sh
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT

# The exit handling, from log() to the HUP trap, and the lines that start the sampler, both as the runner has them.
awk '/^log\(\) \{/ { inside = 1 } inside { print } inside && /^trap .exit 129. HUP$/ { exit }' "$SRC" >"$WORK/exit.sh"
grep -q "^trap 'exit 143' TERM$" "$WORK/exit.sh" || bad "the exit handling was not extracted from $SRC; nothing is tested"
awk '/^    : >"\$D\/samples.jsonl"$/ { inside = 1 } inside { print } inside && /^    SAMPLER=\$!$/ { exit }' "$SRC" >"$WORK/start.sh"
grep -q 'SAMPLER=\$!' "$WORK/start.sh" || bad "the sampler's start was not extracted from $SRC; nothing is tested"
mkdir -p "$WORK/here"
printf 'print("verdict: stub")\n' >"$WORK/here/score_pool.py"

# end_with HOW: runs the runner's exit handling with a sampler going, ends it HOW, and prints the sampler's PID.
end_with() {
	local d="$WORK/$1"
	mkdir -p "$d/out" "$d/cell"
	OUT="$d/out" HERE="$WORK/here" D="$d/cell" timeout 60 bash -c '
		set -euo pipefail
		. "$1"
		sample_tick() { echo "{}" >>"$D/samples.jsonl"; }
		eval "$(sed "s/^    //" "$2")"
		echo "$SAMPLER" >"$D/sampler.pid"
		sleep 1
		case "$3" in
			TERM|HUP) kill -s "$3" $$; sleep 30 & wait $! ;;
			error) false ;;
		esac
	' _ "$WORK/exit.sh" "$WORK/start.sh" "$1" >/dev/null 2>&1
	cat "$d/cell/sampler.pid" 2>/dev/null
}

for how in TERM HUP error; do
	say "the runner ends on $how during the replay"
	pid="$(end_with "$how")"
	if [[ -z "$pid" ]]; then
		bad "the sampler did not start"
		continue
	fi
	[[ -s "$WORK/$how/out/STOPPED" ]] && ok "STOPPED says: $(cat "$WORK/$how/out/STOPPED")" || bad "no STOPPED was written"
	if kill -0 "$pid" 2>/dev/null; then
		bad "the sampler ($pid) is still running after the runner ended"
		kill "$pid" 2>/dev/null
	else
		ok "the sampler had ended with the runner"
	fi
done

echo
if ((failures)); then
	echo "check-pool-runner: $failures failure(s)" >&2
	exit 1
fi
echo "check-pool-runner: every check passed"
