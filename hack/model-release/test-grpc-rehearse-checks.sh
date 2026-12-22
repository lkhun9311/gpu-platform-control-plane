#!/usr/bin/env bash
# Checks two of grpc-rehearse-kind.sh's own guards by running its lines with stubs in place of the cluster and the API.
# A work directory that could not be made stops the run before any path is built from it.
# A rollback stream that ends READY at a generation other than the one the rollback answered fails the run.
# Nothing touches a cluster.
set -u
S=${1:-$(dirname "$0")/grpc-rehearse-kind.sh}
fail=0
work=$(mktemp -d) && [ -d "$work" ] || { echo "FAIL: cannot make a scratch folder"; exit 1; }
trap 'rm -rf "$work"' EXIT

# 1. The script's lines from the work directory's creation to the kubeconfig path built from it.
setup=$(awk '/^WORK=/{p=1} p{print} /^KCFG=/{p=0}' "$S")
grep -q '^KCFG=' <<<"$setup" || { echo "FAIL: the WORK and KCFG lines were not found in $S"; exit 1; }
out=$(LOG=/dev/null bash -uo pipefail -c '
mktemp() { return 1; }
'"$setup"'
echo "went on with KCFG=$KCFG"
' 2>/dev/null)
rc=$?
if [ "$rc" != 0 ] && [ -z "$out" ]; then
  echo "ok: a work directory that cannot be made stops the run before a path is built from it"
else
  echo "FAIL: mktemp case: exit $rc, ${out:-no output}"
  fail=1
fi

# 2. The script's own rollback check, with the CLI and the cluster reads stubbed.
check=$(awk '/^step "7\. /{p=1} p{print} /^record rollback_ready_at_generation/{p=0}' "$S")
grep -q '^record rollback_ready_at_generation' <<<"$check" \
  || { echo "FAIL: the rollback check was not found in $S"; exit 1; }
# rollback_with ANSWERED FOLLOWED: runs the check with a rollback that answered generation ANSWERED and a stream whose
# last message is READY at FOLLOWED, and prints what the run recorded or why it died.
rollback_with() {
  local d
  d=$(mktemp -d -p "$work") && [ -d "$d" ] || { echo "FAIL: cannot make a case folder"; exit 1; }
  mkdir "$d/rec" "$d/work"
  REC=$d/rec WORK=$d/work bash -uo pipefail -c '
R1="stub://profile/r1"
G2=3
RNS=ns NAME=chat WRITER=w WRITER_PW=p
step() { :; }
log() { :; }
die() { echo "died: $*"; exit 1; }
record() { echo "recorded $1=$2"; }
matches() { return 0; }
consistent() { return 0; }
rendered() { return 0; }
states() { echo "[]"; }
infd() { echo "{}"; }
cli() {
  printf "{\"generation\": %s, \"uid\": \"u\", \"current\": {\"storageUri\": \"%s\"}}\n" '"$1"' "$R1"
  printf "{\"state\": \"ROLLOUT_STATE_READY\", \"observedGeneration\": %s}\n" '"$2"'
}
echo "{\"uid\": \"u\"}" > "$REC/release.json"
'"$check"'
' 2>&1
}
out=$(rollback_with 4 5)
if grep -q "^died: rollback stream ended off its generation" <<<"$out" && ! grep -q 'recorded rollback_ready_at_generation' <<<"$out"; then
  echo "ok: a rollback stream that ends at another generation fails the run"
else
  echo "FAIL: off-generation case: $(tr '\n' ';' <<<"$out")"
  fail=1
fi
# The same check passes a stream that ends at the answered generation, so the refusal above is the generation's.
out=$(rollback_with 4 4)
if grep -q 'recorded rollback_ready_at_generation=4' <<<"$out"; then
  echo "ok: a rollback stream that ends at its own generation passes"
else
  echo "FAIL: on-generation case: $(tr '\n' ';' <<<"$out")"
  fail=1
fi
exit $fail
