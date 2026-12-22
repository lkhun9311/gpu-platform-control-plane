#!/usr/bin/env bash
# check-bounded-calls.sh — no cluster call or wait in the GPU case's runners can outlive the session's deadline.
#
# A paid session is destroyed at its deadline, so a call that stalls past it loses the evidence and a wait that counts
# iterations instead of seconds spends the teardown reserve a slow API takes from it.
# Fixed one call at a time, the same defect came back in the next call reviewed, so this checks the whole class.
#
# It reads the GPU case's runner, every runner it starts (the two studies, Triton and Open WebUI) and their shared
# collector settings, and fails on:
#   - a k() wrapper that does not kill kubectl at a wall-clock bound tied to CALL_END
#   - a kubectl, aws or curl call that does not go through k() and is not under timeout
#   - a loop counted in iterations, such as `for _ in $(seq 1 60)` or `for try in 1 2 3`
#   - a while or until loop that never reads the clock, so nothing but its condition ends it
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
)

# file<TAB>loop header, stripped<TAB>why it cannot stall the paid session.
ALLOW="$(
	cat <<'EOF'
hack/eks-serve/pool-study/run.sh	(while [[ ! -f "$D/.stop-sampling" ]]; do sample_tick || true; sleep 5; done) &	the sampler runs beside the replay and every path out of a cell stops it with stop_sampler, and each tick's reads are k calls
hack/eks-serve/prefix-route-study/run.sh	while [[ ! -f "$D/.stop-sampling" ]]; do	the sampler runs beside the replay and every path out of a cell touches .stop-sampling, and each tick's reads are k calls or timeout-bounded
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
        for tool in ("kubectl", "aws", "curl"):
            if re.search(r"(^|[\s;|&(`])" + tool + r"\s", s) and not re.search(r'timeout\s+("[^"]*"|\S+)\s+' + tool + r"\b", s):
                failures.append(f"{f}:{i}: {tool} outside k() and not under timeout: {s}")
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

# Each runner's k() against a kubectl that never returns: once past CALL_END, once past K_CAP, once with no time left.
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT
mkdir -p "$WORK/bin"
printf '#!/bin/sh\necho called >>"$CALLED"\nexec sleep 300\n' >"$WORK/bin/kubectl"
chmod +x "$WORK/bin/kubectl"
live=0
for f in "${FILES[@]}"; do
	grep -q '^k() {' "$f" || continue
	awk '/^k\(\) \{/ { inside = 1 } inside { print } inside && /^\}$|^k\(\) \{.*\}$/ { exit }' "$f" >"$WORK/k.sh"
	for c in "end 2 300" "cap 300 2" "none -1 300"; do
		read -r what end cap <<<"$c"
		: >"$WORK/called"
		t0=$SECONDS
		PATH="$WORK/bin:$PATH" CALLED="$WORK/called" CONTEXT=stub timeout 10 bash -c '
			. "$1"
			CALL_END=$(($(date +%s) + $2))
			K_CAP=$3
			k get pods
		' _ "$WORK/k.sh" "$end" "$cap" >/dev/null 2>&1
		rc=$?
		took=$((SECONDS - t0))
		case "$what" in
			none) [[ ! -s "$WORK/called" && "$rc" != 0 && $took -le 2 ]] ;;
			*) [[ "$rc" != 0 && $took -le 5 ]] ;;
		esac
		if (($? == 0)); then
			echo "   ok: $f: k() with $what ended in $took s with $rc"
		else
			echo "   FAIL: $f: k() with $what took $took s and ended with $rc"
			live=$((live + 1))
		fi
	done
done

echo
if ((static || live)); then
	echo "check-bounded-calls: $live live failure(s), static check exit $static"
	exit 1
fi
echo "check-bounded-calls: every check passed"
