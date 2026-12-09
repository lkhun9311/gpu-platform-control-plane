#!/usr/bin/env bash
# Tests hack/eks-serve/gpu-case/score_triton.py on made-up phase directories.
#
# WHY THIS EXISTS
#
# The scorer refused only a missing file, so a table re-made from a committed archive printed a cell with failed
# requests, or a server that returned fewer tokens than registered, beside complete cells as if they were comparable.
# On 2026-12-08 three Triton files held 0 completed and 200 failed, and their latencies of zero looked like data.
#
# WHAT IT REFUSES
#
#   - a missing cell, a cell with a failed request, and a cell with fewer completions than prompts (exit 2)
#   - a cell whose output tokens are not the registered 200 x 128, and a pair whose input tokens differ (exit 3)
#   - constants in the scorer that no longer match triton.sh's PROMPTS and OUTPUT_LEN
set -uo pipefail

cd "$(dirname "$0")/../.."
SCORE=hack/eks-serve/gpu-case/score_triton.py
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT
failures=0
ok() { echo "   ok: $1"; }
bad() {
	echo "   FAIL: $1" >&2
	failures=$((failures + 1))
}

# full DIR [stub]: writes the twelve cells of a complete phase, as the real client or the kind stub writes them.
full() {
	rm -rf "$1"
	mkdir -p "$1"
	python3 -I - "$1" "${2:-}" <<'EOF'
import json, sys
d, stub = sys.argv[1], sys.argv[2] == "stub"
for r in (1, 2):
    for t in ("vllm", "triton"):
        for c in (1, 4, 16):
            j = {"completed": 200, "p50_ttft_ms": 30.0, "p99_ttft_ms": 60.0, "output_throughput": 900.0}
            if stub:
                j["stub"] = True
            else:
                j.update(failed=0, num_prompts=200, total_input_tokens=210600, total_output_tokens=25600)
            json.dump(j, open(f"{d}/round{r}-{t}-c{c}.json", "w"))
EOF
}

# edit DIR FILE KEY VALUE: sets one key of one result file to a JSON value.
edit() {
	python3 -I -c 'import json, sys; p = sys.argv[1] + "/" + sys.argv[2]; j = json.load(open(p)); j[sys.argv[3]] = json.loads(sys.argv[4]); json.dump(j, open(p, "w"))' "$@"
}

# expect NAME CODE PATTERN DIR [SWEEPS]: the scorer exits CODE on DIR and its output matches PATTERN.
expect() {
	local out rc
	out="$(python3 -I "$SCORE" "$4" ${5:+"$5"} 2>&1)"
	rc=$?
	if ((rc == $2)) && grep -qE "$3" <<<"$out"; then ok "$1"; else bad "$1: exit $rc, output: $out"; fi
}

echo "== a complete phase scores, and so does the kind stub's"
full "$WORK/p"
expect "twelve complete cells" 0 "^2 \| triton \| 16 \| 200 \| 0 \| 210600 \| 25600 " "$WORK/p"
full "$WORK/p" stub
expect "twelve stub cells" 0 "\| stub$" "$WORK/p"

echo "== a cell that did not do all its work is refused (exit 2)"
full "$WORK/p"
rm "$WORK/p/round2-vllm-c4.json"
expect "a missing cell" 2 "^2 \| vllm \| 4 \| MISSING" "$WORK/p"
full "$WORK/p"
edit "$WORK/p" round1-triton-c1.json completed 0
edit "$WORK/p" round1-triton-c1.json failed 200
expect "the 2026-12-08 shape: 0 completed, 200 failed" 2 "INCOMPLETE: 0 of 200 completed, 200 failed" "$WORK/p"
full "$WORK/p"
edit "$WORK/p" round2-triton-c16.json failed 1
expect "one failed request" 2 "INCOMPLETE: 200 of 200 completed, 1 failed" "$WORK/p"
full "$WORK/p" stub
edit "$WORK/p" round1-vllm-c1.json completed 199
expect "a stub cell short of its prompts" 2 "INCOMPLETE: 199 of 200" "$WORK/p"

echo "== a cell whose tokens differ from the registered work is refused (exit 3)"
full "$WORK/p"
edit "$WORK/p" round1-triton-c4.json total_output_tokens 25412
expect "output tokens short of 200 x 128" 3 "OUTPUT TOKENS 25412, registered 25600" "$WORK/p"
full "$WORK/p"
edit "$WORK/p" round2-vllm-c1.json total_output_tokens null
expect "a real cell with no output total" 3 "OUTPUT TOKENS None" "$WORK/p"
full "$WORK/p"
edit "$WORK/p" round2-triton-c16.json total_input_tokens 210601
expect "input tokens that differ between the servers" 3 "^2 \| both \| 16 \| INPUT TOKENS DIFFER" "$WORK/p"
full "$WORK/p"
edit "$WORK/p" round1-triton-c4.json total_output_tokens 25412
edit "$WORK/p" round1-vllm-c1.json failed 3
expect "an incomplete cell outranks a token difference" 2 "INCOMPLETE" "$WORK/p"

echo "== the scorer's constants are triton.sh's"
for v in PROMPTS OUTPUT_LEN; do
	sh_v="$(sed -nE "s/^$v=([0-9]+)$/\1/p" hack/eks-serve/gpu-case/triton.sh)"
	py_v="$(sed -nE "s/^$v = ([0-9]+)$/\1/p" "$SCORE")"
	if [[ -n "$sh_v" && "$sh_v" == "$py_v" ]]; then ok "$v is $sh_v in both"; else bad "$v: triton.sh '$sh_v', score_triton.py '$py_v'"; fi
done

echo "== the committed 2026-12-08 archive is refused"
expect "2026-12-08 gpu-case/triton" 2 "INCOMPLETE: 0 of 200" hack/prefix-route/2026-12-08-gpu-case/gpu-case/triton

echo "== sweeps: every sweep's cells are read, and the paired summary follows the table"
# sweeps DIR S: two rounds of S sweeps, Triton 2 ms slower in mean TTFT than vLLM in every cell, and at concurrency 1
# the two servers' generated texts equal in all but one request of the first sweep.
sweeps() {
	rm -rf "$1"
	mkdir -p "$1"
	python3 -I - "$1" "$2" <<'EOF'
import json, sys
d, n = sys.argv[1], int(sys.argv[2])
for r in (1, 2):
    for k in range(1, n + 1):
        for t in ("vllm", "triton"):
            for c in (1, 4, 16):
                j = {"completed": 200, "failed": 0, "num_prompts": 200, "total_input_tokens": 204800,
                     "total_output_tokens": 25600, "p50_ttft_ms": 30.0, "p99_ttft_ms": 60.0, "output_throughput": 900.0,
                     "mean_ttft_ms": 130.0 + (2.0 if t == "triton" else 0.0) + 0.1 * k}
                texts = [f"text {i}" for i in range(200)]
                if t == "triton" and r == 1 and k == 1:
                    texts[7] = "other"
                j["generated_texts"] = texts
                json.dump(j, open(f"{d}/round{r}-s{k}-{t}-c{c}.json", "w"))
EOF
}
sweeps "$WORK/s" 3
expect "three sweeps a round are labelled by sweep" 0 "^2\.s3 \| triton \| 16 \| 200 " "$WORK/s" 3
out="$(python3 -I "$SCORE" "$WORK/s" 3 2>&1)" && rc=0 || rc=$?
if ((rc == 0)) && grep -qE '^1 \| \+2\.00 ms, 95% t interval \+2\.00 to \+2\.00 over 6 sweeps \| \+2\.00 ms, 95% t interval .* over 3 sweeps \| \+2\.00 ms, .* over 3 sweeps \| 1199 of 1200$' <<<"$out"; then
	ok "the summary pairs six sweeps, splits them three and three by order, and counts identical texts at c1"
else
	bad "sweep summary: exit $rc, output: $out"
fi
rm "$WORK/s/round2-s2-vllm-c4.json"
out="$(python3 -I "$SCORE" "$WORK/s" 3 2>&1)" && rc=0 || rc=$?
((rc == 2)) && grep -qE '^2\.s2 \| vllm \| 4 \| MISSING' <<<"$out" && ok "a missing sweep cell is refused (exit 2)" ||
	bad "missing sweep cell: exit $rc, output: $out"
# Read with the default of one sweep, a sweep directory has none of the one-sweep files, so nothing is scored from it.
expect "sweep files read as one sweep are all missing" 2 "^1 \| vllm \| 1 \| MISSING" "$WORK/s"

echo
if ((failures)); then
	echo "check-triton-score: $failures failure(s)" >&2
	exit 1
fi
echo "check-triton-score: every check passed"
