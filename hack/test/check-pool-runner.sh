#!/usr/bin/env bash
# Drives parts of the pool study's runner (hack/eks-serve/pool-study/run.sh) without a cluster.
#
# WHY THIS EXISTS
#
# The runner samples each cell's Pods in the background during the replay, and the scorer judges those samples.
# A runner that ends without stopping the sampler leaves it calling kubectl and appending samples after teardown, while
# the stopped run is being scored.
# The registration also requires the cell's topology to be checked after the replay as before it, because a Pod, an
# engine of the other arm or a second tenant policy can appear while the replay runs.
#
# WHAT IT REFUSES
#
#   - a sampler still running after the runner ends on TERM, on HUP, or on an unexpected error during the replay
#   - a cell accepted after its replay when an engine's Pod changed or moved, a Pod other than the arm's engines runs in
#     a study namespace, including one of an engine the study never registered, or a tenant resolves to other than one policy in the arm's namespace
#
# WHAT IT DOES NOT ESTABLISH
#
# That the real sampler's kubectl calls return; sample_tick is replaced by a stub that only appends a line.
# That a real API server lists what the stub kubectl does.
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

say "the cell's topology is checked again after the replay"
# fn NAME: prints the runner's function NAME, a one-line definition or one ending at the first closing brace.
fn() {
	awk -v n="$1" '$0 ~ "^" n "\\(\\) \\{" { inside = 1; if ($0 ~ /\}$/) { print; exit } } inside { print } inside && /^\}/ { exit }' "$SRC"
}
{
	grep -E '^declare -A ARM_|^ALL_ENGINES=' "$SRC"
	for f in pods_json live_one live_count policies_ok topology_ok; do fn "$f"; done
} >"$WORK/topo.sh"
for f in pods_json live_one live_count policies_ok topology_ok; do
	grep -q "^$f() {" "$WORK/topo.sh" || bad "$f was not extracted from $SRC; the check below tests nothing"
done
# The stub kubectl serves each engine's Pods from pods-<namespace>-<engine>.json and the policies from policies.json.
cat >>"$WORK/topo.sh" <<'EOF'
k() {
  case "$*" in
    "-n "*" get pod -l app.kubernetes.io/instance="*" -o json")
      f="$STUB/pods-$2-${6#app.kubernetes.io/instance=}.json"
      if [[ -e "$f" ]]; then cat "$f"; else echo '{"items":[]}'; fi ;;
    "-n "*" get pod -o json")
      # A namespace's Pods are every engine file of it, each Pod labelled with the engine its file names.
      python3 -c '
import glob, json, os, sys
items = []
for f in sorted(glob.glob(os.path.join(sys.argv[1], "pods-" + sys.argv[2] + "-*.json"))):
    inst = os.path.basename(f)[len("pods-" + sys.argv[2] + "-"):-len(".json")]
    for p in json.load(open(f))["items"]:
        p["metadata"]["labels"] = {"app.kubernetes.io/instance": inst}
        items.append(p)
print(json.dumps({"items": items}))' "$STUB" "$2" ;;
    "get gpuquotapolicy -o json") cat "$STUB/policies.json" ;;
    *) return 1 ;;
  esac
}
pod() { printf '{"metadata":{"name":"%s","uid":"%s"},"spec":{"nodeName":"%s"},"status":{"phase":"Running",
  "containerStatuses":[{"restartCount":0}],"conditions":[{"type":"Ready","status":"True"}]}}' "$1" "$1" "$2"; }
policy() { printf '{"metadata":{"name":"%s"%s},"spec":{"tenant":"%s","targetNamespace":"%s"}}' "$1" "$2" "$3" "$4"; }
EOF
# topo CASE: builds the Dedicated2 cell the runner started (e1 on node-a, e2 on node-b, one policy per tenant), changes
# it as CASE says, and prints topology_ok's exit status and reason.
topo() {
	STUB="$WORK/topo-$1" bash -c '
		mkdir -p "$STUB"
		. "$1"
		echo "{\"items\":[$(pod e1 node-a)]}" >"$STUB/pods-pool-premium-qwen-premium.json"
		echo "{\"items\":[$(pod e2 node-b)]}" >"$STUB/pods-pool-contender-qwen-contender.json"
		prem="$(policy pool-premium-1 ",\"annotations\":{\"platform.lkhun9311.github.io/tier\":\"premium\"}" premium-1 pool-premium)"
		noisy="$(policy pool-standard-noisy "" standard-noisy pool-contender)"
		extra=""
		case "$2" in
			replaced) echo "{\"items\":[$(pod e1b node-a)]}" >"$STUB/pods-pool-premium-qwen-premium.json" ;;
			gone) echo "{\"items\":[]}" >"$STUB/pods-pool-contender-qwen-contender.json" ;;
			other-arm) echo "{\"items\":[$(pod s1 node-a)]}" >"$STUB/pods-pool-shared-qwen-a.json" ;;
			unregistered) echo "{\"items\":[$(pod x1 node-a)]}" >"$STUB/pods-pool-premium-qwen-extra.json" ;;
			second-policy) extra=",$(policy late-premium "" premium-1 pool-shared)" ;;
		esac
		echo "{\"items\":[$prem,$noisy$extra]}" >"$STUB/policies.json"
		why="$(topology_ok Dedicated2 e1 node-a e2 node-b)" && rc=0 || rc=$?
		echo "$rc $why"
	' _ "$WORK/topo.sh" "$1" 2>&1
}
read -r rc why <<<"$(topo unchanged)"
[[ "$rc" == 0 ]] && ok "an unchanged cell passes" || bad "an unchanged cell was refused: $rc $why"
for c in replaced gone other-arm unregistered second-policy; do
	read -r rc why <<<"$(topo "$c")"
	[[ "$rc" == 1 && -n "$why" ]] && ok "$c: refused, $why" || bad "$c: not refused ($rc $why)"
done
# The check must run after the replay has ended and before the cell is marked complete.
after=$(grep -n '^    stop_sampler$' "$SRC" | cut -d: -f1)
call=$(grep -n 'topology_ok "\$arm" "\$U1" "\$N1" "\$U2" "\$N2")" || fail_cell' "$SRC" | cut -d: -f1)
done_at=$(grep -n 'd\["outcome"\]="complete"' "$SRC" | cut -d: -f1)
if [[ -n "$after" && -n "$call" && -n "$done_at" ]] && ((after < call && call < done_at)); then
	ok "the cell loop calls it after the replay (line $call) and before marking the cell complete (line $done_at)"
else
	bad "the cell loop does not check the topology between the replay and the complete mark: $after $call $done_at"
fi

echo
if ((failures)); then
	echo "check-pool-runner: $failures failure(s)" >&2
	exit 1
fi
echo "check-pool-runner: every check passed"
