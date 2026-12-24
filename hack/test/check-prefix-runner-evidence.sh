#!/usr/bin/env bash
# Drives three parts of the prefix study's runner (hack/eks-serve/prefix-route-study/run.sh) without a cluster.
#
# WHY THIS EXISTS
#
# On 2026-12-07 the GPU case stopped in its second cell: the replaced engines re-downloaded their weights in 360 to 372 s
# where 2026-12-06 took 37 to 39 s, and the 600 s each cell gives fresh engines ran out.
# The failed cell kept only `get pod` and events aged in minutes, so why the engine was late had to be inferred.
# The cell before it failed the scorer's 15 s gap line, its sampler reading five things one after another.
#
# WHAT IT REFUSES
#
#   - a first-start weight download over half the fresh-engine budget that does not stop the study before a cell
#   - a download that is not recorded in run.log, per engine
#   - a tick whose reads run in sequence, so that its length is their sum rather than the slowest one
#   - a tick that leaves no per-read elapsed time and exit status in sampler-reads.tsv
#   - a tick whose sample line is not the format score.py reads
#   - a failed cell that does not try to save engine and gateway logs, previous logs, events as JSON and Pod conditions
#   - a failed cell whose captures, all failing under set -e, keep the stop from recording its reason
#   - a collector command that one dropped API connection ends, and a failure outside any stop that leaves no STOPPED
#
# WHAT IT DOES NOT ESTABLISH
#
# That kubectl and vLLM behave as these stubs do: the stubs print the wording found in the 2026-12-07 engine logs.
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

SRC=${SRC:-hack/eks-serve/prefix-route-study/run.sh}
# A stop moves the runner's call deadline to STUDY_DEADLINE, which the session always sets, so the harness sets it too.
STUDY_DEADLINE=$(($(date +%s) + 100000))
export STUDY_DEADLINE
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT

extract() {
	awk -v fn="$1" '
		$0 ~ "^" fn "\\(\\) \\{" { inside = 1 }
		inside { print }
		inside && /^\}/ { exit }
	' "$SRC"
}

# One-line functions are taken by their single line.
for fn in engine_load sample_line timed_read load_read tick_pod sample_tick failure_evidence fail_cell download_seconds first_start_downloads; do
	extract "$fn" >>"$WORK/fn.sh"
	grep -q "^$fn() {" "$WORK/fn.sh" || bad "$fn was not extracted from $SRC; the harness is testing nothing"
done
for fn in pod_read gateway_read; do
	grep "^$fn() {" "$SRC" >>"$WORK/fn.sh" || bad "$fn was not found in $SRC"
done
# The budget is read from the runner, so a change to the registered numbers shows here rather than being restated.
budget_lines="$(grep -E '^(CELL_BUDGET|WAIT_ENGINE=|CELL_AFTER_FRESH|FRESH_BUDGET|\(\(FRESH_BUDGET|DOWNLOAD_LIMIT)' "$SRC")"
eval "$budget_lines"
[[ "${FRESH_BUDGET:-}" == 600 && "${DOWNLOAD_LIMIT:-}" == 300 ]] &&
	ok "the fresh-engine budget is 600 s and the download limit 300 s" ||
	bad "budget ${FRESH_BUDGET:-unset}, limit ${DOWNLOAD_LIMIT:-unset}; the registration gives each cell 600 s"

# The functions above are tested by calling them, which says nothing about whether run.sh still calls them.
# These read the call sites, so deleting a call or a "&" fails here.
start_line=$(grep -n '^log "both engines started once"$' "$SRC" | cut -d: -f1)
call_line=$(grep -n '^first_start_downloads$' "$SRC" | cut -d: -f1)
# The cell loop is the first loop over the blocks after the first start; an earlier one only checks the subset.
loop_line=$(grep -n '^for block in "\${BLOCKS\[@\]}"; do$' "$SRC" | cut -d: -f1 | awk -v s="${start_line:-0}" '$1 > s' | head -1)
[[ -n "$start_line" && -n "$call_line" && -n "$loop_line" && $(grep -c '^first_start_downloads$' "$SRC") == 1 ]] &&
	((start_line < call_line && call_line < loop_line)) &&
	ok "run.sh calls first_start_downloads once, after the first start and before the first cell" ||
	bad "first_start_downloads is not called between the first start (line ${start_line:-none}) and the first cell (line ${loop_line:-none}): call at ${call_line:-none}"
grep -qE '^\s+sample_tick "\$\(date \+%s%N\)" "\$A_IP" "\$B_IP" \|\|$' "$SRC" &&
	ok "the sampler loop calls sample_tick" || bad "the sampler loop does not call sample_tick"
reads=$(extract sample_tick | grep -c '^\s*timed_read ')
backgrounded=$(extract sample_tick | grep -cE '^\s*timed_read .*&$')
[[ $reads == 5 && $backgrounded == 5 ]] && ok "all five of sample_tick's reads run in the background" ||
	bad "sample_tick has $reads reads, $backgrounded of them in the background"
grep -E '^\s+\(cd "\$D" && sha256sum .*>SHA256SUMS\)$' "$SRC" | grep -q ' sampler-reads.tsv ' &&
	ok "a completed cell's SHA256SUMS covers sampler-reads.tsv" || bad "SHA256SUMS does not cover sampler-reads.tsv"

GAUGES=$'vllm:num_requests_running{engine="0"} 1.0\nvllm:num_requests_waiting{engine="0"} 2.0\n'

# ---------------------------------------------------------------------------------------------------------------------
say "(a) the first-start weight download"
# The engines' logs are stubbed with the line vLLM 0.27.1 wrote on 2026-12-07.
run_downloads() {
	local out="$WORK/a-$1"
	rm -rf "$out"
	mkdir -p "$out"
	SECS_A="$2" SECS_B="$3" OUT="$out" FRESH_BUDGET="$FRESH_BUDGET" DOWNLOAD_LIMIT="$DOWNLOAD_LIMIT" bash -c '
		set -euo pipefail
		ENGINES=(qwen-a qwen-b)
		NS=prefix-route
		log() { printf "%s\n" "$*" >>"$OUT/run.log"; }
		stop() { log "STOP: $*"; printf "%s\n" "$*" >"$OUT/STOPPED"; exit 1; }
		engine_pods_json() { echo "$1"; }
		live_one() { read -r e; echo "$e-pod uid 10.0.0.1 0 ready node"; }
		k() {
			# The cache read answers only the exact annotation key, so a misspelt key reads as none rather than as the stub'"'"'s answer.
			# qwen-a is on an operator that wrote the annotation, qwen-b on one from before it.
			if [[ "$3 $4" == "get deploy" ]]; then
				[[ "${*: -1}" == "jsonpath={.metadata.annotations.platform\\.lkhun9311\\.github\\.io/engine-weight-cache}" ]] || return 0
				[[ "$5" == qwen-a ]] && printf "hostPath /var/lib/gpuaas/hf-cache/prefix-route-u1"
				return 0
			fi
			local pod="${*: -1}" s
			s=$([[ "$pod" == qwen-a-pod ]] && echo "$SECS_A" || echo "$SECS_B")
			echo "(APIServer pid=1) INFO 12-07 10:02:15 [api_utils.py:345]  version 0.27.1"
			[[ "$s" == none ]] && return 0
			[[ "$s" == unreadable ]] && return 1
			echo "(EngineCore pid=91) INFO 12-07 10:08:50 [weight_utils.py:530] Time spent downloading weights for Qwen/Qwen2.5-3B-Instruct: $s seconds"
			echo "(EngineCore pid=91) INFO 12-07 10:09:22 [default_loader.py:430] Loading weights took 31.92 seconds"
		}
		. "$1"
		first_start_downloads
		log "the first cell starts"
	' _ "$WORK/fn.sh"
}
run_downloads fast 37.500726 38.553966 && rc=0 || rc=$?
[[ $rc == 0 && ! -f "$WORK/a-fast/STOPPED" ]] && grep -q 'the first cell starts' "$WORK/a-fast/run.log" &&
	ok "2026-12-06's 37 to 39 s pass" || bad "a 38 s download stopped the study (rc $rc)"
grep -q 'engine qwen-a downloaded its weights in 37.500726 s' "$WORK/a-fast/run.log" &&
	grep -q 'engine qwen-b downloaded its weights in 38.553966 s' "$WORK/a-fast/run.log" &&
	ok "run.log records each engine's download seconds" || bad "run.log: $(cat "$WORK/a-fast/run.log")"
grep -qx 'engine qwen-a weight cache: hostPath /var/lib/gpuaas/hf-cache/prefix-route-u1' "$WORK/a-fast/run.log" &&
	grep -qx 'engine qwen-b weight cache: none recorded, so an emptyDir' "$WORK/a-fast/run.log" &&
	ok "run.log records each engine's weight cache, and an older operator's silence as an emptyDir" ||
	bad "run.log's weight cache lines: $(grep 'weight cache' "$WORK/a-fast/run.log")"

run_downloads slow 371.838990 360.024991 && rc=0 || rc=$?
[[ $rc != 0 ]] && grep -q 'qwen-a 371.838990 s; qwen-b 360.024991 s' "$WORK/a-slow/STOPPED" &&
	! grep -q 'the first cell starts' "$WORK/a-slow/run.log" &&
	ok "2026-12-07's 360 to 372 s stop before the first cell, naming both engines" ||
	bad "2026-12-07's downloads did not stop the study: rc $rc, $(cat "$WORK/a-slow/STOPPED" 2>/dev/null)"
grep -q 'downloaded its weights in 360.024991 s' "$WORK/a-slow/run.log" &&
	ok "the stopping download is recorded too" || bad "run.log lacks the slow download"

run_downloads one 301 120 && rc=0 || rc=$?
[[ $rc != 0 ]] && grep -q 'qwen-a 301 s' "$WORK/a-one/STOPPED" && ! grep -q qwen-b "$WORK/a-one/STOPPED" &&
	ok "one engine over 300 s is enough, and only it is named" || bad "one slow engine: rc $rc"

run_downloads edge 300.0 300 && rc=0 || rc=$?
[[ $rc == 0 ]] && ok "exactly 300 s is not over the limit" || bad "300 s stopped the study"

run_downloads absent none unreadable && rc=0 || rc=$?
[[ $rc == 0 ]] && grep -q "qwen-a: its first-start log has no 'Time spent downloading weights' line; its weight download is not judged" "$WORK/a-absent/run.log" &&
	grep -q 'qwen-b: its first-start log is unreadable; its weight download is not judged' "$WORK/a-absent/run.log" &&
	ok "a log without the line, or no log, is recorded as not judged and does not stop" ||
	bad "absent or unreadable line: rc $rc, $(cat "$WORK/a-absent/run.log")"

# ---------------------------------------------------------------------------------------------------------------------
say "(b) one tick's reads run at once"
# Every read sleeps READ_SLEEP; in sequence a tick would take five times that.
run_tick() {
	local d="$WORK/b-$1"
	rm -rf "$d"
	mkdir -p "$d"
	printf 'tick_unix_ns\tread\telapsed_ms\texit\n' >"$d/sampler-reads.tsv"
	D="$d" OUT="$d" READ_SLEEP="$2" FAIL_LOAD_A="${3:-}" FAIL_POD_B="${4:-}" bash -c '
		set -euo pipefail
		engine_pods_json() { sleep "$READ_SLEEP"; [[ "$1" == qwen-b && -n "$FAIL_POD_B" ]] && return 1; echo "$1"; }
		gateway_pods_json() { sleep "$READ_SLEEP"; echo gateway; }
		live_one() { read -r e; echo "$e-pod uid-$e 10.0.0.1 0 ready node"; }
		metrics_of() {
			sleep "$READ_SLEEP"
			[[ "$1" == 10.0.0.7:8000 && -n "$FAIL_LOAD_A" ]] && return 124
			printf "%s" "$GAUGES"
		}
		. "$1"
		sample_tick 1796638269873581186 10.0.0.7 10.0.0.8
	' _ "$WORK/fn.sh"
}
export GAUGES
t0=$(date +%s%N)
run_tick par 2 && rc=0 || rc=$?
took=$((($(date +%s%N) - t0) / 1000000))
# Every read sleeps 2 s, so any one of them run in sequence makes the tick at least 4 s.
[[ $rc == 0 ]] && ((took < 3500)) && ok "a tick whose reads sleep 2 s took ${took} ms" || bad "a tick whose reads sleep 2 s took ${took} ms (rc $rc); some read ran in sequence"
python3 -c '
import json, sys
lines = open(sys.argv[1]).read().splitlines()
assert len(lines) == 1, lines
d = json.loads(lines[0])
assert set(d) == {"t", "engineAUID", "engineARestarts", "engineBUID", "engineBRestarts", "gatewayUID", "gatewayRestarts",
                  "engineALoad", "engineBLoad"}, sorted(d)
assert d["t"] == 1796638269873581186 and d["engineAUID"] == "uid-qwen-a" and d["engineBUID"] == "uid-qwen-b", d
assert d["gatewayUID"] == "uid-gateway" and d["engineALoad"] == 3.0 and d["engineBLoad"] == 3.0, d
' "$WORK/b-par/samples.jsonl" && ok "the sample line has score.py's keys and the tick's values" ||
	bad "sample line: $(cat "$WORK/b-par/samples.jsonl")"
python3 -c '
import sys
rows = [l.split("\t") for l in open(sys.argv[1]).read().splitlines()]
assert rows[0] == ["tick_unix_ns", "read", "elapsed_ms", "exit"], rows[0]
body = rows[1:]
assert sorted(r[1] for r in body) == ["engine-a-load", "engine-a-pod", "engine-b-load", "engine-b-pod", "gateway-pod"], body
for r in body:
    assert r[0] == "1796638269873581186" and r[3] == "0", r
    assert 1900 <= int(r[2]) < 5000, r
' "$WORK/b-par/sampler-reads.tsv" && ok "sampler-reads.tsv has each read's elapsed time and exit status" ||
	bad "sampler-reads.tsv: $(cat "$WORK/b-par/sampler-reads.tsv")"

run_tick fail 0 1 1 && rc=0 || rc=$?
python3 -c '
import json, sys
d = json.loads(open(sys.argv[1]).read())
assert d["engineALoad"] is None and d["engineBUID"] == "-" and d["engineAUID"] == "uid-qwen-a" and d["engineBLoad"] == 3.0, d
rows = {r.split("\t")[1]: r.split("\t")[3] for r in open(sys.argv[2]).read().splitlines()[1:]}
assert rows == {"engine-a-load": "124", "engine-b-pod": "1", "engine-a-pod": "0", "engine-b-load": "0",
                "gateway-pod": "0"}, rows
' "$WORK/b-fail/samples.jsonl" "$WORK/b-fail/sampler-reads.tsv" &&
	ok "a timed-out load is null with exit 124 recorded, a failed Pod read '-' with its status" ||
	bad "failed reads: $(cat "$WORK/b-fail/samples.jsonl" "$WORK/b-fail/sampler-reads.tsv")"

# ---------------------------------------------------------------------------------------------------------------------
say "(c) a failed cell tries to keep its evidence"
# k logs every call and answers like a cluster with one ready engine, one not ready, and a gateway.
run_fail() {
	local d="$WORK/c-$1"
	rm -rf "$d"
	mkdir -p "$d/cell"
	D="$d/cell" OUT="$d" K_MODE="$1" bash -c '
		set -euo pipefail
		NS=prefix-route
		GW_NS=gpu-platform-control-plane-system
		name=shared-941-PrefixAffinity
		log() { printf "%s\n" "$*" >>"$OUT/run.log"; }
		stop() { log "STOP: $*"; printf "%s\n" "$*" >"$OUT/STOPPED"; exit 1; }
		k() {
			printf "%s\n" "$*" >>"$OUT/k.calls"
			[[ "$K_MODE" == broken ]] && { echo "the server is gone" >&2; return 1; }
			case "$*" in
			"-n prefix-route get pod -o name") printf "pod/qwen-a-1\npod/qwen-b-2\n" ;;
			*"get pod -l app.kubernetes.io/component=gateway -o name") echo pod/gateway-3 ;;
			*"get pod -o json") echo "{\"items\":[{\"metadata\":{\"name\":\"qwen-a-1\"},\"status\":{\"conditions\":[{\"type\":\"Ready\",\"status\":\"False\",\"lastTransitionTime\":\"2026-12-07T10:22:01Z\"}],\"containerStatuses\":[{\"name\":\"server\",\"state\":{\"running\":{\"startedAt\":\"2026-12-07T10:22:30Z\"}}}]}}]}" ;;
			*"get events -o json") echo "{\"items\":[{\"eventTime\":\"2026-12-07T10:22:00.000000Z\"}]}" ;;
			*--previous*) echo "previous container not found" >&2; return 1 ;;
			*" logs "*) echo "log of ${4}" ;;
			*) echo "$*" ;;
			esac
		}
		. "$1"
		fail_cell "no two fresh ready engines and a fresh gateway within the cell'"'"'s budget"
	' _ "$WORK/fn.sh"
}
run_fail healthy && rc=0 || rc=$?
c="$WORK/c-healthy"
[[ $rc == 1 ]] && grep -q "cell shared-941-PrefixAffinity: no two fresh ready engines" "$c/STOPPED" &&
	ok "the stop records its reason" || bad "the stop: rc $rc, $(cat "$c/STOPPED" 2>/dev/null)"
for want in "-n prefix-route logs qwen-a-1 --all-containers --tail=2000" \
	"-n prefix-route logs qwen-a-1 --all-containers --tail=2000 --previous" \
	"-n prefix-route logs qwen-b-2 --all-containers --tail=2000" \
	"-n prefix-route logs qwen-b-2 --all-containers --tail=2000 --previous" \
	"-n gpu-platform-control-plane-system logs gateway-3 --all-containers --tail=2000" \
	"-n gpu-platform-control-plane-system logs gateway-3 --all-containers --tail=2000 --previous" \
	"-n prefix-route get events -o json" "-n gpu-platform-control-plane-system get events -o json" \
	"-n prefix-route get pod -o json" "-n gpu-platform-control-plane-system get pod -o json"; do
	grep -qxF -- "$want" "$c/k.calls" && ok "asked for: $want" || bad "never asked for: $want"
done
grep -q 'log of qwen-b-2' "$c/cell/failure-log-qwen-b-2.log" && [[ -f "$c/cell/failure-log-gateway-3-previous.log" ]] &&
	ok "the logs are kept per Pod, the previous one too" || bad "logs: $(ls "$c/cell")"
grep -q 'qwen-a-1 condition Ready False 2026-12-07T10:22:01Z' "$c/cell/failure-conditions.txt" &&
	grep -q 'qwen-a-1 state server running 2026-12-07T10:22:30Z' "$c/cell/failure-conditions.txt" &&
	ok "the condition transition and container start times are written out" ||
	bad "conditions: $(cat "$c/cell/failure-conditions.txt" "$c/cell/failure-conditions.err" 2>/dev/null)"
grep -q '2026-12-07T10:22:00' "$c/cell/failure-events-prefix-route.json" && [[ -s "$c/cell/failure-time.txt" ]] &&
	ok "the events and the failure time are absolute" || bad "events: $(ls "$c/cell")"

# failure_evidence is also run bare under set -e, the way a later edit could call it, with every capture failing.
run_fail broken && rc=0 || rc=$?
c="$WORK/c-broken"
[[ $rc == 1 ]] && grep -q "cell shared-941-PrefixAffinity: no two fresh ready engines" "$c/STOPPED" &&
	grep -q '"outcome":"failed: no two fresh' "$c/cell/cell.json" &&
	ok "with every capture failing, the cell is marked failed and the stop records its reason" ||
	bad "broken cluster: rc $rc, $(cat "$c/STOPPED" 2>/dev/null)"
D="$WORK/c-bare" OUT="$WORK/c-bare" bash -c '
	set -euo pipefail
	mkdir -p "$D"
	NS=prefix-route
	GW_NS=gpu-platform-control-plane-system
	k() { echo "the server is gone" >&2; return 1; }
	. "$1"
	failure_evidence "$D"
	echo reached >"$D/after"
' _ "$WORK/fn.sh" && rc=0 || rc=$?
[[ $rc == 0 && -f "$WORK/c-bare/after" ]] && ok "no capture ends a caller under set -e" ||
	bad "failure_evidence ended its caller (rc $rc)"

# ---------------------------------------------------------------------------------------------------------------------
say "(d) a dropped API connection is retried, and a failure outside any stop still records why"
# On 2026-12-07 `in_collector mkdir -p /study` met a TLS handshake timeout, set -e ended the runner, and the study left
# no STOPPED and no verdict.
for fn in on_exit retry3 collector_sha256; do
	extract "$fn" >>"$WORK/fn-d.sh"
	grep -q "^$fn() {" "$WORK/fn-d.sh" || bad "$fn was not extracted from $SRC; the harness is testing nothing"
done
# The one-line functions end on their own line, so they are taken whole by grep rather than by extract.
for fn in in_collector in_collector_retry; do
	grep "^$fn() { .*; }$" "$SRC" >>"$WORK/fn-d.sh" || bad "$fn was not found in $SRC as a one-line function"
done
# run_d NAME FAILS BODY: k fails its first FAILS calls like the 2026-12-07 timeout, then BODY runs under set -e.
run_d() {
	local d="$WORK/d-$1"
	rm -rf "$d" && mkdir -p "$d"
	OUT="$d" FAILS="$2" bash -c '
		set -euo pipefail
		COLLECTOR_NS=prefix-route-collector
		# As in run.sh, log writes to stdout too, so a log line inside a captured function is captured with its output.
		log() { printf "%s\n" "$*" | tee -a "$OUT/run.log"; }
		stop() { log "STOP: $*"; printf "%s\n" "$*" >"$OUT/STOPPED"; exit 1; }
		sleep() { :; }
		k() {
			local n; n=$(($(cat "$OUT/k.count" 2>/dev/null || echo 0) + 1)); echo "$n" >"$OUT/k.count"
			((n > FAILS)) || { echo "Unable to connect to the server: net/http: TLS handshake timeout" >&2; return 1; }
			[[ " $* " != *" sha256sum "* ]] || printf "%s  %s\n" 0123abcd "${@: -1}"
		}
		. "$1"
		trap on_exit EXIT
		eval "$2"
		echo reached >"$OUT/after"
	' _ "$WORK/fn-d.sh" "$3" >"$d/stdout"
	echo $?
}
rc=$(run_d transient 2 'in_collector_retry mkdir -p /study || stop "make /study"')
[[ $rc == 0 && -f "$WORK/d-transient/after" && ! -e "$WORK/d-transient/STOPPED" ]] &&
	[[ "$(grep -c '^try [12] of' "$WORK/d-transient/run.log")" == 2 ]] &&
	ok "two dropped connections are retried and the third try goes on" ||
	bad "transient: rc $rc, $(cat "$WORK/d-transient/run.log" "$WORK/d-transient/STOPPED" 2>/dev/null)"
rc=$(run_d down 9 'in_collector_retry mkdir -p /study || stop "make /study"')
[[ $rc == 1 && "$(cat "$WORK/d-down/k.count")" == 3 ]] && grep -qx 'make /study' "$WORK/d-down/STOPPED" &&
	ok "a connection that stays down is tried three times, then stops with its reason" ||
	bad "down: rc $rc, $(cat "$WORK/d-down/k.count" "$WORK/d-down/STOPPED" 2>/dev/null)"
rc=$(run_d unguarded 9 'in_collector mkdir -p /study')
[[ $rc == 1 && ! -f "$WORK/d-unguarded/after" ]] && grep -q '^unhandled exit 1 after: ' "$WORK/d-unguarded/STOPPED" &&
	ok "a failure with no stop of its own still writes STOPPED: $(cat "$WORK/d-unguarded/STOPPED")" ||
	bad "unguarded: rc $rc, $(cat "$WORK/d-unguarded/STOPPED" 2>/dev/null || echo 'no STOPPED')"
rc=$(run_d sha 2 'got=$(collector_sha256 /study/benchharness) || stop "read the checksum"; echo "$got" >"$OUT/got"')
[[ $rc == 0 && "$(cat "$WORK/d-sha/k.count")" == 3 && ! -e "$WORK/d-sha/STOPPED" && "$(cat "$WORK/d-sha/got")" == 0123abcd ]] &&
	ok "the collector checksum is read again after two dropped connections, and nothing but the checksum is returned" ||
	bad "sha: rc $rc, $(cat "$WORK/d-sha/k.count" "$WORK/d-sha/got" "$WORK/d-sha/STOPPED" 2>/dev/null)"
rc=$(run_d term 0 'trap "exit 143" TERM; kill -TERM $$; sleep 5')
[[ $rc == 1 ]] && grep -q '^unhandled exit 143 after: ' "$WORK/d-term/STOPPED" &&
	ok "a TERM turned into exit 143 still writes STOPPED" ||
	bad "term: rc $rc, $(cat "$WORK/d-term/STOPPED" 2>/dev/null || echo 'no STOPPED')"
rc=$(run_d clean 0 'true')
[[ $rc == 0 && ! -e "$WORK/d-clean/STOPPED" ]] && ok "a clean exit writes no STOPPED" || bad "clean: rc $rc"
# The functions are only worth something if run.sh uses them.
grep -qx 'trap on_exit EXIT' "$SRC" && ok "run.sh installs on_exit" || bad "run.sh does not install on_exit"
# on_exit clears itself before it stops; any other `trap - EXIT` would switch it off for the rest of the run.
[[ "$(grep -c 'trap - EXIT' "$SRC")" == 1 ]] && ok "only on_exit removes the EXIT trap" ||
	bad "run.sh removes the EXIT trap outside on_exit"
grep -qx "trap 'exit 143' TERM" "$SRC" && grep -qx "trap 'exit 129' HUP" "$SRC" &&
	ok "TERM and HUP become exits on_exit can see" || bad "run.sh does not turn TERM and HUP into exits"
grep -qF 'retry3 k -n "$COLLECTOR_NS" cp ' "$SRC" && grep -qF 'got_sha="$(collector_sha256 /study/benchharness)" || stop ' "$SRC" &&
	ok "the harness copy and its checksum are retried" || bad "the harness copy or its checksum is not retried"
for c in 'mkdir -p /study' 'chmod +x /study/benchharness'; do
	grep -qF "in_collector_retry $c || stop " "$SRC" && ok "run.sh retries '$c' and stops if it never succeeds" ||
		bad "run.sh does not run '$c' through in_collector_retry with a stop"
done

echo
if ((failures)); then
	echo "check-prefix-runner-evidence: $failures failure(s)" >&2
	exit 1
fi
echo "check-prefix-runner-evidence: every check passed"
