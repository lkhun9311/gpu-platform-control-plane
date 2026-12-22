#!/usr/bin/env bash
# Drives parts of the pool study's runner (hack/eks-serve/pool-study/run.sh) without a cluster.
#
# WHY THIS EXISTS
#
# The runner samples each cell's Pods in the background during the replay, and the scorer judges those samples.
# A runner that ends without stopping the sampler leaves it calling kubectl and appending samples after teardown, while
# the stopped run is being scored.
# The replay itself runs under nohup in the collector, so a runner that ends without cancelling it leaves it sending the
# cell's requests, with the premium tenant's key, into whatever runs next.
# The registration also requires the cell's topology to be checked after the replay as before it, because a Pod, an
# engine of the other arm or a second tenant policy can appear while the replay runs.
#
# WHAT IT REFUSES
#
#   - a sampler or a replay still running after the runner ends on TERM, on HUP, on an unexpected error or on a stop
#     during the replay, or a replay cancelled without its live rows copied out first, including when the collector
#     has to be deleted
#   - a cancel whose time is not bounded when the API stalls, and a collector deleted although the live rows in it could
#     not be copied out
#   - a cell accepted after its replay when an engine's Pod changed or moved, a Pod other than the arm's engines runs in
#     a study namespace, including one of an engine the study never registered, or a tenant resolves to other than one
#     policy in the arm's namespace
#   - a cell whose replay starts without that same check right before it
#   - a cell accepted when an engine's container restart count rose between the boundaries before and after the replay,
#     or when the gateway's Pod or its restart count changed between them
#   - a sample tick that reads its three Pods one after another, or waits on a read past its bound
#
# WHAT IT DOES NOT ESTABLISH
#
# That the real sampler's kubectl calls return; sample_tick is replaced by a stub that only appends a line.
# That busybox in the collector cancels the real replay; in_collector is a stub over a local process standing in for it.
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

# end_with HOW: runs the runner's exit handling with a sampler and a replay going, ends it HOW, and prints the sampler's
# PID and the replay's.
# fn NAME: prints the runner's function NAME, a one-line definition or one ending at the first closing brace.
fn() {
	awk -v n="$1" '$0 ~ "^" n "\\(\\) \\{" { inside = 1; if ($0 ~ /\}$/) { print; exit } } inside { print } inside && /^\}/ { exit }' "$SRC"
}
# A kubectl that stands in for a slow or stalled API, run through the runner's own k() so its one timeout is tested.
# An exec stalls for 300 s; a gateway read takes STUB_HANG seconds and any other read STUB_SLOW, then prints a Pod list.
# A stall replaces the shell with sleep, so k's timeout reaches the process that holds the output open.
mkdir -p "$WORK/kbin"
cat >"$WORK/kbin/kubectl" <<'EOF'
#!/usr/bin/env bash
case "$*" in
	*" exec "*) exec sleep 300 ;;
	*component=gateway*) [[ "${STUB_HANG:-0}" -gt 5 ]] && exec sleep "$STUB_HANG"; sleep "${STUB_HANG:-0}" ;;
	*) sleep "${STUB_SLOW:-0}" ;;
esac
printf '{"items":[{"metadata":{"name":"p","uid":"u"},"spec":{"nodeName":"n"},"status":{"phase":"Running","containerStatuses":[{"restartCount":0}]}}]}'
EOF
chmod +x "$WORK/kbin/kubectl"
fn k >"$WORK/k.sh"
grep -q "^k() {" "$WORK/k.sh" || bad "k was not extracted from $SRC; the checks that use it test nothing"
# The replay stands in for the one in the collector: a process the runner did not start, which only an exec reaches.
# HOW is TERM, HUP, error or stop; "ignored", whose replay ignores TERM and ends on KILL; or one whose replay outlives
# every signal: "stuck", "stall", where every exec takes 5 s, "nocopy", where the live rows cannot be copied out too, and
# "failcell", where a failed cell runs the cancellation.
# CANCEL_S is set to 6 s here, so the cancel's bound is reached in one round of the stalled calls.
end_with() {
	local d="$WORK/$1"
	mkdir -p "$d/out" "$d/cell"
	echo '{"cell": "stub", "outcome": "running"}' >"$d/cell/cell.json"
	OUT="$d/out" HERE="$WORK/here" D="$d/cell" COLLECTOR_NS=stub MODE="$1" STUDY_DEADLINE=$(($(date +%s) + 100000)) TEARDOWN_RESERVE=600 CONTEXT=stub timeout 60 bash -c '
		set -euo pipefail
		. "$1"
		K_CAP=300
		CANCEL_S=6
		sample_tick() { echo "{}" >>"$D/samples.jsonl"; }
		pods_json() { echo "{\"items\": []}"; }
		ALL_ENGINES=stub/engine
		eval "$3"
		fake_exec() {
			[[ "$MODE" == stall ]] && { sleep 5; return 1; }
			case "$*" in
				*pgrep*) if kill -0 "$(cat "$D/replay.pid")" 2>/dev/null; then echo running; else echo stopped; fi ;;
				*"pkill -KILL"*) [[ "$MODE" == stuck || "$MODE" == nocopy || "$MODE" == failcell ]] || kill "$(cat "$D/replay.pid")" 2>/dev/null || true ;;
				*pkill*) [[ "$MODE" == ignored || "$MODE" == stuck || "$MODE" == nocopy || "$MODE" == failcell ]] || kill "$(cat "$D/replay.pid")" 2>/dev/null || true ;;
			esac
		}
		in_collector() { fake_exec "$@"; }
		# The stub collector holds the replay'"'"'s live rows until it is deleted, which also ends the replay.
		k() {
			echo "$*" >>"$D/calls"
			case "$*" in
				*" exec collector -- "*) fake_exec "$@" ;;
				*" cp collector:/study/live-raw-stub.jsonl "*)
					[[ "$MODE" != nocopy && ! -e "$D/collector-gone" ]] && echo "{\"index\": 0}" >"${*: -1}" ;;
				*" delete pod collector"*) kill "$(cat "$D/replay.pid")" 2>/dev/null; touch "$D/collector-gone" ;;
				*) return 1 ;;
			esac
		}
		export -f k fake_exec
		name=stub
		(sleep 300 >/dev/null 2>&1 & echo $! >"$D/replay.pid")
		REPLAY_STARTED=1 REPLAY_NAME=stub
		eval "$(sed "s/^    //" "$2")"
		echo "$SAMPLER" >"$D/sampler.pid"
		sleep 1
		case "$MODE" in
			TERM|HUP) kill -s "$MODE" $$; sleep 30 & wait $! ;;
			error) false ;;
			failcell) fail_cell "the replay exited without finishing" ;;
			*) stop "cell stub: the replay exited without finishing" ;;
		esac
	' _ "$WORK/exit.sh" "$WORK/start.sh" "$(fn fail_cell)" >/dev/null 2>&1
	echo "$(cat "$d/cell/sampler.pid" 2>/dev/null) $(cat "$d/cell/replay.pid" 2>/dev/null)"
}

for how in TERM HUP error stop ignored; do
	say "the runner ends on $how during the replay"
	t0=$SECONDS
	read -r pid rpid <<<"$(end_with "$how")"
	if [[ -z "$pid" || -z "$rpid" ]]; then
		bad "the sampler or the stand-in replay did not start"
		continue
	fi
	[[ -s "$WORK/$how/out/STOPPED" ]] && ok "STOPPED says: $(cat "$WORK/$how/out/STOPPED")" ||
		bad "no STOPPED was written within the harness's 60 s"
	((SECONDS - t0 <= 30)) && ok "it ended in $((SECONDS - t0)) s" || bad "it took $((SECONDS - t0)) s"
	if kill -0 "$pid" 2>/dev/null; then
		bad "the sampler ($pid) is still running after the runner ended"
		kill "$pid" 2>/dev/null
	else
		ok "the sampler had ended with the runner"
	fi
	if kill -0 "$rpid" 2>/dev/null; then
		bad "the replay ($rpid) is still running after the runner ended"
		kill "$rpid" 2>/dev/null
	else
		ok "the replay had been cancelled"
	fi
	[[ -s "$WORK/$how/cell/live-raw.partial.jsonl" ]] && ok "the replay's live rows were kept as live-raw.partial.jsonl" ||
		bad "the replay's live rows were not copied out before the runner ended"
done

grep -q "pkill -KILL" "$WORK/ignored/cell/calls" && ! grep -q "delete pod collector" "$WORK/ignored/cell/calls" &&
	ok "a replay that ignored TERM was ended by KILL, and the collector was not deleted" ||
	bad "a replay that ignored TERM: KILL $(grep -c "pkill -KILL" "$WORK/ignored/cell/calls") times, deletes $(grep -c "delete pod collector" "$WORK/ignored/cell/calls")"

# A replay that outlives every signal may still be writing, so the collector is never deleted under it: a copy taken
# before such a deletion would miss every row written after it, while the kept collector is exported by the GPU case.
for how in stuck stall nocopy failcell; do
	say "a replay that outlives its signals ($how) keeps its collector"
	t0=$SECONDS
	read -r _ rpid <<<"$(end_with "$how")"
	((SECONDS - t0 <= 30)) && ok "it ended in $((SECONDS - t0)) s" || bad "it took $((SECONDS - t0)) s"
	if ! grep -q "delete pod collector" "$WORK/$how/cell/calls" 2>/dev/null; then
		ok "the collector was not deleted under a replay that may still be writing"
	else
		bad "the collector was deleted at call $(grep -n "delete pod collector" "$WORK/$how/cell/calls" | head -1 | cut -d: -f1)"
	fi
	grep -q "collector was kept" "$WORK/$how/out/STOPPED" 2>/dev/null && ok "STOPPED says: $(cat "$WORK/$how/out/STOPPED")" ||
		bad "STOPPED does not say the collector was kept: $(cat "$WORK/$how/out/STOPPED" 2>/dev/null)"
	grep -q '"outcome": "failed: ' "$WORK/$how/cell/cell.json" && ok "the cell is marked failed" ||
		bad "the cell is not marked failed: $(cat "$WORK/$how/cell/cell.json")"
	if [[ "$how" != nocopy ]]; then
		[[ -s "$WORK/$how/cell/live-raw.partial.jsonl" ]] && ok "the live rows copied so far were kept as live-raw.partial.jsonl" ||
			bad "the live rows were not copied out"
	fi
	[[ -n "$rpid" ]] && kill "$rpid" 2>/dev/null
done

say "a replay poll whose exec stalls ends by its bound, not the exec's"
# The poll as the runner has it, with every exec stalling for 300 s and the poll's window ten seconds long.
awk '/^    rc=""$/ { inside = 1 } inside { print } inside && /^    done$/ { exit }' "$SRC" >"$WORK/poll.sh"
t0=$SECONDS
PATH="$WORK/kbin:$PATH" OUT="$WORK/poll" COLLECTOR_NS=stub CONTEXT=stub timeout 90 bash -c '
	mkdir -p "$OUT"
	. "$1"
	. "$3"
	CALL_END=$(($(date +%s) + 100000))
	K_CAP=300
	sleep() { :; }
	in_collector() { k -n "$COLLECTOR_NS" exec collector -- "$@"; }
	name=stub
	CELL_END=$(($(date +%s) + 250))
	eval "$(sed "s/^    //" "$2")" || true
' _ "$WORK/exit.sh" "$WORK/poll.sh" "$WORK/k.sh" >/dev/null 2>&1
rc=$?
[[ -s "$WORK/poll.sh" ]] && ((rc == 0 && SECONDS - t0 <= 40)) && ok "the poll ended in $((SECONDS - t0)) s" ||
	bad "the poll ended with $rc after $((SECONDS - t0)) s"

say "the cancel's bound fits the teardown reserve the session passes"
# CANCEL_S of probes and one round of two 15 s calls past it, then the live rows' copy, each bounded, and the stop's
# second copy; the collector is no longer deleted under a replay that outlives its signals.
cancel_s=$(sed -nE 's/^CANCEL_S=([0-9]+)$/\1/p' "$SRC")
bounds=$(grep -oE 'within (60|150) ' "$SRC" | sort | uniq -c | tr -s ' ' | tr '\n' ';')
# The longest stop is a failed cell's whose replay ignores its signal and whose live rows cannot be copied: the cancel
# (CANCEL_S, 31 s, a 60 s copy), the cell's two 60 s copies, six 30 s reads of the failure state, and the stop's copy.
if [[ -n "$cancel_s" ]] && ((cancel_s + 31 + 60 + 120 + 180 + 60 <= 560)); then
	ok "CANCEL_S=$cancel_s: at most $((cancel_s + 451)) s of the 600 s reserve ($bounds)"
else
	bad "CANCEL_S is '$cancel_s'; the cancel does not fit well inside the 600 s reserve"
fi

say "the cell's topology is checked again after the replay"
{
	grep -E '^declare -A ARM_|^ALL_ENGINES=' "$SRC"
	for f in pods_json gateway_pods_json live_one live_count policies_ok topology_ok engine_restarts gateway_state; do fn "$f"; done
} >"$WORK/topo.sh"
for f in pods_json gateway_pods_json live_one live_count policies_ok topology_ok engine_restarts gateway_state; do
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
    "-n gw get pod -l app.kubernetes.io/component=gateway -o json") cat "$STUB/pods-gateway.json" ;;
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
after=$(grep -n '^    stop_sampler$' "$SRC" | tail -1 | cut -d: -f1)
call=$(grep -n 'topology_ok "\$arm" "\$U1" "\$N1" "\$U2" "\$N2")" || fail_cell' "$SRC" | tail -1 | cut -d: -f1)
done_at=$(grep -n 'd\["outcome"\]="complete"' "$SRC" | cut -d: -f1)
if [[ -n "$after" && -n "$call" && -n "$done_at" ]] && ((after < call && call < done_at)); then
	ok "the cell loop calls it after the replay (line $call) and before marking the cell complete (line $done_at)"
else
	bad "the cell loop does not check the topology between the replay and the complete mark: $after $call $done_at"
fi

say "the full topology check also runs right before the replay"
fresh_at=$(grep -n '^    fresh="\$(wait_fresh ' "$SRC" | cut -d: -f1)
start_at=$(grep -n '^    : >"\$D/samples.jsonl"$' "$SRC" | cut -d: -f1)
before=""
for l in $(grep -n 'topology_ok "\$arm" "\$U1" "\$N1" "\$U2" "\$N2")' "$SRC" | cut -d: -f1); do
	[[ -n "$fresh_at" && -n "$start_at" ]] && ((fresh_at < l && l < start_at)) && before=$l
done
[[ -n "$before" ]] && ok "it runs at line $before, between the fresh engines (line $fresh_at) and the replay (line $start_at)" ||
	bad "no topology_ok between the fresh engines (line $fresh_at) and the replay's start (line $start_at)"

say "each engine's restart count is read before the replay and must be the same after it"
got="$(STUB="$WORK/restarts" bash -c '
	mkdir -p "$STUB"
	. "$1"
	echo "{\"items\":[$(pod e1 node-a)]}" >"$STUB/pods-pool-premium-qwen-premium.json"
	echo "{\"items\":[$(pod e2 node-b)]}" >"$STUB/pods-pool-contender-qwen-contender.json"
	engine_restarts Dedicated2
	sed -i "s/\"restartCount\":0/\"restartCount\":2/" "$STUB/pods-pool-contender-qwen-contender.json"
	engine_restarts Dedicated2
' _ "$WORK/topo.sh" 2>&1 | tr '\n' '|')"
[[ "$got" == "0 0|0 2|" ]] && ok "engine_restarts reads 0 0, then 0 2 once the second engine restarted twice" ||
	bad "engine_restarts read: $got"
before_at=$(grep -n '^    RESTARTS_BEFORE="\$(engine_restarts "\$arm")" || fail_cell' "$SRC" | cut -d: -f1)
compare_at=$(grep -n '^    \[\[ "\$(engine_restarts "\$arm")" == "\$RESTARTS_BEFORE" \]\] || fail_cell' "$SRC" | cut -d: -f1)
if [[ -n "$before_at" && -n "$compare_at" && -n "$start_at" && -n "$done_at" ]] &&
	((before_at < start_at && start_at < compare_at && compare_at < done_at)); then
	ok "read at line $before_at before the replay (line $start_at), compared at line $compare_at before the cell is marked complete"
else
	bad "the restart counts are not read before the replay and compared after it: $before_at $start_at $compare_at $done_at"
fi

say "the gateway's Pod and restart count are read before the replay and must be the same after it"
got="$(STUB="$WORK/gw-restarts" GW_NS=gw bash -c '
	mkdir -p "$STUB"
	. "$1"
	echo "{\"items\":[$(pod g1 node-a)]}" >"$STUB/pods-gateway.json"
	gateway_state
	sed -i "s/\"restartCount\":0/\"restartCount\":1/" "$STUB/pods-gateway.json"
	gateway_state
' _ "$WORK/topo.sh" 2>&1 | tr '\n' '|')"
[[ "$got" == "g1 0|g1 1|" ]] && ok "gateway_state reads g1 0, then g1 1 once its container restarted" ||
	bad "gateway_state read: $got"
gw_before=$(grep -n '^    GATEWAY_BEFORE="\$(gateway_state)" || fail_cell' "$SRC" | cut -d: -f1)
gw_uid=$(grep -n '^    \[\[ "\$GATEWAY_BEFORE" == "\$GU "\* \]\] || fail_cell' "$SRC" | cut -d: -f1)
gw_compare=$(grep -n '^    \[\[ "\$(gateway_state)" == "\$GATEWAY_BEFORE" \]\] || fail_cell' "$SRC" | cut -d: -f1)
if [[ -n "$gw_before" && -n "$gw_uid" && -n "$gw_compare" ]] &&
	((gw_before < gw_uid && gw_uid < start_at && start_at < gw_compare && gw_compare < done_at)); then
	ok "read at line $gw_before and held to the cell's gateway at line $gw_uid, compared at line $gw_compare"
else
	bad "the gateway is not read before the replay and compared after it: '$gw_before' '$gw_uid' '$gw_compare'"
fi

say "a sample tick reads its three Pods at once, each within a bound"
{
	for f in k pods_json gateway_pods_json live_one sample_tick; do fn "$f"; done
	grep -E '^SAMPLE_READ_S=' "$SRC"
} >"$WORK/tick.sh"
grep -q "^sample_tick() {" "$WORK/tick.sh" || bad "sample_tick was not extracted from $SRC; the checks below test nothing"
# tick SLOW HANG: runs one tick against a kubectl that takes SLOW seconds per read, or HANG for the gateway's, and prints
# the tick's seconds and the sample line.
tick() {
	local d="$WORK/tick-$1-$2"
	mkdir -p "$d"
	PATH="$WORK/kbin:$PATH" D="$d" E1=pool-premium/qwen-premium E2=pool-contender/qwen-contender GW_NS=gw CONTEXT=stub \
		STUB_SLOW=$1 STUB_HANG=$2 timeout 60 bash -c '
		. "$1"
		CALL_END=$(($(date +%s) + 100000))
		K_CAP=300
		t0=$(date +%s)
		sample_tick
		echo "$(($(date +%s) - t0))"
	' _ "$WORK/tick.sh" 2>/dev/null | tail -1
	cat "$d/samples.jsonl" 2>/dev/null
}
read -r secs line <<<"$(tick 3 3 | tr '\n' ' ')"
[[ -n "$secs" ]] && ((secs <= 5)) && [[ "$line" == *'"engine1UID": "u"'* ]] &&
	ok "three reads of 3 s each took $secs s together, and the sample names the Pods" ||
	bad "three reads of 3 s each: $secs s, sample: $line"
read -r secs line <<<"$(tick 1 40 | tr '\n' ' ')"
[[ -n "$secs" ]] && ((secs <= 8)) && [[ "$line" == *'"gatewayUID": "-"'* && "$line" == *'"engine1UID": "u"'* ]] &&
	ok "a gateway read that hangs is cut off: the tick took $secs s and wrote the gateway as unread" ||
	bad "a hanging gateway read: $secs s, sample: $line"

say "the next arm starts only after a read that succeeded found the other arm's engines gone"
# COUNTS is what each live_count returns in turn: a number, or "err" for an API error.
# The fake sleep moves SECONDS on, so the 300 s bound is reached without waiting for it.
set_arm_with() {
	local d="$WORK/setarm-$1"
	mkdir -p "$d"
	echo 0 >"$d/n"
	OUT="$d" D="$d" CONTEXT=stub COUNTS="$2" timeout 60 bash -c '
		. "$1"
		declare -A ARM_ENGINES=([Dedicated2]="pool-premium/qwen-premium" [Pooled2]="pool-shared/qwen-a")
		ALL_ENGINES="pool-premium/qwen-premium pool-shared/qwen-a"
		STUDY_REHEARSAL=""
		k() { :; }
		sleep() { SECONDS=$((SECONDS + $1)); }
		live_count() {
			local i c
			i=$(cat "$D/n")
			echo $((i + 1)) >"$D/n"
			read -ra c <<<"$COUNTS"
			c=${c[$i]:-${c[-1]}}
			[[ "$c" == err ]] && return 1
			echo "$c"
		}
		policies() { touch "$D/policies-written"; }
		eval "$(sed -n "/^set_arm() {/,/^}/p" "$2")"
		set_arm Pooled2
		echo $? >"$D/rc"
	' _ "$WORK/exit.sh" "$SRC" >/dev/null 2>&1
	echo "$(cat "$d/rc" 2>/dev/null) $([[ -e "$d/policies-written" ]] && echo written || echo none) $(cat "$d/n")"
}
read -r rc pol n <<<"$(set_arm_with error err)"
[[ "$rc" == 1 && "$pol" == none ]] && ok "reads that keep failing fail the arm after $n reads" ||
	bad "reads that keep failing: set_arm returned '$rc' and the policies were $pol after $n reads"
read -r rc pol n <<<"$(set_arm_with flaky "err err 1 0")"
[[ "$rc" == 0 && "$pol" == written && "$n" == 4 ]] && ok "two failed reads were retried until a read found zero ($n reads)" ||
	bad "failed reads then zero: set_arm returned '$rc', policies $pol, after $n reads"

say "the replay's launch is bounded, and a launch that stalls goes to the cancellation"
awk '/^    REPLAY_STARTED=1$/ { inside = 1 } inside { print } inside && /fail_cell "could not start the replay"/ { exit }' \
	"$SRC" >"$WORK/launch.sh"
t0=$SECONDS
PATH="$WORK/kbin:$PATH" OUT="$WORK/launch" COLLECTOR_NS=stub CONTEXT=stub timeout 90 bash -c '
	mkdir -p "$OUT"
	. "$1"
	. "$3"
	CALL_END=$(($(date +%s) + 100000))
	K_CAP=300
	in_collector() { k -n "$COLLECTOR_NS" exec collector -- "$@"; }
	stop_sampler() { :; }
	fail_cell() { echo "$REPLAY_STARTED $1" >"$OUT/failed"; }
	name=stub
	eval "$(sed "s/^    //" "$2")"
' _ "$WORK/exit.sh" "$WORK/launch.sh" "$WORK/k.sh" >/dev/null 2>&1
if [[ -s "$WORK/launch.sh" && "$(cat "$WORK/launch/failed" 2>/dev/null)" == "1 could not start the replay" ]] &&
	((SECONDS - t0 <= 45)); then
	ok "the stalled launch ended in $((SECONDS - t0)) s and failed the cell with the replay marked started"
else
	bad "the stalled launch took $((SECONDS - t0)) s and left '$(cat "$WORK/launch/failed" 2>/dev/null)'"
fi

say "a cell's evidence copies and checksum after the replay end by the cell's end"
# The cell's clock lines and its copy step, as the runner has them, against a kubectl whose cp and exec never return.
{
	awk '/^k\(\) \{/ { inside = 1 } inside { print } inside && /^\}$|^k\(\) \{.*\}$/ { exit }' "$SRC"
	grep -E '^    (CELL_END=|CALL_END=\$CELL_END$)' "$SRC" | sed 's/^    //'
	awk '/^    for f in "raw-\$name.jsonl:raw.jsonl" "raw-\$name.jsonl.sender.json/ { inside = 1 } inside { print } inside && /fail_cell "the copied raw rows differ/ { exit }' "$SRC" |
		sed 's/^    //'
} >"$WORK/copies.sh"
mkdir -p "$WORK/copies/bin"
printf '#!/bin/sh\nexec sleep 300\n' >"$WORK/copies/bin/kubectl"
chmod +x "$WORK/copies/bin/kubectl"
t0=$SECONDS
PATH="$WORK/copies/bin:$PATH" OUT="$WORK/copies" D="$WORK/copies" COLLECTOR_NS=stub CONTEXT=stub timeout 40 bash -c '
	K_CAP=300
	CALL_END=$(($(date +%s) + 100000))
	STUDY_DEADLINE=$CALL_END
	CELL_BUDGET=3
	name=stub
	in_collector() { k -n "$COLLECTOR_NS" exec collector -- "$@"; }
	fail_cell() { echo "$1" >"$OUT/failed"; exit 1; }
	. "$1"
' _ "$WORK/copies.sh" >/dev/null 2>&1
if [[ "$(cat "$WORK/copies/failed" 2>/dev/null)" == "copy raw-stub.jsonl" ]] && ((SECONDS - t0 <= 8)); then
	ok "a stalled copy failed the cell in $((SECONDS - t0)) s, by the cell's end"
else
	bad "a stalled copy took $((SECONDS - t0)) s and failed the cell with '$(cat "$WORK/copies/failed" 2>/dev/null)'"
fi

say "a live-rows copy whose rename fails is reported as not saved"
# save_live_rows as the runner has it, against a kubectl whose copy succeeds and an mv that fails, as on a full disk.
awk '/^save_live_rows\(\) \{/ { inside = 1 } inside { print } inside && /^\}$/ { exit }' "$SRC" >"$WORK/save.sh"
mkdir -p "$WORK/save/bin" "$WORK/save/cell"
printf '#!/bin/sh\nfor a; do last=$a; done\necho row >"$last"\n' >"$WORK/save/bin/kubectl"
printf '#!/bin/sh\nexit 1\n' >"$WORK/save/bin/mv"
chmod +x "$WORK/save/bin/kubectl" "$WORK/save/bin/mv"
PATH="$WORK/save/bin:$PATH" OUT="$WORK/save" D="$WORK/save/cell" timeout 30 bash -c '
	REPLAY_NAME=c1
	COLLECTOR_NS=stub
	within() { shift; kubectl "$@"; }
	log() { echo "$*" >>"$OUT/log"; }
	. "$1"
	save_live_rows
' _ "$WORK/save.sh" >/dev/null 2>&1
rc=$?
if ((rc != 0)) && [[ ! -e "$WORK/save/cell/live-raw.partial.jsonl" && ! -e "$WORK/save/cell/.live-raw.copy" ]]; then
	ok "the copy that could not be renamed failed the save and left no stray file"
else
	bad "a failed rename returned $rc; the cell holds: $(ls -A "$WORK/save/cell" | tr '\n' ' ')"
fi

say "the product's identity is checked before each replay, not only after it"
# Registration section 5: the Argo revisions, images and gateway arguments equal the first cell's, checked per cell before
# and after the replay, so a change between cells stops the study before the next replay's card time is spent.
# Mutation that turns it red: drop the check before the replay, or move it after the replay's launch.
loop_at=$(grep -n '^for seed in "${SEEDS\[@\]}"; do$' "$SRC" | head -1 | cut -d: -f1)
at() { awk -v from="$loop_at" -v pat="$1" 'NR > from && index($0, pat) { print NR; exit }' "$SRC"; }
fresh_at=$(at 'fresh="$(wait_fresh')
read_at=$(at 'K_CAP=30 identity >"$D/identity-before.json"')
cmp_at=$(at 'cmp -s "$D/identity-before.json" "$OUT/identity-start.json" || stop ')
launch_at=$(at 'nohup ./benchharness replay')
if [[ -n "$loop_at" && -n "$fresh_at" && -n "$read_at" && -n "$cmp_at" && -n "$launch_at" ]] &&
	((fresh_at < read_at && read_at < cmp_at && cmp_at < launch_at)); then
	ok "fresh engines (line $fresh_at), identity read with each call under 30 s ($read_at), compared ($cmp_at), then the replay ($launch_at)"
else
	bad "the identity check before the replay is missing or out of order: fresh '$fresh_at', read '$read_at', compare '$cmp_at', replay '$launch_at'"
fi

echo
if ((failures)); then
	echo "check-pool-runner: $failures failure(s)" >&2
	exit 1
fi
echo "check-pool-runner: every check passed"
