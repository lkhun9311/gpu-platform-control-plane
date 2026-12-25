#!/usr/bin/env bash
# Checks that the monitoring gate can fail: each of its checks is given one broken input in a copy of the tree.
#
#   PROMTOOL=bin/promtool bash hack/test/check-monitoring-gate.sh
#
# Three monitoring checks existed and no Makefile target or workflow ran them.
# Wiring them in is half of it; a wired check that passes on a broken rule would be the same gap with a green mark.
set -uo pipefail
cd "$(dirname "$0")/../.." || exit 1
fails=0
ok() { echo "ok: $*"; }
bad() { echo "FAIL: $*"; fails=$((fails + 1)); }
PROMTOOL=${PROMTOOL:-./bin/promtool}
# Not skipped when promtool is absent: a gate that passes without its tool has checked nothing.
PROMTOOL=$(realpath "$(command -v "$PROMTOOL")" 2>/dev/null) && [[ -x "$PROMTOOL" ]] || { echo "FAIL: promtool not found; set PROMTOOL=/path/to/promtool or run make promtool"; exit 1; }
export PROMTOOL
# A DASH or PROM left in the environment would point the checks below at another file or at a running Prometheus.
unset DASH PROM
W=$(mktemp -d) && [[ -n "$W" ]] || { echo "FAIL: no scratch directory"; exit 1; }
trap 'rm -rf "$W"' EXIT

# The target runs the three checks, and the validation target reaches it.
plan=$(make -n monitoring 2>&1)
for c in check-gpu-monitoring.sh check-dashboard.sh check-prometheus-rules.sh check-gateway-monitoring.sh; do
  grep -q "hack/$c" <<<"$plan" && ok "make monitoring runs hack/$c" || bad "make monitoring does not run hack/$c"
done
# Read whole into a variable: grep -q would close the pipe at its first match and make would die of it under pipefail.
whole=$(make -n infra-validate 2>/dev/null)
grep -q "hack/check-gpu-monitoring.sh" <<<"$whole" && ok "make infra-validate reaches the monitoring target" || bad "make infra-validate does not run the monitoring checks"
grep -q 'DASH=config/prometheus/operator_dashboard.json .*hack/check-dashboard.sh' <<<"$plan" && ok "the dashboard check is told which dashboard to read" || bad "the dashboard check can inherit DASH and read another dashboard"
grep -q 'env -u PROM ' <<<"$plan" && ok "the rules check is run with PROM cleared, so the gate asks no running Prometheus" || bad "the rules check can inherit PROM and ask a running Prometheus"

# copy NAME: a copy of what the checks read, to break one thing in.
copy() {
  mkdir -p "$W/$1"
  git ls-files -z --cached --others --exclude-standard -- hack/check-gpu-monitoring.sh hack/check-dashboard.sh hack/check-prometheus-rules.sh \
    hack/check-gateway-monitoring.sh config/prometheus internal/controller/metrics.go 'internal/gateway/*.go' | xargs -0 cp --parents -t "$W/$1"
}
copy clean
for c in check-gpu-monitoring.sh check-dashboard.sh check-prometheus-rules.sh; do
  (cd "$W/clean" && env -u PROM bash "hack/$c") >"$W/out" 2>&1 && ok "$c passes on an unchanged copy" || bad "$c fails on an unchanged copy, so the failures below prove nothing: $(tail -n 2 "$W/out" | tr '\n' ' ')"
done

# An expression in gpu_rules.yaml that is not PromQL.
copy rule
python3 - "$W/rule/config/prometheus/gpu_rules.yaml" <<'PY'
import re, sys
p = sys.argv[1]
s = open(p).read()
t, n = re.subn(r"(\n\s+expr: \|\n\s+)(\S)", r"\1sum by ( \2", s, count=1)
assert n == 1, "no block expression found to break"
open(p, "w").write(t)
PY
(cd "$W/rule" && bash hack/check-gpu-monitoring.sh) >"$W/out" 2>&1 && bad "check-gpu-monitoring.sh passes with an invalid expression in gpu_rules.yaml" || ok "check-gpu-monitoring.sh fails on an invalid expression in gpu_rules.yaml"
(cd "$W/rule" && env -u PROM bash hack/check-prometheus-rules.sh) >"$W/out" 2>&1 && bad "check-prometheus-rules.sh passes with an invalid expression in gpu_rules.yaml" || ok "check-prometheus-rules.sh fails on the same expression"

# A dashboard query for a metric the source does not export.
copy dash
python3 - "$W/dash/config/prometheus/operator_dashboard.json" <<'PY'
import re, sys
p = sys.argv[1]
s = open(p).read()
t, n = re.subn(r"gpuplatform_([a-z_]+)", r"gpuplatform_renamed_\1", s, count=1)
assert n == 1, "no operator metric found to rename"
open(p, "w").write(t)
PY
(cd "$W/dash" && bash hack/check-dashboard.sh) >"$W/out" 2>&1 && bad "check-dashboard.sh passes with a metric the source does not export" || ok "check-dashboard.sh fails on a metric the source does not export"

# A rule test whose expectation no longer holds.
# The file stays a valid rule test: promtool decodes it strictly, and an unknown field would be refused before any rule ran.
copy unit
python3 - "$W/unit/config/prometheus/gpu_rules_test.yaml" <<'PY'
import sys
import yaml
p = sys.argv[1]
doc = yaml.safe_load(open(p))
emptied = 0
for test in doc["tests"]:
    for case in test.get("alert_rule_test", []):
        if case.get("exp_alerts") and not emptied:
            case["exp_alerts"] = []
            emptied += 1
assert emptied == 1, "no firing expectation found to empty"
yaml.safe_dump(doc, open(p, "w"), sort_keys=False)
PY
if (cd "$W/unit" && bash hack/check-gpu-monitoring.sh) >"$W/out" 2>&1; then
  bad "check-gpu-monitoring.sh passes with a rule test that expects no alert where one fires"
elif grep -q 'exp:\[' "$W/out" && grep -q 'got:\[' "$W/out"; then
  ok "check-gpu-monitoring.sh fails when a rule test expects no alert where one fires, and promtool names the difference"
else
  bad "check-gpu-monitoring.sh failed on the emptied expectation for another reason: $(tail -n 3 "$W/out" | tr '\n' ' ')"
fi
# The gateway check reads two rule files in one loop, so the second one is broken here: a loop that stopped at the first would pass.
copy slo
python3 - "$W/slo/config/prometheus/gateway_slo_rules.yaml" <<'PY'
import sys
p = sys.argv[1]
s = open(p).read()
t = s.replace("cut_after_content|cut_before_content|", "")
assert t != s, "no lost-stream selector found to break"
open(p, "w").write(t)
PY
(cd "$W/clean" && bash hack/check-gateway-monitoring.sh) >"$W/out" 2>&1 && ok "check-gateway-monitoring.sh passes on an unchanged copy" || bad "check-gateway-monitoring.sh fails on an unchanged copy: $(tail -n 2 "$W/out" | tr '\n' ' ')"
if (cd "$W/slo" && bash hack/check-gateway-monitoring.sh) >"$W/out" 2>&1; then
  bad "check-gateway-monitoring.sh passes with cut streams left out of the objective"
elif grep -q 'GatewayStreamLossBurnFast' "$W/out"; then
  ok "check-gateway-monitoring.sh fails when cut streams are left out of the objective, and names the alert that went quiet"
else
  bad "check-gateway-monitoring.sh failed on the cut-stream selector for another reason: $(tail -n 3 "$W/out" | tr '\n' ' ')"
fi
# The same holds for the two cases above: the failure must be promtool's or the dashboard check's own, not a broken copy.
grep -q "gpuplatform_renamed_" <(cd "$W/dash" && bash hack/check-dashboard.sh 2>&1) && ok "the dashboard check names the metric it does not find" || bad "the dashboard check failed without naming the renamed metric"

[[ $fails == 0 ]] || { echo "$fails check(s) failed"; exit 1; }
echo "all checks passed"
