#!/usr/bin/env bash
#
# Scores an archived observe session again from its rows, and compares every verdict with the archived one byte for byte.
#
#   bash hack/eks-serve/observe-study/rescore.sh hack/eks-serve/observe-study/runs/<session>
#
# The scorers read plain JSON lines and the archive keeps them gzipped, so the rows are unpacked into a scratch copy.
# The archived verdicts are deleted from that copy first, so a scorer that wrote nothing cannot pass as one that agreed.
set -euo pipefail
cd "$(dirname "$0")/../../.."
run="${1:?the archived session directory}/observe-study"
[[ -d "$run/ladder/holds" && -d "$run/timeline" ]] || { echo "no observe evidence in $run" >&2; exit 2; }
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
cp -r "$run/ladder" "$run/timeline" "$work/"
find "$work" -name '*.gz' -exec gunzip {} +
find "$work" \( -name verdict.json -o -name report.json -o -name report.txt -o -name timeline.json -o -name score.txt \) -delete

contract=experiments/gateway-sustained-capacity/contract.json
ladder=experiments/gateway-sustained-capacity/ladder.py
for d in "$work"/ladder/holds/*/; do python3 -I "$ladder" hold "$contract" "${d%/}"; done
for d in "$work"/ladder/cycles/*/; do python3 -I "$ladder" cycle "$contract" "${d%/}"; done
python3 -I "$ladder" report "$contract" "$work/ladder" | tee "$work/ladder/report.txt"
python3 -I experiments/gpu-observability-timeline/timeline.py score "$contract" "$work/timeline" | tee "$work/timeline/score.txt"

n=0
while read -r f; do
  cmp "$run/$f" "$work/$f" || { echo "FAIL: $f differs from the archive" >&2; exit 1; }
  n=$((n + 1))
done < <(cd "$run" && find ladder timeline \( -name verdict.json -o -name report.json -o -name report.txt -o -name timeline.json -o -name score.txt \))
((n > 0)) || { echo "FAIL: the archive holds no verdict to compare" >&2; exit 1; }
echo "ok: $n verdict files reproduced byte for byte"
