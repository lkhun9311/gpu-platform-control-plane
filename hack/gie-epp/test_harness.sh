#!/usr/bin/env bash
# Tests for harness-lib.sh and the start of rehearse-kind.sh, with kubectl and the exec functions replaced by stubs.
# Each case breaks one thing and checks the harness says so instead of passing.
#
#   bash hack/gie-epp/test_harness.sh
set -uo pipefail
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT
fails=0
ENG=gie-engines
MODEL=m
GW_URL=http://gw
LOG="$WORK/log"
# shellcheck source=hack/gie-epp/harness-lib.sh
. "$HERE/harness-lib.sh"

check() {
  local name=$1 want=$2 got=$3
  if [[ "$got" == "$want" ]]; then
    echo "ok   $name"
  else
    echo "FAIL $name: want '$want', got '$got'"
    fails=$((fails + 1))
  fi
}

key_for() { echo key; }

# --- EXDIR reuse ---
mkdir -p "$WORK/empty" "$WORK/used"
touch "$WORK/used/run.log"
exdir_must_be_empty "$WORK/new" 2>/dev/null
check "exdir that does not exist is accepted" 0 $?
exdir_must_be_empty "$WORK/empty" 2>/dev/null
check "empty exdir is accepted" 0 $?
exdir_must_be_empty "$WORK/used" 2>/dev/null
check "non-empty exdir is refused" 1 $?
# The real script must refuse before it creates, builds or starts anything.
out="$(EXDIR="$WORK/used" GIE_PINNED=1 bash "$HERE/rehearse-kind.sh" 2>&1)"
rc=$?
check "rehearse-kind.sh exits 1 on a non-empty EXDIR" 1 "$rc"
says=no
[[ "$out" == *"is not empty"* ]] && says=yes
check "rehearse-kind.sh says why" yes "$says"
check "rehearse-kind.sh left the old run alone" "run.log" "$(ls "$WORK/used")"

# --- log files are never overwritten ---
mkdir -p "$WORK/logs"
ok_cmd() { echo "line $1"; }
bad_cmd() { return 1; }
save_log "$WORK/logs/stub" ok_cmd one
save_log "$WORK/logs/stub" bad_cmd
save_log "$WORK/logs/stub" ok_cmd three
check "each save gets its own file" "stub.1.log stub.3.log" "$(cd "$WORK/logs" && find . -name 'stub.*.log' | sort | tr '\n' ' ' | sed 's|\./||g; s/ $//')"
check "an earlier snapshot survives a failed save" "line one" "$(cat "$WORK/logs/stub.1.log")"
check "a failed save is counted" "$WORK/logs/stub" "$(cat "$WORK/logs/log-save-failures")"
check "a failed save leaves no partial file" "0" "$(find "$WORK/logs" -name '*.part' | wc -l)"

# --- kubectl exec failure is not a 000 ---
exec_fails() { return 1; }
exec_prints() { echo "$STUB_OUT"; }
check "an exec that fails is infra, not 000" infra "$(http_code_from exec_fails http://x)"
STUB_OUT=000
check "a target that refused is 000" 000 "$(http_code_from exec_prints http://x)"
STUB_OUT=200
check "a target that answered is 200" 200 "$(http_code_from exec_prints http://x)"
STUB_OUT=""
check "an exec that printed nothing is infra" infra "$(http_code_from exec_prints http://x)"
in_probe() { return 1; }
check "a probe whose exec failed is infra" "id1 infra 0 0" "$(probe A id1 16 5)"
in_probe() { echo "id2 200 0.1 1"; }
check "a probe that answered is passed through" "id2 200 0.1 1" "$(probe A id2 16 5)"

# --- the EPP is really gone, and really back ---
# k is scripted by files in $WORK/k: pods, slices, svc (exit code of the Service get), rollout (exit code), ready.
mkdir -p "$WORK/k"
set_k() { printf '%s' "$2" >"$WORK/k/$1"; }
reset_k() { rm -f "$WORK"/k/*; set_k pods ""; set_k slices ""; set_k svc 0; set_k rollout 0; set_k ready 1; set_k readpods 0; set_k readslices 0; }
k() {
  case "$*" in
  *"get pod -l llm-d-router-gateway"*) [[ "$(cat "$WORK/k/readpods")" == 0 ]] || return 1; cat "$WORK/k/pods" ;;
  *"get svc"*) return "$(cat "$WORK/k/svc")" ;;
  *"get endpointslices"*) [[ "$(cat "$WORK/k/readslices")" == 0 ]] || return 1; cat "$WORK/k/slices" ;;
  *"rollout status"*) return "$(cat "$WORK/k/rollout")" ;;
  *"get deploy/"*) cat "$WORK/k/ready" ;;
  esac
}
reset_k
check "a stopped picker is shown gone" "pods=0 endpoints=0" "$(epp_gone gie-b-epp)"
epp_gone gie-b-epp >/dev/null
check "a stopped picker succeeds" 0 $?
set_k pods "pod/gie-b-epp-1"
out="$(epp_gone gie-b-epp)"
rc=$?
check "a picker whose Pod is still there is not gone" "pods=1 endpoints=0 1" "$out $rc"
reset_k
set_k slices "true"
out="$(epp_gone gie-b-epp)"
rc=$?
check "a picker whose Service still has a ready address is not gone" "pods=0 endpoints=1 1" "$out $rc"
reset_k
set_k readpods 1
out="$(epp_gone gie-b-epp)"
rc=$?
check "an unreadable pod list is not a gone picker" "pods=infra endpoints=0 1" "$out $rc"
reset_k
set_k svc 1
out="$(epp_gone gie-b-epp)"
rc=$?
check "a Service that cannot be found is not a gone picker" "pods=0 endpoints=infra 1" "$out $rc"

reset_k
set_k slices "true"
out="$(epp_rollout gie-b-epp)"
rc=$?
check "a finished rollout with one ready replica and address passes" "rollout=1 ready=1 endpoints=1 0" "$out $rc"
set_k rollout 1
out="$(epp_rollout gie-b-epp)"
rc=$?
check "a rollout that did not finish fails" "rollout=0 ready=1 endpoints=1 1" "$out $rc"
set_k rollout 0
set_k ready ""
out="$(epp_rollout gie-b-epp)"
rc=$?
check "a replica that is not ready fails" "rollout=1 ready=0 endpoints=1 1" "$out $rc"
set_k ready 1
set_k slices ""
out="$(epp_rollout gie-b-epp)"
rc=$?
check "a Service with no ready address fails" "rollout=1 ready=1 endpoints=0 1" "$out $rc"

if ((fails == 0)); then echo "all passed"; else echo "$fails failed"; exit 1; fi
