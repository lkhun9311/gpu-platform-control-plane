#!/usr/bin/env bash
# Checks that a paid runner collects only its own run's records, against the offline aws of the lifecycle harness.
#
#   bash hack/test/check-run-collects-only-its-own.sh
#
# Three runners named their S3 prefix after the run directory alone and accepted a directory that existed.
# A second run into it found the first run's completion marker, downloaded the first run's results as its own
# and terminated the instance it had just paid for.
set -uo pipefail
cd "$(dirname "$0")/../.." || exit 1
fails=0
ok() { echo "ok: $*"; }
bad() { echo "FAIL: $*"; fails=$((fails + 1)); }
STUBS="$PWD/hack/test/spot-lifecycle/bin"
[[ -x "$STUBS/aws" && -x "$STUBS/sleep" ]] || { echo "FAIL: the offline stubs are missing, and this test never runs a runner against the real aws"; exit 1; }
W=$(mktemp -d) && [[ -n "$W" ]] || { echo "FAIL: no scratch directory"; exit 1; }
trap 'rm -rf "$W"' EXIT

# --- the two helpers by themselves
(
  . hack/lib/spot-run.sh
  mkdir -p "$W/empty" "$W/held"; echo x >"$W/held/results.json"
  a=$(spot_run_scope "$W/empty") && b=$(spot_run_scope "$W/new-one") || { echo "FAIL: an empty or a new OUT was refused"; exit 1; }
  [[ "$a" =~ ^[0-9a-f]{8}$ && "$b" =~ ^[0-9a-f]{8}$ && "$a" != "$b" ]] || { echo "FAIL: two scopes drew [$a] and [$b]"; exit 1; }
  out=$(spot_run_scope "$W/held" 2>&1) && { echo "FAIL: an OUT that holds a file was accepted: $out"; exit 1; }
  [[ "$out" == *"already holds files"* ]] || { echo "FAIL: the refusal does not say why: $out"; exit 1; }
  out=$(RUN_NONCE=deadbeef spot_run_scope "$W/env") || exit 1
  [[ "$out" != deadbeef ]] || { echo "FAIL: a nonce from the environment was taken"; exit 1; }
  spot_run_scope "$W/a name; id" >/dev/null 2>&1 && { echo "FAIL: an OUT whose name carries shell characters was accepted"; exit 1; }
  spot_run_scope "$W/run-RUN_NONCE_PLACEHOLDER" >/dev/null 2>&1 && { echo "FAIL: an OUT whose name holds a placeholder was accepted"; exit 1; }
  mkdir -p "$W/closed"; ls() { return 2; }
  out=$(spot_run_scope "$W/closed" 2>&1) && { echo "FAIL: an OUT that cannot be listed was taken for an empty one"; exit 1; }
  unset -f ls
  [[ "$out" == *"cannot be listed"* && ! -e "$W/closed/.run-claim" ]] || { echo "FAIL: the unlistable OUT: $out"; exit 1; }
  # Two runs that both saw the directory empty: the second finds the first one's claim and nothing else.
  [[ "$(cat "$W/empty/.run-claim")" == "$a" ]] || { echo "FAIL: the claim does not hold the run's nonce"; exit 1; }
  mkdir -p "$W/raced"; ls() { :; }
  c=$(spot_run_scope "$W/raced") || { echo "FAIL: the first of two racing runs was refused"; exit 1; }
  d=$(spot_run_scope "$W/raced" 2>&1) && { echo "FAIL: two runs claimed one directory: $c and $d"; exit 1; }
  unset -f ls
  [[ "$d" == *"claimed by another run"* ]] || { echo "FAIL: the lost race is not named: $d"; exit 1; }
  aws() { case "$*" in *"/ours/DONE -") echo "$a" ;; *"/theirs/DONE -") echo done ;; *"/empty/DONE -") : ;; *) return 1 ;; esac; }
  spot_marker_is_ours b ours/DONE "$a" || { echo "FAIL: this run's own marker was refused"; exit 1; }
  spot_marker_is_ours b theirs/DONE "$a" 2>/dev/null && { echo "FAIL: a marker with another body was accepted"; exit 1; }
  spot_marker_is_ours b empty/DONE "$a" 2>/dev/null && { echo "FAIL: an empty marker was accepted"; exit 1; }
  spot_marker_is_ours b empty/DONE "" 2>/dev/null && { echo "FAIL: an empty marker matched an empty nonce"; exit 1; }
  spot_marker_is_ours b gone/DONE "$a" 2>/dev/null && { echo "FAIL: a marker that could not be read was accepted"; exit 1; }
  exit 0
) && ok "the scope refuses a directory that holds files, draws its own nonce each time, and the marker check accepts only this run's body" || fails=$((fails + 1))

# run LABEL OUT [STUB settings...]: one runner start against the offline aws, as the lifecycle harness starts it.
run() {
  local label="$1" out="$2"; shift 2
  mkdir -p "$W/$label/awscache"
  printf '{"Credentials":{"Expiration":"%s","AccountId":"111122223333"}}\n' "$(date -u -d '+12 hours' +%Y-%m-%dT%H:%M:%SZ)" >"$W/$label/awscache/stub.json"
  : >"$W/$label/transcript.txt"
  env -i HOME="$HOME" TMPDIR="${TMPDIR:-/tmp}" PATH="$STUBS:$PATH" SESSION_CONFIRM=yes OUT="$out" AWS_REGION=ap-northeast-2 BUCKET=stub-bucket \
    STUB_STATE="$W/$label/state" STUB_TRANSCRIPT="$W/$label/transcript.txt" STUB_OUT="$out" AWS_CLI_CACHE_DIR="$W/$label/awscache" \
    LAB_ACCOUNT=111122223333 GPUAAS_LAB_ENV="$W/no-lab.env" REQUIRE_CLEAN_TREE=0 STUB_BUCKET_EXISTS=1 STUB_PROFILE_EXISTS=1 "$@" \
    timeout 600 bash "$RUNNER" >"$W/$label/stdout.txt" 2>"$W/$label/stderr.txt"
}

# A run into the checkout writes its own claim there, and that file must not make a clean tree read as a dirty one.
git clone -q --no-hardlinks . "$W/clone" 2>/dev/null
cp hack/queuelab-gpu-session.sh hack/lib/spot-run.sh "$W/clone/" && mv "$W/clone/queuelab-gpu-session.sh" "$W/clone/hack/" && mv "$W/clone/spot-run.sh" "$W/clone/hack/lib/"
git -C "$W/clone" -c user.name=t -c user.email=t@t commit -qam "the scripts under test" >/dev/null 2>&1
(cd "$W/clone" && RUNNER=hack/queuelab-gpu-session.sh && run inside "results-here" REQUIRE_CLEAN_TREE=1 STUB_DONE_AFTER=1)
if [[ -e "$W/clone/results-here/.run-claim" ]] && grep -q 'working tree clean' "$W/inside/stdout.txt"; then
  ok "a run whose OUT is a new folder of the checkout still finds the tree clean"
else
  bad "a run into the checkout: $(tail -n 1 "$W/inside/stderr.txt" | cut -c1-200)"
fi

for RUNNER in hack/m5b-scheduler-microtest.sh hack/m5b-price-of-protection.sh hack/queuelab-gpu-session.sh; do
  n=$(basename "$RUNNER" .sh)
  # Run 1 finishes, and run 2 is started into the directory run 1 filled.
  run "$n-1" "$W/$n/same" STUB_DONE_AFTER=2 STUB_PRESENT_KEYS="results.json log.txt stderr.txt evidence.tgz run.json session.tgz commit.txt"; rc1=$?
  left=$(find "$W/$n/same" -type f 2>/dev/null | wc -l)
  [[ "$left" -gt 0 ]] && ok "$n: the first run left $left file(s) in its directory (exit $rc1)" || bad "$n: the first run left nothing in OUT, so the second run below proves nothing"
  run "$n-2" "$W/$n/same" STUB_DONE_PRESENT_AT_START=1 STUB_PRESENT_KEYS="results.json log.txt stderr.txt"; rc2=$?
  if [[ $rc2 != 0 && ! -s "$W/$n-2/transcript.txt" ]] && grep -q "already holds files" "$W/$n-2/stderr.txt"; then
    ok "$n: a second run into the same directory is refused before any AWS call"
  else
    bad "$n: the second run exited $rc2 after $(wc -l <"$W/$n-2/transcript.txt") AWS call(s): $(tail -n 2 "$W/$n-2/stderr.txt")"
  fi
  # Two runs into two new directories of one name must not share a prefix.
  p1=$(grep -m1 '^PREFIX=' "$W/$n/same/user-data.sh" 2>/dev/null)
  run "$n-3" "$W/$n/other/same" STUB_DONE_AFTER=2 STUB_DONE_NONCE=deadbeef STUB_PRESENT_KEYS="results.json log.txt stderr.txt evidence.tgz run.json session.tgz commit.txt"; rc3=$?
  p3=$(grep -m1 '^PREFIX=' "$W/$n/other/same/user-data.sh" 2>/dev/null)
  [[ "$p1" =~ ^PREFIX=\"same-[0-9a-f]{8}\"$ && "$p3" =~ ^PREFIX=\"same-[0-9a-f]{8}\"$ && "$p1" != "$p3" ]] &&
    ok "$n: two runs into directories of one name write under two prefixes" || bad "$n: the prefixes of two runs are [$p1] and [$p3]"
  nonce=${p3#PREFIX=\"same-}; nonce=${nonce%\"}
  grep -qF "echo \"$nonce\" > /tmp/DONE" "$W/$n/other/same/user-data.sh" 2>/dev/null &&
    ok "$n: the instance writes the run's nonce into its completion marker" || bad "$n: the payload does not write the nonce $nonce into the marker"
  # That third run met a marker whose body is another run's.
  got=$(grep -cE '^aws s3 cp s3://stub-bucket/same-[0-9a-f]{8}/[a-z]' "$W/$n-3/transcript.txt")
  if [[ $rc3 != 0 && "$got" == 0 ]] && grep -q "is not this run's" "$W/$n-3/stderr.txt" && grep -q "terminate-instances" "$W/$n-3/transcript.txt"; then
    ok "$n: a marker with another run's body is refused, nothing is downloaded and the instance is still terminated"
  else
    bad "$n: with another run's marker the runner exited $rc3 and downloaded $got object(s): $(tail -n 2 "$W/$n-3/stderr.txt")"
  fi
done

[[ $fails == 0 ]] || { echo "$fails check(s) failed"; exit 1; }
echo "all checks passed"
