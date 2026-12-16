#!/usr/bin/env bash
# Checks claim-volume release behavior with an AWS stub so no cloud or cluster is contacted.
set -uo pipefail
REPO=$(cd "$(dirname "$0")/../.." && pwd)
TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT
mkdir -p "$TMP/bin"
cat >"$TMP/bin/aws" <<'EOF'
#!/usr/bin/env bash
if [[ " $* " == *" --volume-ids "* ]]; then
  if [[ "${AWS_VOLUME_MODE:-}" == missing ]]; then
    echo 'An error occurred (InvalidVolume.NotFound) when calling the DescribeVolumes operation' >&2
    exit 255
  fi
  printf '%s\n' "${AWS_VOLUME_STATE:-available}"
  exit 0
fi
if [[ "${AWS_SCAN_MODE:-}" == fail ]]; then
  echo 'An error occurred (UnauthorizedOperation) when calling the DescribeVolumes operation' >&2
  exit 255
fi
printf '%s' "${AWS_SCAN_OUTPUT:-}"
EOF
chmod +x "$TMP/bin/aws"
PATH="$TMP/bin:$PATH"
REGION=ap-northeast-2
OK_MESSAGES=""
BAD_MESSAGES=""
ok() { OK_MESSAGES="${OK_MESSAGES}${OK_MESSAGES:+|}$*"; }
bad() { BAD_MESSAGES="${BAD_MESSAGES}${BAD_MESSAGES:+|}$*"; }
log() { :; }
kc() { echo "kc must not be called by this test" >&2; return 99; }
# shellcheck source=hack/lib/claim-volumes.sh
. "$REPO/hack/lib/claim-volumes.sh"

fail=0
pass() { echo "PASS: $*"; }
fail_case() { echo "FAIL: $*"; fail=1; }
prepare() {
  CASE_DIR="$TMP/$1"
  mkdir -p "$CASE_DIR"
  : >"$CASE_DIR/clear.log"
  : >"$CASE_DIR/volumes.txt.raw"
  : >"$CASE_DIR/volumes-deleted.tsv"
  OK_MESSAGES=""
  BAD_MESSAGES=""
  AWS_SCAN_OUTPUT=""
  AWS_SCAN_MODE=""
  AWS_VOLUME_MODE=""
  AWS_VOLUME_STATE=""
  export AWS_SCAN_OUTPUT AWS_SCAN_MODE AWS_VOLUME_MODE AWS_VOLUME_STATE
}

prepare not-expected-empty
rc=0
release_claim_volumes boundary "$CASE_DIR" 2026-12-13T00:00:00 not-expected serve-a train-a || rc=$?
if [[ "$rc" == 0 && "$OK_MESSAGES" == *"no claim was created in serve-a train-a and the CSI tag scan found none"* && -z "$BAD_MESSAGES" ]]; then
  pass "not expected plus an empty record succeeds and calls ok"
else
  fail_case "not expected plus an empty record returned $rc with ok='$OK_MESSAGES' bad='$BAD_MESSAGES'"
fi

prepare not-expected-scan-failed
AWS_SCAN_MODE=fail
export AWS_SCAN_MODE
rc=0
release_claim_volumes boundary "$CASE_DIR" 2026-12-13T00:00:00 not-expected serve-a || rc=$?
if [[ "$rc" == 1 && "$BAD_MESSAGES" == *"the CSI tag scan for serve-a failed, so no leftover volume can be ruled out"* ]]; then
  pass "not expected plus a failed CSI tag scan fails and calls bad"
else
  fail_case "not expected plus a failed CSI tag scan returned $rc with ok='$OK_MESSAGES' bad='$BAD_MESSAGES'"
fi

prepare expected-empty
rc=0
release_claim_volumes boundary "$CASE_DIR" 2026-12-13T00:00:00 expected serve-a train-a || rc=$?
if [[ "$rc" == 1 && "$BAD_MESSAGES" == *"no volume of the claim"* ]]; then
  pass "expected plus an empty record fails and calls bad"
else
  fail_case "expected plus an empty record returned $rc with ok='$OK_MESSAGES' bad='$BAD_MESSAGES'"
fi

prepare not-expected-tagged
AWS_SCAN_OUTPUT=$'vol-abc123\t2026-12-13T00:00:01\n'
AWS_VOLUME_MODE=missing
export AWS_SCAN_OUTPUT AWS_VOLUME_MODE
rc=0
release_claim_volumes boundary "$CASE_DIR" 2026-12-13T00:00:00 not-expected serve-a || rc=$?
if [[ "$rc" == 0 && "$OK_MESSAGES" == *"volume vol-abc123"* && -z "$BAD_MESSAGES" ]]; then
  pass "not expected plus a tagged volume waits until InvalidVolume.NotFound"
else
  fail_case "not expected plus a tagged volume returned $rc with ok='$OK_MESSAGES' bad='$BAD_MESSAGES'"
fi

if [[ "$fail" != 0 ]]; then
  echo "check-claim-volumes: FAILED"
  exit 1
fi
echo "check-claim-volumes: all cases passed"
