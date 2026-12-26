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
if grep -qE 'mkdir started-\$CN-\$RUN_NONCE 2>/dev/null \|\| exit 0' "$SRC" &&
	grep -qE 'log "cell \$name: starting the replay, attempt \$attempt failed"' "$SRC"; then
	ok "the replay start is idempotent and retried"
else
	bad "the replay start is a single exec, or repeating it would launch twice"
fi
if grep -qE '^RUN_NONCE=.*(/dev/urandom|uuidgen)' "$SRC" &&
	grep -q 'run nonce \$RUN_NONCE' "$SRC" && grep -q 'started-\$CN-\$RUN_NONCE' "$SRC"; then
	ok "the replay start marker includes a random nonce recorded for this run"
else
	bad "the replay start marker is not isolated by a recorded run nonce"
fi

# The injected-failure audit must reject a one-row sample file without asking max() for an empty gaps list.
if awk '/if len\(rows\) < 2:/{guard=NR} /max\(gaps\)/{if (!first) first=NR} END{exit !(guard && first && guard < first)}' \
	hack/eks-serve/holdcap-study/rehearse-kind.sh; then
	ok "the rehearsal checks the sample count before computing the longest interval"
else
	bad "the rehearsal computes max(gaps) before rejecting a one-row sample file"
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
# The whole of each Role is compared, not its verbs alone: one more resource such as secrets in the gateway's namespace
# would hand the collector every tenant's API key while the verbs stayed the same.
roles=$(awk '/^kind: Role$/{f=1} f&&/^---$|^EOF$/{f=0} f' "$SRC")
want='kind: Role
metadata:
  name: holdcap-sampler
  namespace: $SERVE_NS
  labels: {holdcap-run: "$COLLECTOR_RUN"}
rules:
  - apiGroups: [""]
    resources: [pods]
    verbs: [list]
  - apiGroups: [platform.lkhun9311.github.io]
    resources: [inferencedeployments]
    resourceNames: [$SERVE_INFD]
    verbs: [get]
kind: Role
metadata:
  name: holdcap-sampler
  namespace: $GW_NS
  labels: {holdcap-run: "$COLLECTOR_RUN"}
rules:
  - apiGroups: [""]
    resources: [pods]
    verbs: [list]'
if [[ "$roles" == "$want" ]]; then
	ok "the sampler's two Roles are exactly: list Pods in each namespace, get the one InferenceDeployment"
else
	bad "the sampler's Roles differ from the registered grant: $(diff <(echo "$want") <(echo "$roles") | head -5)"
fi
if grep -qE '^kind: (ClusterRole|ClusterRoleBinding)$' "$SRC"; then
	bad "run.sh creates a cluster-wide grant"
else
	ok "no cluster-wide grant"
fi
if grep -qE '^    resourceNames: \[\$SERVE_INFD\]$' "$SRC"; then
	ok "get is limited to the study's own InferenceDeployment"
else
	bad "get is not limited by resourceNames"
fi

# The collector holds a read grant, so it runs as the restricted Pod Security profile requires, in a namespace that
# enforces it.
pod=$(awk '/^kind: Pod$/{f=1} f&&/^EOF$/{f=0} f' "$SRC")
hard=1
for line in '    runAsNonRoot: true' '    seccompProfile: {type: RuntimeDefault}' '        allowPrivilegeEscalation: false' \
	'        capabilities: {drop: [ALL]}' '        - {name: study, mountPath: /study}'; do
	grep -qxF -- "$line" <<<"$pod" || { hard=0; bad "the collector Pod lacks: $line"; }
done
((hard)) && ok "the collector runs non-root, without privilege escalation or capabilities, under RuntimeDefault seccomp"
if grep -qF 'k label namespace "$COLLECTOR_NS" --overwrite pod-security.kubernetes.io/enforce=restricted' "$SRC"; then
	ok "the study's namespace enforces the restricted profile"
else
	bad "the study's namespace does not enforce restricted"
fi

# The rehearsal's injected resets: a run shaped like a real one must see every kind of call fail at least once, and
# every retry loop the runner has must still succeed, or the rehearsal would fail for its schedule, not for a defect.
# The shim is taken from rehearse-kind.sh as written, with a stand-in for kubectl that succeeds.
REH=${REH:-hack/eks-serve/holdcap-study/rehearse-kind.sh}
shim_dir=$(mktemp -d)
trap 'rm -rf "$shim_dir"' EXIT
awk "/<<'SHIM'/{f=1;next} /^SHIM\$/{f=0} f" "$REH" | sed -e "s|@REAL@|/bin/true|; s|@DIR@|$shim_dir|" >"$shim_dir/kubectl"
chmod +x "$shim_dir/kubectl"
: >"$shim_dir/injected.log"
call() { "$shim_dir/kubectl" --context c --request-timeout=30s -n holdcap-study "$@" >/dev/null 2>&1; }
until_ok() { # MAX CMD...: the runner's retry loop, true when an attempt within MAX succeeds
	local max=$1 i
	shift
	for ((i = 0; i < max; i++)); do call "$@" && return 0; done
	return 1
}
sim_ok=1
for cell in 851-Off 851-HoldCap 852-HoldCap 852-Off 853-HoldCap 853-Off; do
	until_ok 3 exec collector -- sh -c "cd /study && { mkdir started-$cell 2>/dev/null || exit 0; } && x --api-keys premium-1=secret-p,standard-noisy=secret-s" || sim_ok=0
	for ((i = 0; i < 84; i++)); do call exec collector -- cat "/study/replay-$cell.rc"; done
	until_ok 15 exec collector -- test -e "/study/sampler-$cell.done" || sim_ok=0
	for f in "raw-$cell.jsonl" "raw-$cell.jsonl.sender.json" "raw-$cell.jsonl.status.json" "replay-$cell.log" \
		"samples-$cell.jsonl" "sampler-reads-$cell.tsv" "sampler-$cell.err"; do
		copied=0
		for ((a = 0; a < 3; a++)); do
			call cp "collector:/study/$f" "/dev/null" && call exec collector -- sha256sum "/study/$f" && { copied=1; break; }
		done
		((copied)) || sim_ok=0
	done
done
if ((sim_ok)); then
	ok "under the injected schedule every start, poll and copy succeeds within the runner's retries"
else
	bad "the injected schedule defeats one of the runner's retry loops in a healthy run"
fi
missing=""
for kind in 'mkdir started-' 'cat /study/replay-' 'test -e /study/sampler-' 'sha256sum /study/' 'cp collector:/study/'; do
	grep -qF -- "$kind" "$shim_dir/injected.log" || missing+=" '$kind'"
done
if [[ -z "$missing" ]]; then
	ok "every kind of call the rehearsal requires was injected in a run of six cells"
else
	bad "the schedule never injected:$missing"
fi
if grep -q 'secret-' "$shim_dir/injected.log"; then
	bad "the injection log records the study's API keys"
else
	ok "the injection log masks the study's API keys"
fi

if ((failures)); then
	echo "check-holdcap-sampler: $failures failure(s)" >&2
	exit 1
fi
echo "check-holdcap-sampler: all checks passed"
