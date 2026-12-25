#!/usr/bin/env bash
# Validates the gateway's rule files, gateway_rules.yaml and gateway_slo_rules.yaml, with promtool.
#
#   1. the rule groups parse and type-check                                   (promtool check rules)
#   2. the alerts fire, hold and resolve on the input they are for            (promtool test rules, <file>_test.yaml)
#
# It is hack/check-gpu-monitoring.sh for the gateway's rules, run the same way.
set -euo pipefail
cd "$(dirname "$0")/.."

PROMTOOL="${PROMTOOL:-./bin/promtool}"
command -v "$PROMTOOL" >/dev/null 2>&1 || [ -x "$PROMTOOL" ] || {
  echo "promtool not found. Set PROMTOOL=/path/to/promtool" >&2
  exit 1
}
# Resolved now, because step 2 runs from the temporary directory, where a relative path names nothing.
PROMTOOL="$(realpath "$(command -v "$PROMTOOL")")"

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

for name in gateway_rules gateway_slo_rules; do
  # promtool reads plain rule groups; a PrometheusRule wraps them in spec.groups.
  python3 - "config/prometheus/$name.yaml" "$tmp/$name.groups.yaml" <<'PY'
import json, sys, yaml

doc = yaml.safe_load(open(sys.argv[1]))
groups = doc["spec"]["groups"]
if not groups:
    sys.exit(sys.argv[1] + " declares no rule groups")
json.dump({"groups": groups}, open(sys.argv[2], "w"))
PY
  cp "config/prometheus/${name}_test.yaml" "$tmp/"

  echo "1. promtool check rules, $name"
  "$PROMTOOL" check rules "$tmp/$name.groups.yaml"

  echo "2. promtool test rules, $name"
  (cd "$tmp" && "$PROMTOOL" test rules "${name}_test.yaml")
done

echo "gateway monitoring checks passed"
