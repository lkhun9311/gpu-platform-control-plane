#!/usr/bin/env bash
# check-bounded-calls.sh — no cluster call or wait in the GPU case's runners can outlive the session's deadline.
#
# A paid session is destroyed at its deadline, so a call that stalls past it loses the evidence and a wait that counts
# iterations instead of seconds spends the teardown reserve a slow API takes from it.
# Fixed one call at a time, the same defect came back in the next call reviewed, so this checks the whole class.
#
# It reads the GPU case's runner, every runner it starts (the two studies, Triton and Open WebUI), its shared export
# code, the export the session runs before the destroy, and the studies' shared collector settings, and fails on:
#   - a k() wrapper that does not kill kubectl at a wall-clock bound tied to CALL_END
#   - a kubectl call outside k(), even under its own timeout, which neither stops at CALL_END nor kills a kubectl that
#     ignores its TERM
#   - an aws or curl call that is not under timeout
#   - a build or download tool (go, pip, docker, uv, npm, apt-get, make) that is not under timeout, since the runners
#     run after the cards are bought and the session builds what they need in its preflight
#   - a followed log stream (logs -f or --follow), which k's --request-timeout cuts
#   - a loop counted in iterations, such as `for _ in $(seq 1 60)` or `for try in 1 2 3`
#   - a while or until loop that never reads the clock, so nothing but its condition ends it
#   - a timeout around a shell that runs k, which kills the shell and leaves kubectl running under k's own timeout
# A loop that cannot stall the session for another reason is allowed only with that reason below.
# An allowance that matches nothing fails too, so the list cannot outlive the code it excuses.
# It then runs each runner's k() against a kubectl that never returns, to show the bound holds and not only that it
# is written.
set -uo pipefail

cd "$(dirname "$0")/../.." || exit 1

FILES=(
	hack/eks-serve/gpu-case/run.sh
	hack/eks-serve/pool-study/run.sh
	hack/eks-serve/prefix-route-study/run.sh
	hack/eks-serve/prefix-route-study/collector.env
	hack/eks-serve/gpu-case/triton.sh
	hack/eks-serve/gpu-case/owui-eks.sh
	hack/eks-serve/gpu-case/collector-lib.sh
	hack/eks-serve/gpu-case/export-left.sh
	hack/eks-serve/harness-bin.sh
)
# BOUNDED_CALLS_FILES replaces the list, for the self-test below that feeds the static rules a file that breaks them.
[[ -n "${BOUNDED_CALLS_FILES:-}" ]] && read -r -a FILES <<<"$BOUNDED_CALLS_FILES"

# file<TAB>loop header, stripped<TAB>why it cannot stall the paid session.
ALLOW="$(
	cat <<'EOF'
hack/eks-serve/pool-study/run.sh	(while [[ ! -f "$D/.stop-sampling" ]]; do sample_tick || true; sleep 5; done) &	the sampler runs beside the replay and every path out of a cell stops it with stop_sampler, and each tick's reads are k calls
hack/eks-serve/prefix-route-study/run.sh	while [[ ! -f "$D/.stop-sampling" ]]; do	the sampler runs beside the replay and every path out of a cell touches .stop-sampling, and each tick's reads are k calls
hack/eks-serve/prefix-route-study/run.sh	for try in 1 2 3; do	retry3 and collector_sha256 try a k call three times with 10 s pauses, and k refuses once CALL_END has passed
hack/eks-serve/gpu-case/triton.sh	for round in $(seq 1 "$ROUNDS"); do	a round of work, not a wait: each round starts only when left() covers its whole budget, and every call in it ends by DEADLINE
hack/eks-serve/gpu-case/triton.sh	for sweep in $(seq 1 "$SWEEPS"); do	a sweep of work inside a round that left() admitted, whose clients run under timeout of their cell's budget and whose calls end by DEADLINE
EOF
)"

python3 - "$ALLOW" "${FILES[@]}" <<'PY'
import re
import sys

allow_text, files = sys.argv[1], sys.argv[2:]
allow = {}
for line in allow_text.splitlines():
    f, header, why = line.split("\t")
    allow[(f, header)] = [why, 0]

failures = []
# A nanosecond stamp is a sample's time, not a bound, so `date +%s%N` does not count as reading the clock.
clock = re.compile(r"SECONDS|date \+%s(?!%N)|deadline|_END\b|\bleft\b|\bbound\b")
# A count is a seq, a brace range, a C-style loop, or a literal list 1 2 3 ...; a list of values such as sizes is not.
counted = re.compile(r"^\(?\s*for\s+\w+\s+in\s+(\$\(seq\b|\{\d+\.\.)|^\(?\s*for\s*\(\(")
literal = re.compile(r"^\(?\s*for\s+\w+\s+in\s+((?:\d+\s+)*\d+)\s*;")


def is_count(s):
    if counted.match(s):
        return True
    m = literal.match(s)
    return bool(m) and [int(x) for x in m.group(1).split()] == list(range(1, len(m.group(1).split()) + 1))
loop = re.compile(r"^\(?\s*(while|until)\b")


def code(line):
    # A line's shell code without a trailing comment; enough here, since the checked words do not sit in strings with #.
    return line.split(" #", 1)[0] if not line.lstrip().startswith("#") else ""


def allowed(f, header):
    entry = allow.get((f, header))
    if entry:
        entry[1] += 1
        return True
    return False


for f in files:
    lines = open(f).read().split("\n")
    in_k = False
    k_body = ""
    for i, raw in enumerate(lines, 1):
        line = code(raw)
        s = line.strip()
        if not s:
            continue
        if re.match(r"^k\(\)\s*\{", s):
            in_k = True
        if in_k:
            k_body += s + "\n"
            if s.endswith("}") and (s == "}" or s.startswith("k()")):
                in_k = False
            continue
        # A second timeout around k kills the shell, not the kubectl k's own timeout started in another process group.
        if re.search(r"\btimeout\b[^|;&]*\b(bash|sh)\s+-c\b", s) or re.search(r"\bexport\s+-f\b[^#]*\bk\b", s):
            failures.append(f"{f}:{i}: a timeout around a shell that runs k, or k exported to one: {s}")
        # k's --request-timeout cuts a followed log stream, measured with kubectl v1.36.3, so no call may follow one.
        if re.search(r"\blogs\b", s) and re.search(r"(\s-f\b|--follow\b)", s):
            failures.append(f"{f}:{i}: a followed log stream, which k's --request-timeout cuts: {s}")
        if re.search(r"(^|[\s;|&(`])kubectl\s", s):
            failures.append(f"{f}:{i}: kubectl outside k(), so no wall-clock bound or kill owns it: {s}")
        for tool in ("aws", "curl"):
            if re.search(r"(^|[\s;|&(`])" + tool + r"\s", s) and not re.search(r'timeout\s+("[^"]*"|\S+)\s+' + tool + r"\b", s):
                failures.append(f"{f}:{i}: {tool} outside k() and not under timeout: {s}")
        for tool in ("go", "pip", "pip3", "docker", "uv", "uvx", "npm", "apt-get", "make"):
            if re.search(r"(^|[\s;|&(`])" + tool + r"\s", s) and not re.search(r'timeout\s+(-k\s+\S+\s+)?("[^"]*"|\S+)\s+' + tool + r"\b", s):
                failures.append(f"{f}:{i}: {tool} not under timeout, a build or download the session's preflight should make: {s}")
        if is_count(s) and not allowed(f, s):
            failures.append(f"{f}:{i}: a loop counted in iterations: {s}")
        if loop.match(s):
            if " done" in s:
                body = s
            else:
                indent = len(line) - len(line.lstrip())
                body = s
                for j in range(i, len(lines)):
                    nxt = code(lines[j])
                    body += "\n" + nxt
                    if nxt.strip().startswith("done") and len(nxt) - len(nxt.lstrip()) == indent:
                        break
            if not clock.search(body) and not allowed(f, s):
                failures.append(f"{f}:{i}: a loop that never reads the clock: {s}")
    if k_body and not (re.search(r"\btimeout\b", k_body) and "CALL_END" in k_body):
        failures.append(f"{f}: k() does not kill kubectl at a bound tied to CALL_END: {k_body.strip()}")

for (f, header), (why, used) in allow.items():
    if not used:
        failures.append(f"{f}: the allowance for '{header}' matches no loop; remove it")
    else:
        print(f"   allowed: {f}: {header}: {why}")
for msg in failures:
    print(f"   FAIL: {msg}")
print(f"static: {len(failures)} failure(s)")
sys.exit(1 if failures else 0)
PY
static=$?

# Each runner's k() against a kubectl that ignores TERM and never returns: once past CALL_END, once past K_CAP, once
# with no time left, and through within() where a runner has one.
# The call runs inside a command substitution, as the runners read most calls, so a kubectl that outlived its bound
# would hold the substitution open; and after it the kubectl must be gone, not left writing during the cleanup.
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT
mkdir -p "$WORK/bin"
cat >"$WORK/bin/kubectl" <<'EOF'
#!/bin/sh
echo $$ >>"$CALLED"
exec python3 -c 'import signal, time; signal.signal(signal.SIGTERM, signal.SIG_IGN); signal.signal(signal.SIGHUP, signal.SIG_IGN); time.sleep(300)'
EOF
chmod +x "$WORK/bin/kubectl"
live=0
for f in "${FILES[@]}"; do
	grep -q '^k() {' "$f" || continue
	# A runner that sources the GPU case's collector-lib.sh takes its within() from there.
	srcs=("$f")
	grep -q 'collector-lib\.sh' "$f" && srcs+=(hack/eks-serve/gpu-case/collector-lib.sh)
	{
		awk '/^k\(\) \{/ { inside = 1 } inside { print } inside && /^\}$|^k\(\) \{.*\}$/ { exit }' "$f"
		awk '/^within\(\) \{/ { inside = 1 } inside { print } inside && /^\}$|^within\(\) \{.*\}$/ { exit }' "${srcs[@]}"
		awk '/^metrics_of\(\) \{/ { inside = 1 } inside { print } inside && /^\}$|^metrics_of\(\) \{.*\}$/ { exit }' "$f"
	} >"$WORK/k.sh"
	cases=("k end 2 300" "k cap 300 2" "k none -1 300")
	grep -q '^within() {' "$WORK/k.sh" && cases+=("within shorter 300 300")
	# A metrics read ends by its own short bound, and makes no call at all once CALL_END has passed.
	grep -q '^metrics_of() {' "$WORK/k.sh" && cases+=("metrics_of own 300 300" "metrics_of none -1 300")
	for c in "${cases[@]}"; do
		read -r via what end cap <<<"$c"
		: >"$WORK/called"
		t0=$SECONDS
		PATH="$WORK/bin:$PATH" CALLED="$WORK/called" CONTEXT=stub OUT="$WORK" timeout 20 bash -c '
			. "$1"
			CALL_END=$(($(date +%s) + $2))
			K_CAP=$3
			case "$4" in
				within) out="$(within 2 get pods)" ;;
				metrics_of) out="$(metrics_of engine:8000)" ;;
				*) out="$(k get pods)" ;;
			esac
		' _ "$WORK/k.sh" "$end" "$cap" "$via" >/dev/null 2>&1
		rc=$?
		took=$((SECONDS - t0))
		alive=""
		for p in $(cat "$WORK/called"); do
			if kill -0 "$p" 2>/dev/null; then
				alive+=" $p"
				kill -9 "$p" 2>/dev/null
			fi
		done
		case "$what" in
			none) [[ ! -s "$WORK/called" && "$rc" != 0 && $took -le 2 ]] ;;
			own) [[ "$rc" != 0 && $took -le 17 && -z "$alive" ]] ;;
			*) [[ "$rc" != 0 && $took -le 6 && -z "$alive" ]] ;;
		esac
		if (($? == 0)); then
			echo "   ok: $f: $via with $what ended in $took s with $rc, and no kubectl outlived it"
		else
			echo "   FAIL: $f: $via with $what took $took s, ended with $rc, kubectl still running:${alive:- none}"
			live=$((live + 1))
		fi
	done
done

# The static rules are shown to fire on a file that breaks them, so a rule that matches nothing cannot pass for one that
# holds.
selftest=0
if [[ -z "${BOUNDED_CALLS_FILES:-}" ]]; then
	cat >"$WORK/breaks.sh" <<'EOF'
k -n ns logs -f pod/engine
k -n ns logs --follow pod/engine
timeout 12 kubectl --context "$CONTEXT" get pods
(cd "$REPO" && CGO_ENABLED=0 go build -o "$OUT/benchharness" ./cmd/benchharness)
pip install requests
EOF
	out="$(BOUNDED_CALLS_FILES="$WORK/breaks.sh" bash "$0" 2>&1)"
	for want in "breaks.sh:1: a followed log stream" "breaks.sh:2: a followed log stream" "breaks.sh:3: kubectl outside k()" \
		"breaks.sh:4: go not under timeout" "breaks.sh:5: pip not under timeout"; do
		if grep -qF "$want" <<<"$out"; then
			echo "   ok: the static rules refuse $want"
		else
			echo "   FAIL: the static rules do not refuse $want"
			selftest=$((selftest + 1))
		fi
	done
fi

echo
if ((static || live || selftest)); then
	echo "check-bounded-calls: $live live failure(s), $selftest self-test failure(s), static check exit $static"
	exit 1
fi
echo "check-bounded-calls: every check passed"
