#!/usr/bin/env bash
# Compares the offline replay of the streaming burn alerts (internal/sloledger) with promtool, on the rules of
# config/prometheus/gateway_slo_rules.yaml and on every evaluation step.
#
# go test alone skips the comparison when it finds no promtool, and a skip is not a pass.
# This script fails instead, and it fails too when the two tests did not report a pass by name.
set -euo pipefail
cd "$(dirname "$0")/.."

PROMTOOL="${PROMTOOL:-./bin/promtool}"
command -v "$PROMTOOL" >/dev/null 2>&1 || [ -x "$PROMTOOL" ] || {
  echo "promtool not found. Set PROMTOOL=/path/to/promtool" >&2
  exit 1
}
PROMTOOL="$(realpath "$(command -v "$PROMTOOL")")"
export PROMTOOL SLOLEDGER_REQUIRE_PROMTOOL=1

log="$(mktemp)"
trap 'rm -f "$log"' EXIT
if ! go test ./internal/sloledger/ -count=1 -v -run 'TestAnOutageOfCutStreamsFiresAndRecoversWhenTheRulesSay|TestTheReplayAgreesWithPromtoolOnRandomTraffic' >"$log" 2>&1; then
  tail -n 60 "$log" >&2
  echo "the replay and promtool disagree, or the comparison could not run" >&2
  exit 1
fi
for name in TestAnOutageOfCutStreamsFiresAndRecoversWhenTheRulesSay TestTheReplayAgreesWithPromtoolOnRandomTraffic; do
  if ! grep -q -- "--- PASS: $name " "$log"; then
    tail -n 60 "$log" >&2
    echo "$name did not report a pass" >&2
    exit 1
  fi
done
echo "the replay agrees with $("$PROMTOOL" --version 2>&1 | head -n 1) on every step"
