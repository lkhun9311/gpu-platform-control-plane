#!/bin/bash
# sglang#51541 GPU run 6 as a kit for hack/gpu-kit-session.sh: run 5's allocation-pressure replay on a decode pool B fits in.
#
# The session runs this as root with OUT set, on one g5 A10G Spot instance, and stops it at LaunchTime plus its harness end.
# This file only frames runner.sh step 6, which is run 5's harness (state.sh, workload.py, the overlay and the manifests) unchanged
# except for the step itself and state.sh's decode stop mark.
# Run 5's cycles took about 570 s of setup, 375 s without a reference and 486 s with one, so three calibration cycles and three rounds end near 4,275 s.
# The runner's own harness end is the session's, less MARGIN_S, so the last cycle stops and the verdict is written before the session cuts the kit.
set -u
K=$(cd "$(dirname "$0")" && pwd)
: "${OUT:?OUT is not set}"
# The session's harness end from LaunchTime on a one-GPU type (300 s of bring-up plus its 4,500 s kit), which hack/gpu-kit-session.sh --print-schedule prints.
SESSION_HARNESS_END_S=4800
MARGIN_S=90
mkdir -p "$OUT"
L=$(sed -n 's/^launch_time_epoch=//p' "$OUT/../instance-provenance.txt" 2>/dev/null | head -n 1)
if [[ "$L" =~ ^[0-9]+$ ]]; then
  HE=$(( L + SESSION_HARNESS_END_S - MARGIN_S ))
else
  # Without LaunchTime the kit counts from its own start, which comes at most the bring-up phase (300 s) after LaunchTime.
  HE=$(( $(date +%s) + SESSION_HARNESS_END_S - 300 - MARGIN_S ))
fi
{
  echo "kit_start=$(date -u +%Y-%m-%dT%H:%M:%SZ)"
  echo "launch_time_epoch=${L:-unread}"
  echo "runner_harness_end_epoch=$HE"
  echo "runner_harness_end=$(date -u -d "@$HE" +%Y-%m-%dT%H:%M:%SZ)"
  ( cd "$K" && find . -type f | LC_ALL=C sort | xargs -d '\n' sha256sum ) | sha256sum | sed 's/^/kit_tree_sha256=/'
  docker --version
  nvidia-smi --query-gpu=name,driver_version,memory.total --format=csv,noheader
} > "$OUT/kit-provenance.txt" 2>&1
bash "$K/runner.sh" "$K" "$OUT/sweep" "$HE" 6 > "$OUT/runner.log" 2>&1
runner_rc=$?
echo "runner_rc=$runner_rc" >> "$OUT/kit-provenance.txt"
python3.12 "$K/verdict6.py" "$OUT/sweep" > "$OUT/verdict6.txt" 2>&1
echo "verdict_rc=$?" >> "$OUT/kit-provenance.txt"
cat "$OUT/verdict6.txt"
exit "$runner_rc"
