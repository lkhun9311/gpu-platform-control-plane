#!/usr/bin/env bash
#
# Scan published end-to-end evidence with the repository's own gitleaks rules, in the image the secret-scan workflow pins.
#
#   bash hack/e2e-kind/scan-evidence.sh [DIR ...]     each DIR, or every run under hack/e2e-kind/runs/ when none is given
#   bash hack/e2e-kind/scan-evidence.sh --self-test   a planted key must be reported, or the scan proves nothing
#
# Exits 0 only when every directory was scanned and none has a finding.
# The run records must never hold a key, a key's hash or a key's prefix; this is the gate that says so before a commit.
set -uo pipefail
cd "$(dirname "$0")/../.." || exit 1
# The shared workstation's scans are kept on CPUs 16-31; a CI runner has fewer CPUs, so it runs unconfined.
if [ -z "${CPUSET+x}" ]; then
  if [ "$(nproc)" -ge 32 ]; then CPUSET=16-31; else CPUSET=""; fi
fi
# The same image and digest as .github/workflows/secret-scan.yml, so this scan and CI's read the same rules.
IMAGE=ghcr.io/gitleaks/gitleaks:v8.30.1@sha256:c00b6bd0aeb3071cbcb79009cb16a60dd9e0a7c60e2be9ab65d25e6bc8abbb7f
grep -qF "$IMAGE" .github/workflows/secret-scan.yml || { echo "the gitleaks image here is not the one secret-scan.yml pins" >&2; exit 2; }
command -v docker >/dev/null || { echo "docker is needed to run gitleaks" >&2; exit 2; }

scan() {
  docker run --rm ${CPUSET:+--cpuset-cpus "$CPUSET"} -v "$(realpath "$1"):/scan:ro" -v "$PWD/.gitleaks.toml:/cfg.toml:ro" \
    "$IMAGE" dir /scan --config /cfg.toml --redact --no-banner --exit-code 1
}

if [ "${1:-}" = --self-test ]; then
  d=$(mktemp -d)
  trap 'rm -rf "$d"' EXIT
  mkdir -p "$d/run"
  # A token in the shape gitleaks' generic rule looks for, joined here so that no key-shaped literal is committed; it
  # opens nothing.
  # It is the same every time: the rule passes over a token that happens to hold a common word, and a random one did in
  # 26 of 2000.
  tok=$(printf %s Zq7Xk2Vj 9Wb4Hr6T d3Ng8Pf5 Lc0Ym1Rw)
  printf '{\n  "api_key": "%s"\n}\n' "$tok" > "$d/run/run.json"
  if scan "$d/run" > "$d/out" 2>&1; then
    echo "self-test FAILED: a planted key was not reported"
    exit 1
  fi
  grep -q 'leaks found: 1' "$d/out" || { echo "self-test FAILED: the scan did not end on the planted finding"; tail -3 "$d/out"; exit 1; }
  echo "self-test ok: a planted key was reported"
  exit 0
fi

if [ "$#" = 0 ]; then
  set -- hack/e2e-kind/runs/*/
fi
fails=0
for d in "$@"; do
  [ -d "$d" ] || { echo "FAIL $d: not a directory"; fails=$((fails + 1)); continue; }
  if out=$(scan "$d" 2>&1); then
    echo "ok   $d"
  else
    echo "FAIL $d"
    echo "$out" | grep -E 'File:|RuleID:|leaks found' | head -20
    fails=$((fails + 1))
  fi
done
[ "$fails" = 0 ]
