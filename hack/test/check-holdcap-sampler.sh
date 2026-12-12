#!/usr/bin/env bash
# Checks how the HoldCap study samples a cell (hack/eks-serve/holdcap-study/run.sh), without a cluster.
#
# WHY THIS EXISTS
#
# Session 3 of the split HoldCap repeat, 2026-12-08, lost block 851 to one 15.2 s interval between samples, because the
# sampler read four things one after another from the operator's machine.
# The reads were made concurrent, but they still crossed the API server from the operator's machine on every tick.
# On 2026-12-12 that path voided 7 of 15 complete cells: 78 of 1,153 gateway-mode reads (each a kubectl exec) failed
# for their whole 4 s window, and get reads took up to 21 s, leaving 22.0 s and 18.7 s gaps.
# The sampler now runs inside the collector (benchharness holdcap-sample, tested in cmd/benchharness).
# This check pins how the runner uses it.
#
# WHAT IT REFUSES
#
#   - any per-tick read left on the operator's side (sample_tick, timed_read, a background sampler loop)
#   - a sampler not started in the replay's own exec, or one that needs the operator to stop it
#   - a sampler without a deadline of its own
#   - a replay start that a reset could end the study on, or that a repeat would launch twice
#   - samples or read timings missing from the checksum-verified export, or from the cell's checksum list
#   - a cell that copies its samples before the sampler has finished
#   - a sampler account that may do anything but list Pods and get the study's own InferenceDeployment
#
# WHAT IT DOES NOT ESTABLISH
#
# That the in-cluster reads behave on a real cluster; the kind rehearsal does, with exec failures injected.
set -uo pipefail

cd "$(dirname "$0")/../.."

failures=0
ok() { echo "   ok: $*"; }
bad() {
	echo "   FAIL: $*" >&2
	failures=$((failures + 1))
}

SRC=${SRC:-hack/eks-serve/holdcap-study/run.sh}
LIB=${LIB:-hack/eks-serve/holdcap-study/lib.sh}

for gone in 'sample_tick' 'timed_read' 'modes_read' '\.stop-sampling' 'SAMPLER=\$!'; do
	if grep -qE "$gone" "$SRC"; then
		bad "run.sh still has the operator-side sampler ($gone)"
	else
		ok "no operator-side sampler: $gone is gone"
	fi
done

# The launch: one exec starts the sampler and then the replay, so the sampler's first tick precedes the first request.
launch=$(awk '/benchharness holdcap-sample/,/benchharness replay/' "$SRC")
if [[ -n "$launch" ]] && grep -q 'in_collector sh -c' <<<"$(grep -B3 'benchharness holdcap-sample' "$SRC")"; then
	ok "the sampler starts in the replay's own exec, before it"
else
	bad "the sampler is not started in the exec that starts the replay"
fi
for flag in '--stop-file replay-\$CN.rc' '--until \$\(\(CELL_END - 300\)\)' '--done sampler-\$CN.done' \
	'--out samples-\$CN.jsonl' '--reads sampler-reads-\$CN.tsv'; do
	if grep -qE -- "$flag" <<<"$launch"; then
		ok "the sampler is given $flag"
	else
		bad "the sampler launch lacks $flag"
	fi
done

# A reset can come after the collector ran the start, so the start must be safe to repeat, and it is repeated.
if grep -qE '\{ mkdir started-\$CN 2>/dev/null \|\| exit 0; \}' <<<"$(grep -A1 'for attempt in 1 2 3; do' "$SRC")" ||
	grep -qE 'mkdir started-\$CN 2>/dev/null \|\| exit 0' "$SRC" && grep -qE 'log "cell \$name: starting the replay, attempt \$attempt failed"' "$SRC"; then
	ok "the replay start is idempotent and retried"
else
	bad "the replay start is a single exec, or repeating it would launch twice"
fi
if grep -qE 'in_collector sha256sum "/study/raw-' "$SRC"; then
	bad "a single-shot checksum exec after the verified copy can still end the cell"
else
	ok "no single-shot checksum exec follows the verified copy"
fi

# The samples are copied only after the sampler wrote its done file, and only by the verified copy.
if grep -qE 'in_collector test -e "/study/sampler-\$CN.done"' "$SRC" &&
	grep -qE 'cell_failed "the in-cluster sampler did not finish after the replay"' "$SRC"; then
	ok "the cell waits for the sampler's done file and fails without it"
else
	bad "the cell does not wait for the sampler to finish"
fi
for pair in '"samples-\$name.jsonl:samples.jsonl"' '"sampler-reads-\$name.tsv:sampler-reads.tsv"'; do
	if grep -qE -- "$pair" "$LIB"; then
		ok "export_replay_files copies $pair with copy_verified"
	else
		bad "export_replay_files does not copy $pair"
	fi
done
if grep -qE 'sha256sum .*samples\.jsonl sampler-reads\.tsv ' "$SRC"; then
	ok "SHA256SUMS lists samples.jsonl and sampler-reads.tsv"
else
	bad "SHA256SUMS does not list the sampler's files"
fi

# The account: list Pods in two namespaces and get one named InferenceDeployment, nothing that writes.
if grep -qE '^  serviceAccountName: holdcap-sampler$' "$SRC"; then
	ok "the collector runs as the sampler's account"
else
	bad "the collector does not run as holdcap-sampler"
fi
verbs=$(grep -oE 'verbs: \[[^]]*\]' "$SRC" | sort | uniq -c | tr -s ' ')
if [[ "$verbs" == " 1 verbs: [get]
 2 verbs: [list]" ]]; then
	ok "the sampler's Roles grant list twice and get once, nothing else"
else
	bad "the sampler's Roles grant: $verbs"
fi
if grep -qE '^    resourceNames: \[\$SERVE_INFD\]$' "$SRC"; then
	ok "get is limited to the study's own InferenceDeployment"
else
	bad "get is not limited by resourceNames"
fi

if ((failures)); then
	echo "check-holdcap-sampler: $failures failure(s)" >&2
	exit 1
fi
echo "check-holdcap-sampler: all checks passed"
