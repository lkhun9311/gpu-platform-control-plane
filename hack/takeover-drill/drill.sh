#!/usr/bin/env bash
# Controller takeover drill: the leader dies right after a side effect and before the status write that records it,
# and the run checks what the next leader does with the half-done state.
#
#   bash hack/takeover-drill/drill.sh                         # every scenario, REPEAT=3 times, then the mutations
#   SCENARIOS="infd-deployment" REPEAT=1 MUTATIONS="" bash hack/takeover-drill/drill.sh
#
# Scenarios (each object carries the failpoint annotation naming where its leader dies; README.md explains the failpoint):
#   mltj-job         MLTrainingJob, single Pod: dies after creating the batch Job
#   mltj-rdzv        MLTrainingJob, distributed without restarts: dies after creating the rendezvous Service
#   mltj-restart     MLTrainingJob, distributed with maxRestarts 1: dies after creating attempt 1's Job, and again
#                    after creating attempt 2's Job, which the drill causes by failing attempt 1's ranks
#   infd-deployment  InferenceDeployment: dies after creating the Deployment, before the Service and status
#   infd-service     InferenceDeployment: dies after creating the Service, before status
#
# Every run checks, and FAILs on any miss:
#   the leader actually died at the failpoint (no fuse means the run is VOID, never PASS),
#   another leader took the lease,
#   the next leader adopted the very child the dead one created (same UID) instead of making another,
#   at no sample did the owner have two children of one kind (per attempt),
#   status converged to what it would have said had nobody died, and then to the finished phase,
#   deleting the owner removes it (no finalizer left stuck) and its children.
#
# There is no Kueue controller: the drill un-suspends a Job itself, as Kueue would on admission, only after the check
# that matters, so the Job sits suspended through the crash and the takeover exactly as an unadmitted one does.
#
# MUTATIONS names patches in hack/takeover-drill/mutations/ that break a property on purpose, each with the scenario to run;
# each is built and run once after the scenarios, and it must make the drill FAIL, or the drill's own exit is non-zero.
# The cluster is `takeover-drill`, made by this script and deleted by it; an existing one is refused, never reused.
# Evidence goes to OUT (default hack/takeover-drill/<UTC date>-run<N>/); KEEP=1 keeps the cluster.
set -uo pipefail
# Clusters are created and deleted through kind-owned, so a cluster this run did not create is never deleted.
# shellcheck source=hack/lib/kind-owned.sh
. "$(dirname "$0")/../lib/kind-owned.sh" || exit 2
cd "$(dirname "$0")/../.." || exit 1
ROOT=$PWD

CLUSTER=takeover-drill
CTX=kind-$CLUSTER
SYS=gpu-platform-control-plane-system
DEP=gpu-platform-control-plane-controller-manager
LEASE=4b07920a.lkhun9311.github.io
NS=drill
IMAGE=takeover-drill-manager:dev
NODE_IMAGE=${NODE_IMAGE:-kindest/node:v1.35.8}
# A one-platform copy of busybox:1.37.0: kind load cannot import the multi-platform index the pulled image carries.
TRAIN_IMAGE=takeover-drill-busybox:1.37.0
# serving-stub answers /health and ignores the --model arguments; a :latest tag would make kind try to pull it.
SERVE_IMAGE=serving-stub:drill
SCENARIOS=${SCENARIOS:-mltj-job mltj-rdzv mltj-restart infd-deployment infd-service}
REPEAT=${REPEAT:-3}
# <patch>:<scenario>; each patch breaks one property the drill claims to check, and the scenario is one that exercises it.
MUTATIONS=${MUTATIONS-memory-idempotency:infd-deployment status-only-by-creator:mltj-job finalizer-kept:mltj-job}
# The failure each mutation must be caught by, as '|'-separated fixed strings that must all appear in the run's reasons.
# A FAIL for any other reason is not detection: the run may have failed before the broken property was ever looked at.
declare -A MUT_EXPECT=(
  [memory-idempotency]='distinct Deployment - children over the run'
  [status-only-by-creator]='status never recorded the Job'
  [finalizer-kept]='owner still present 90s after delete|children left 90s after the owner was deleted'
)
# Reasons that say the drill could not see the cluster or the crash, which never count as detection.
INFRA_RE='cluster reads failed|no new leader|the crash was in|could not be read|failpoint never fired|owner delete was refused'

if [ -z "${OUT:-}" ]; then
  n=1
  while [ -e "hack/takeover-drill/$(date -u +%Y-%m-%d)-run$n" ]; do n=$((n + 1)); done
  OUT=hack/takeover-drill/$(date -u +%Y-%m-%d)-run$n
fi
mkdir -p "$OUT"
LOG=$OUT/log.txt
RESULTS=$OUT/results.tsv
printf 'scenario\trun\timage\tcrash_point\tcrashed_pod\tnew_leader_pod\tcrash_to_lease_s\tcrash_to_converged_s\tchildren_seen\tverdict\treasons\n' >"$RESULTS"

# Milliseconds are cut from %N because this host's date (uutils 0.10.0) prints %3N wrongly below .100: .024 came out as .247.
hms() { local t; t=$(date -u "$@" +%H:%M:%S.%N); echo "${t:0:12}"; }
log() { echo "$(hms) $*" | tee -a "$LOG"; }
# KREQ, set by wait_for and by_deadline, bounds one request by the time its deadline has left.
# --request-timeout bounds the HTTP request, and timeout bounds the process, which also covers a connection that never opens.
# With no KREQ a call still gets K_MAX, so no call can hang the drill forever.
# K_MAX is above the longest --timeout the script passes (rollout status, 180s), so it never cuts a wait kubectl bounds itself.
K_MAX=240
k() {
  local t=${KREQ:-$K_MAX}
  timeout -k 2 "$t" kubectl --context "$CTX" --request-timeout="${t}s" "$@"
}
now() { date +%s.%N; }
secs() { awk -v a="$1" -v b="$2" 'BEGIN { printf "%.1f", b - a }'; }

OWNED=""
cleanup() {
  [ -n "$OWNED" ] || { log "cleanup: $CLUSTER was not created by this run, so it is left alone"; return; }
  [ "${KEEP:-0}" = 1 ] && { log "cleanup: KEEP=1, leaving $CLUSTER"; return; }
  ko_delete "$CLUSTER" "$KO_MARK" >>"$LOG" 2>&1 || log "cleanup: kind delete cluster $CLUSTER FAILED"
  log "cleanup: kind clusters now: $(kind get clusters 2>&1 | tr '\n' ' ')"
}
trap cleanup EXIT
die() { log "VOID: $*"; echo "$*" >"$OUT/VOID"; exit 2; }

for t in docker kind kubectl jq; do command -v "$t" >/dev/null || die "missing tool $t"; done
listed=$(kind get clusters 2>>"$LOG") || die "kind get clusters failed, so no cluster is created and none removed"
grep -qx "$CLUSTER" <<<"$listed" && die "a cluster $CLUSTER already exists; it is not this run's, so it is neither used nor removed"

# ---------- images and cluster ----------
build_manager() { # <tag> <source dir>
  log "building $1 from ${2/#"$ROOT"/the worktree} with -tags takeoverdrill"
  docker build -q -f "$ROOT/hack/takeover-drill/Dockerfile" -t "$1" "$2" >>"$LOG" 2>&1
}
if [ "${SKIP_BUILD:-0}" != 1 ]; then build_manager "$IMAGE" "$ROOT" || die "manager image build failed"; fi
docker image inspect "$IMAGE" >/dev/null 2>&1 || die "no image $IMAGE"
if ! docker image inspect "$TRAIN_IMAGE" >/dev/null 2>&1; then
  echo 'FROM busybox:1.37.0' | docker build -q -t "$TRAIN_IMAGE" - >>"$LOG" 2>&1 || die "no $TRAIN_IMAGE"
fi
if ! docker image inspect "$SERVE_IMAGE" >/dev/null 2>&1; then
  docker build -q -t "$SERVE_IMAGE" hack/serving-stub >>"$LOG" 2>&1 || die "serving stub build failed"
fi

OWNED=1
log "creating kind cluster $CLUSTER ($NODE_IMAGE, one node)"
ko_create "$CLUSTER" "$KO_MARK" --image "$NODE_IMAGE" --wait 120s >>"$LOG" 2>&1 || die "kind create failed"
for img in "$IMAGE" "$TRAIN_IMAGE" "$SERVE_IMAGE"; do
  kind load docker-image --name "$CLUSTER" "$img" >>"$LOG" 2>&1 || die "kind load $img failed"
done
# The Workload CRD alone: the manager watches Workloads, and no Kueue controller runs, so nothing admits but the drill.
k apply --server-side -f config/kueue-crds >>"$LOG" 2>&1 || die "kueue CRDs failed"
k apply --server-side -k hack/takeover-drill/overlay >>"$LOG" 2>&1 || die "manager apply failed"
k create namespace "$NS" >>"$LOG" 2>&1 || die "namespace failed"
k -n "$SYS" rollout status deploy/"$DEP" --timeout=180s >>"$LOG" 2>&1 || die "manager not ready"

# A read that failed is recorded, and any recorded failure fails the run in run_one, or the drill when no run is open.
# Without this, a failed read looked like an empty answer, and an empty answer is what "deleted" looks like.
read_failed() { echo "$(hms) $*" >>"${RUN:-$OUT}/read-errors.txt"; log "  read failed: $*" >&2; }

# kr [--absent-ok] <what> <kubectl args...>: a read whose answer the drill acts on.
# Its failure is recorded before the caller retries or gives up, so a later good read cannot hide it.
# NotFound returns 4, and --absent-ok makes it an answer ("not there yet") rather than a failure.
kr() {
  local absent_ok="" what out rc errf
  if [ "$1" = --absent-ok ]; then absent_ok=1; shift; fi
  what=$1
  shift
  errf=${RUN:-$OUT}/kr-stderr.txt
  # Outside a wait_for a read still gets a bound, so no single read can hang the drill.
  local KREQ=${KREQ:-30}
  out=$(k "$@" 2>"$errf")
  rc=$?
  if [ "$rc" = 0 ]; then printf '%s\n' "$out"; return 0; fi
  if grep -q '(NotFound)' "$errf"; then
    [ -n "$absent_ok" ] || read_failed "$what: NotFound"
    return 4
  fi
  read_failed "$what: exit $rc $(head -c 200 "$errf" | iconv -f UTF-8 -t UTF-8 -c)"
  return 1
}

# by_deadline <deadline> <command...>: runs the command with each request bounded by what is left of the deadline.
# timeout -k gives a request 2s more to die after its bound, so that grace is reserved, and a request that cannot fit is not started.
# It returns 5 without running anything when the deadline has no room left, so a caller can tell "out of time" from "failed".
by_deadline() {
  local left=$(($1 - $(date +%s) - 2))
  shift
  [ "$left" -ge 1 ] || return 5
  [ "$left" -gt 10 ] && left=10
  KREQ=$left "$@"
}

holder() { kr --absent-ok lease -n "$SYS" get lease "$LEASE" -o jsonpath='{.spec.holderIdentity}'; }
# A deadline rather than a count of tries: 120 tries of a read bounded at 30s could take an hour.
wait_holder() {
  local deadline=$(($(date +%s) + 120)) h
  while h=$(by_deadline "$deadline" holder) || [ $? != 5 ]; do
    [ -n "$h" ] && { echo "$h"; return 0; }
    sleep 1
  done
  return 1
}
wait_holder >/dev/null || die "no leader after 120 s"

# A live leader and a live standby before every crash, or the run measures kubelet back-off instead of takeover.
# Run 1 (2026-12-04-run1) showed why: after four or five crashes per Pod the standby was itself in CrashLoopBackOff,
# the lease named a dead process, and the next leader came 40 to 75s later or not within 120s.
# A Pod that has crashed and is not the leader is replaced, so the standby is a fresh process with no back-off history.
#
# Every request inside is bounded by what is left of the 180s, and a read that fails or answers garbage is recorded like any
# other, so a later pass that looks healthy cannot hide it: the run may start, but it can no longer PASS.
# Running out of time is the callers' VOID, as before, because no takeover was measured.
ready_standby() {
  local deadline=$(($(date +%s) + 180)) rc
  while [ "$(date +%s)" -lt "$deadline" ]; do
    standby_pass "$deadline"
    rc=$?
    # A pass that saw everything ready only counts if it finished in time.
    [ "$rc" = 0 ] && [ "$(date +%s)" -le "$deadline" ] && return 0
    [ "$rc" = 5 ] && break
    sleep 1
  done
  log "  no live leader and standby within 180s"
  return 1
}
# standby_pass <deadline>: one look at the lease and the manager Pods; 0 when ready, 1 to look again, 5 when out of time.
# One list of the Pods, not a get per Pod: a Pod deleted between a list and its own get used to read as zero restarts.
standby_pass() {
  local d=$1 lease pods h renew renew_s p stale ready rc
  lease=$(by_deadline "$d" kr lease -n "$SYS" get lease "$LEASE" -o json)
  rc=$?; [ "$rc" = 0 ] || return $((rc == 5 ? 5 : 1))
  # jq's status is checked, so valid JSON followed by garbage is a failed read rather than the first document's answer.
  h=$(jq -r '.spec.holderIdentity // ""' <<<"$lease" 2>&1) || { read_failed "lease: unparseable: ${h:0:200}"; return 1; }
  # No holder is not ready, and nothing is deleted then: with no leader named, every Pod would look like a standby.
  [ -n "$h" ] || return 1
  h=${h%%_*}
  pods=$(by_deadline "$d" kr "manager pods" -n "$SYS" get pods -l control-plane=controller-manager -o json)
  rc=$?; [ "$rc" = 0 ] || return $((rc == 5 ? 5 : 1))
  stale=$(jq -r --arg h "$h" '.items[] | select(.metadata.deletionTimestamp == null)
    | select(.metadata.name != $h and (.status.containerStatuses[0].restartCount // 0) > 0) | .metadata.name' <<<"$pods" 2>&1) ||
    { read_failed "manager pods: unparseable: ${stale:0:200}"; return 1; }
  for p in $stale; do
    log "  replacing standby $p so it has no back-off"
    # A delete that fails is retried by the next pass, and the Pod it left is still not counted below, so it cannot make a false ready.
    # It is a write, so it is logged rather than recorded as a failed read.
    by_deadline "$d" k -n "$SYS" delete pod "$p" --wait=false >>"$LOG" 2>&1 || log "  delete of standby $p failed; the next pass retries it"
  done
  ready=$(jq --arg h "$h" '[.items[] | select(.metadata.deletionTimestamp == null)
    | select(any(.status.conditions[]?; .type == "Ready" and .status == "True"))
    | select(.metadata.name == $h or .status.containerStatuses[0].restartCount == 0)] | length' <<<"$pods" 2>&1) ||
    { read_failed "manager pods: unparseable: ${ready:0:200}"; return 1; }
  [ "$ready" -ge 2 ] || return 1
  # The lease is read again for its renewal, after the Pod reads, so a slow list cannot make a live holder's renewal look stale.
  lease=$(by_deadline "$d" kr lease -n "$SYS" get lease "$LEASE" -o json)
  rc=$?; [ "$rc" = 0 ] || return $((rc == 5 ? 5 : 1))
  renew=$(jq -r 'if (.spec.holderIdentity // "") | startswith($h + "_") then .spec.renewTime // "" else "" end' --arg h "$h" <<<"$lease" 2>&1) ||
    { read_failed "lease: unparseable: ${renew:0:200}"; return 1; }
  # Empty when the lease has no renewal or has moved to another holder since the first read: not ready, look again.
  [ -n "$renew" ] || return 1
  renew_s=$(date -d "$renew" +%s.%N 2>&1) || { read_failed "lease: renewTime '$renew' is not a time"; return 1; }
  # The holder renews every 2s, so a renewal older than 5s is a dead holder the lease has not yet let go of.
  [ "$(secs "$renew_s" "$(now)" | cut -d. -f1)" -lt 5 ]
}
k -n "$SYS" get pods -o wide >>"$LOG" 2>&1

# ---------- per-run state and sampling ----------
RUN="" REASONS=() SEEN="" OWNER_UID="" OWNER_KIND=""
fail() { REASONS+=("$*"); log "  FAIL: $*"; }

# The attempt a child belongs to: a Job carries it as a label, and an attempt's rendezvous Service only in its "-a<n>" name.
ATTEMPT_JQ='def attempt: .metadata.labels["platform.lkhun9311.github.io/mltrainingjob-attempt"]
  // (if .kind == "Service" then (.metadata.name | capture("-a(?<n>[0-9]+)$").n) else empty end) // "-";'

# Every child of the owner, by owner reference UID rather than by name, so a second child under another name is seen.
# now.txt is replaced only by a read that succeeded; a failed one removes it, so no_children cannot read it as empty.
sample() {
  local raw="" rows=""
  # stderr apart from the JSON, so a warning kubectl prints cannot make a good read unparseable.
  # A list must carry an items array: kubectl exiting 0 with nothing on stdout would otherwise read as no children.
  if ! raw=$(k -n "$NS" get jobs.batch,deployments.apps,services -o json 2>"$RUN/sample-stderr.txt") ||
    ! rows=$(jq -r --arg u "$OWNER_UID" "$ATTEMPT_JQ"'
      if (.items | type) != "array" then error("no items array") else . end
      | .items[] | select(any(.metadata.ownerReferences[]?; .uid == $u))
      | "\(.kind) \(attempt) \(.metadata.name) \(.metadata.uid)"' <<<"$raw" 2>&1); then
    rm -f "$RUN/now.txt"
    [ -n "$raw" ] || rows="empty answer"
    read_failed "children: $(head -c 200 "$RUN/sample-stderr.txt" | iconv -f UTF-8 -t UTF-8 -c) ${rows:0:200}"
    return 1
  fi
  if [ -n "$rows" ]; then printf '%s\n' "$rows"; fi >"$RUN/now.txt"
  cat "$RUN/now.txt" >>"$SEEN"
  # Two children of one kind and attempt at the same instant is a duplicate even if one is later deleted.
  local dup
  dup=$(awk '{print $1, $2}' "$RUN/now.txt" | sort | uniq -d)
  if [ -n "$dup" ]; then echo "$(now) $dup" >>"$RUN/simultaneous-duplicates.txt"; fi
}
owner_json() { kr "owner $1" -n "$NS" get "$OWNER_KIND" "$1" -o json; }

# wait_for <timeout s> <description> <command...>: samples children each pass; prints the time the command first held.
# Every request inside is bounded by the time left, so a hung API server cannot hold the wait past its deadline.
wait_for() {
  local timeout=$1 desc=$2 start deadline ok
  shift 2
  start=$(date +%s)
  deadline=$((start + timeout))
  while [ "$(date +%s)" -lt "$deadline" ]; do
    bound "$deadline"
    sample
    bound "$deadline"
    if "$@"; then ok=1; else ok=""; fi
    KREQ=""
    # A condition that held only after the deadline passed is a timeout, not a success.
    if [ -n "$ok" ] && [ "$(date +%s)" -le "$deadline" ]; then now; return 0; fi
    sleep 0.25
  done
  KREQ=""
  # To stderr, because callers capture stdout as the time the condition held.
  log "  timed out after ${timeout}s waiting for: $desc (waited $(($(date +%s) - start))s)" >&2
  return 1
}
# bound <deadline>: the next requests may take what is left of it, at most 10s and at least 1s.
bound() {
  local left=$(($1 - $(date +%s)))
  [ "$left" -lt 1 ] && left=1
  [ "$left" -gt 10 ] && left=10
  KREQ=$left
}

CRASH_T="" CHILD_UID="" CRASHED_POD="" NEW_POD="" LEASE_T=""
fuse_name() { echo "fuse-$OWNER_UID-$1"; }
fuse_present() { kr --absent-ok "fuse $1" -n "$SYS" get cm "$(fuse_name "$1")" -o name >/dev/null; }
holder_differs() { local h; h=$(holder); [ -n "$h" ] && [ "$h" != "$1" ]; }

# expect_crash <point> <holder before>: waits for the failpoint's fuse, then for another leader.
# Returns 3 (VOID) when the failpoint never fired, because a run without the crash proves nothing about takeover.
expect_crash() {
  local point=$1 before=$2 f acq
  wait_for 120 "failpoint $point" fuse_present "$point" >/dev/null || return 3
  f=$(kr "fuse $point" -n "$SYS" get cm "$(fuse_name "$point")" -o json) || { fail "$point: the fuse could not be read"; return 1; }
  echo "$f" >"$RUN/fuse-$point.json"
  CRASH_T=$(date -d "$(jq -r .data.crashedAt <<<"$f")" +%s.%N)
  CHILD_UID=$(jq -r .data.childUID <<<"$f")
  CRASHED_POD=$(jq -r .data.pod <<<"$f")
  [ "${before%%_*}" = "$CRASHED_POD" ] || fail "$point: the crash was in $CRASHED_POD, not in the leader $before"
  # What status said at the moment the fuse was seen: it must not yet record the child the dead leader made.
  owner_json "$RUN_NAME" | jq '.status' >"$RUN/status-at-crash-$point.json"
  wait_for 120 "a new leader after $point" holder_differs "$before" >/dev/null || { fail "$point: no new leader"; return 1; }
  kr lease -n "$SYS" get lease "$LEASE" -o yaml >"$RUN/lease-after-$point.yaml"
  NEW_POD=$(holder); NEW_POD=${NEW_POD%%_*}
  acq=$(kr lease -n "$SYS" get lease "$LEASE" -o jsonpath='{.spec.acquireTime}') || { fail "$point: the lease could not be read"; return 1; }
  LEASE_T=$(date -d "$acq" +%s.%N)
  log "  $point: leader $CRASHED_POD died at $(hms -d "@$CRASH_T"), $NEW_POD took the lease $(secs "$CRASH_T" "$LEASE_T")s later"
}

# The dead leader's child is the one the next leader works with.
child_uid_live() { # <kind> <attempt>
  local raw
  raw=$(kr children -n "$NS" get jobs.batch,deployments.apps,services -o json) || return 1
  jq -r --arg u "$OWNER_UID" --arg k "$1" --arg a "$2" "$ATTEMPT_JQ"'
    .items[] | select(any(.metadata.ownerReferences[]?; .uid == $u)) | select(.kind == $k)
    | select(attempt == $a) | .metadata.uid' <<<"$raw"
}

# Gone only on the API server's NotFound: any other failure is a read that said nothing about the owner.
gone() {
  local out
  out=$(k -n "$NS" get "$OWNER_KIND" "$RUN_NAME" -o name 2>&1) && return 1
  grep -q '(NotFound)' <<<"$out" && return 0
  read_failed "owner: ${out:0:200}"
  return 1
}
# Empty only from the sample just taken, and only when that sample succeeded.
no_children() { [ -f "$RUN/now.txt" ] && [ ! -s "$RUN/now.txt" ]; }
no_rank_pods() {
  local out
  out=$(k -n "$NS" get pods -l platform.lkhun9311.github.io/mltrainingjob-uid="$OWNER_UID" -o name 2>&1) ||
    { read_failed "rank pods: ${out:0:200}"; return 1; }
  [ -z "$out" ]
}

finish_delete() {
  owner_json "$RUN_NAME" >"$RUN/owner-final.json"
  # A refused delete would leave the owner and its children in place and read exactly like a stuck finalizer.
  if ! KREQ=30 k -n "$NS" delete "$OWNER_KIND" "$RUN_NAME" --wait=false >>"$LOG" 2>&1; then
    fail "owner delete was refused, so the finalizer checks below say nothing"
    return
  fi
  if ! wait_for 90 "owner gone" gone >/dev/null; then
    fail "owner still present 90s after delete (finalizers: $(owner_json "$RUN_NAME" | jq -c .metadata.finalizers))"
    owner_json "$RUN_NAME" >"$RUN/owner-stuck.json"
  fi
  wait_for 90 "children gone" no_children >/dev/null || fail "children left 90s after the owner was deleted: $(if [ -f "$RUN/now.txt" ]; then tr '\n' ';' <"$RUN/now.txt"; else echo "unknown, the last read failed"; fi)"
  if [ "$OWNER_KIND" = mltrainingjob ]; then
    wait_for 90 "rank pods gone" no_rank_pods >/dev/null || fail "pods of the job left 90s after delete"
  fi
}

# Distinct children per kind and attempt over every sample of the run; the expected count is one each.
check_children() { # <expected "kind attempt" lines...>
  local want got
  sort -u "$SEEN" -o "$SEEN"
  for want in "$@"; do
    got=$(awk -v w="$want" '($1 " " $2) == w' "$SEEN" | wc -l)
    [ "$got" -eq 1 ] || fail "$got distinct ${want} children over the run, not 1: $(awk -v w="$want" '($1 " " $2) == w {print $3 "/" $4}' "$SEEN" | tr '\n' ' ')"
  done
  [ -s "$RUN/simultaneous-duplicates.txt" ] && fail "two children of one kind at once: $(head -3 "$RUN/simultaneous-duplicates.txt" | tr '\n' ';')"
  return 0
}

unsuspend() { k -n "$NS" patch job.batch "$1" --type merge -p '{"spec":{"suspend":false}}' >>"$LOG" 2>&1; }
owner_is() { # <jq predicate on the owner>
  local j v
  j=$(owner_json "$RUN_NAME") || return 1
  # A predicate jq could not evaluate is a read that said nothing, not a "not yet".
  v=$(jq -r "$1" <<<"$j" 2>&1) || { read_failed "owner: unparseable: ${v:0:200}"; return 1; }
  [ "$v" = true ]
}

# ---------- scenarios ----------
mltj_manifest() { # <name> <crash points> <extra spec yaml>
  cat <<EOF
apiVersion: platform.lkhun9311.github.io/v1
kind: MLTrainingJob
metadata:
  name: $1
  namespace: $NS
  annotations:
    takeover-drill.lkhun9311.github.io/crash-after: "$2"
spec:
  queue: drill
  image: $TRAIN_IMAGE
  gpuCount: 0
$3
EOF
}

scn_mltj_job() {
  OWNER_KIND=mltrainingjob
  mltj_manifest "$RUN_NAME" create-job "  command: [sh, -c, 'echo trained']" | k apply -f - >>"$LOG" 2>&1 || return 3
  OWNER_UID=$(owner_json "$RUN_NAME" | jq -r .metadata.uid)
  expect_crash create-job "$H0" || return $?
  local conv='(.status.observedGeneration == .metadata.generation) and .status.phase == "Pending"
    and any(.status.conditions[]?; .type == "Admitted" and .reason == "QueuedForAdmission")'
  CONV_T=$(wait_for 120 "status Pending/QueuedForAdmission" owner_is "$conv") || fail "status never recorded the Job"
  [ "$(child_uid_live Job -)" = "$CHILD_UID" ] || fail "the live Job is not the one the dead leader created ($CHILD_UID)"
  unsuspend "$RUN_NAME"
  wait_for 180 "Succeeded" owner_is '.status.phase == "Succeeded"' >/dev/null || fail "never Succeeded after admission"
  check_children "Job -"
  finish_delete
}

scn_mltj_rdzv() {
  OWNER_KIND=mltrainingjob
  mltj_manifest "$RUN_NAME" create-service "  command: [sh, -c, 'echo rank \$RANK']
  distributed:
    worldSize: 2" | k apply -f - >>"$LOG" 2>&1 || return 3
  OWNER_UID=$(owner_json "$RUN_NAME" | jq -r .metadata.uid)
  expect_crash create-service "$H0" || return $?
  local conv='(.status.observedGeneration == .metadata.generation) and .status.phase == "Pending"
    and any(.status.conditions[]?; .type == "RendezvousService" and .status == "True")'
  CONV_T=$(wait_for 120 "status with the rendezvous Service" owner_is "$conv") || fail "status never recorded the Service"
  [ "$(child_uid_live Service -)" = "$CHILD_UID" ] || fail "the live Service is not the one the dead leader created ($CHILD_UID)"
  [ -n "$(child_uid_live Job -)" ] || fail "no Job after the Service was adopted"
  unsuspend "$RUN_NAME"
  wait_for 180 "Succeeded" owner_is '.status.phase == "Succeeded"' >/dev/null || fail "never Succeeded after admission"
  check_children "Service -" "Job -"
  finish_delete
}

scn_mltj_restart() {
  OWNER_KIND=mltrainingjob
  local pvc=$RUN_NAME-state
  k -n "$NS" apply -f - >>"$LOG" 2>&1 <<EOF || return 3
apiVersion: v1
kind: PersistentVolumeClaim
metadata: {name: $pvc}
spec: {accessModes: [ReadWriteOnce], resources: {requests: {storage: 16Mi}}}
EOF
  # Attempt 1's ranks fail and leave a mark on the state volume; attempt 2's ranks find it and succeed, as a resumed run would.
  mltj_manifest "$RUN_NAME" create-job-attempt-1,create-job-attempt-2 "  command: [sh, -c, 'if [ -f /state/attempt1-failed ]; then echo resumed; exit 0; fi; sleep 2; touch /state/attempt1-failed; exit 1']
  stateVolume: {claimName: $pvc, mountPath: /state}
  distributed:
    worldSize: 2
    maxRestarts: 1" | k apply -f - >>"$LOG" 2>&1 || return 3
  OWNER_UID=$(owner_json "$RUN_NAME" | jq -r .metadata.uid)

  expect_crash create-job-attempt-1 "$H0" || return $?
  local c1=$CHILD_UID t1=$CRASH_T l1=$LEASE_T p1=$CRASHED_POD n1=$NEW_POD
  CONV_T=$(wait_for 120 "attempt 1 Active with the dead leader's Job" \
    owner_is "(.status.attempts | length) == 1 and .status.attempts[0].state == \"Active\" and .status.attempts[0].jobUID == \"$c1\"") ||
    fail "attempt 1 never recorded the Job the dead leader created"
  local conv1=$CONV_T
  # Before the un-suspend, because attempt 1's ranks fail within seconds of it and attempt 2's crash follows at once.
  ready_standby || die "no live leader and standby before attempt 2"
  local h1; h1=$(holder)
  unsuspend "$RUN_NAME"

  expect_crash create-job-attempt-2 "$h1" || return $?
  local c2=$CHILD_UID
  CONV_T=$(wait_for 120 "attempt 2 Active with the dead leader's Job" \
    owner_is "(.status.attempts | length) == 2 and .status.attempts[0].state == \"Stopped\" and .status.attempts[1].state == \"Active\" and .status.attempts[1].jobUID == \"$c2\"") ||
    fail "attempt 2 never recorded the Job the dead leader created"
  [ "$(child_uid_live Job 2)" = "$c2" ] || fail "the live attempt 2 Job is not the one the dead leader created ($c2)"
  unsuspend "$RUN_NAME"
  wait_for 240 "Succeeded" owner_is '.status.phase == "Succeeded" and (.status.attempts | length) == 2' >/dev/null ||
    fail "never Succeeded on attempt 2"
  check_children "Job 1" "Job 2" "Service 1" "Service 2"
  # Both crashes go in the row: first crash/new leader/times, then the second.
  RESTART_EXTRA="attempt1: $p1->$n1 lease $(secs "$t1" "$l1")s converged $(secs "$t1" "$conv1")s"
  finish_delete
  k -n "$NS" delete pvc "$pvc" --wait=false >>"$LOG" 2>&1
}

infd_manifest() { # <name> <crash point>
  cat <<EOF
apiVersion: platform.lkhun9311.github.io/v1
kind: InferenceDeployment
metadata:
  name: $1
  namespace: $NS
  annotations:
    takeover-drill.lkhun9311.github.io/crash-after: "$2"
spec:
  model: {name: drill-model, storageUri: s3://drill/none}
  image: $SERVE_IMAGE
  gpuCount: 0
  replicas: 1
  port: 8080
EOF
}

scn_infd() { # <crash point> <child kind>
  OWNER_KIND=inferencedeployment
  infd_manifest "$RUN_NAME" "$1" | k apply -f - >>"$LOG" 2>&1 || return 3
  OWNER_UID=$(owner_json "$RUN_NAME" | jq -r .metadata.uid)
  expect_crash "$1" "$H0" || return $?
  local conv='(.status.observedGeneration == .metadata.generation) and .status.phase == "Ready" and .status.readyReplicas == 1'
  CONV_T=$(wait_for 180 "status Ready" owner_is "$conv") || fail "status never reached Ready"
  [ "$(child_uid_live "$2" -)" = "$CHILD_UID" ] || fail "the live $2 is not the one the dead leader created ($CHILD_UID)"
  check_children "Deployment -" "Service -"
  finish_delete
}

run_one() { # <scenario> <index> <image label>
  local scn=$1 i=$2 rc verdict
  RUN_NAME=$scn-$i
  [ -n "${MUT:-}" ] && RUN_NAME=mut-$MUT-$i
  RUN=$OUT/$RUN_NAME
  mkdir -p "$RUN"
  SEEN=$RUN/children-seen.txt
  : >"$SEEN"
  REASONS=() CRASH_T="" CONV_T="" LEASE_T="" CRASHED_POD="" NEW_POD="" RESTART_EXTRA=""
  ready_standby || die "no live leader and standby before $RUN_NAME"
  H0=$(holder)
  log "run $RUN_NAME ($3): leader $H0"
  k -n "$SYS" get pods -o custom-columns=NAME:.metadata.name,RESTARTS:.status.containerStatuses[0].restartCount >"$RUN/manager-pods-before.txt"
  case $scn in
    mltj-job) scn_mltj_job ;;
    mltj-rdzv) scn_mltj_rdzv ;;
    mltj-restart) scn_mltj_restart ;;
    infd-deployment) scn_infd create-deployment Deployment ;;
    infd-service) scn_infd create-service Service ;;
    *) die "unknown scenario $scn" ;;
  esac
  rc=$?
  if [ -s "$RUN/read-errors.txt" ]; then
    fail "$(wc -l <"$RUN/read-errors.txt") cluster reads failed, so what they would have shown is unknown: $(head -1 "$RUN/read-errors.txt" | cut -c1-160)"
  fi
  k -n "$SYS" get pods -o custom-columns=NAME:.metadata.name,RESTARTS:.status.containerStatuses[0].restartCount >"$RUN/manager-pods-after.txt"
  for p in $(k -n "$SYS" get pods -o name); do
    k -n "$SYS" logs "$p" --previous 2>/dev/null | grep -E 'FAILPOINT|takeover-drill' | tail -3 >>"$RUN/failpoint-log-lines.txt"
  done
  if [ "$rc" = 3 ]; then
    verdict=VOID; REASONS+=("the failpoint never fired")
  elif [ "${#REASONS[@]}" -eq 0 ] && [ "$rc" = 0 ]; then
    verdict=PASS
  else
    verdict=FAIL
  fi
  local reasons; reasons=$(IFS='|'; echo "${REASONS[*]:-}")
  [ -n "$RESTART_EXTRA" ] && reasons="$RESTART_EXTRA${reasons:+ | $reasons}"
  printf '%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n' "$scn" "$i" "$3" \
    "$(cd "$RUN" && ls fuse-*.json 2>/dev/null | sed 's/^fuse-//; s/\.json$//' | tr '\n' ',' | sed 's/,$//')" \
    "$CRASHED_POD" "$NEW_POD" \
    "$([ -n "$LEASE_T" ] && secs "$CRASH_T" "$LEASE_T")" "$([ -n "$CONV_T" ] && secs "$CRASH_T" "$CONV_T")" \
    "$(sort -u "$SEEN" | wc -l)" "$verdict" "$reasons" >>"$RESULTS"
  log "run $RUN_NAME: $verdict"
  VERDICT=$verdict LAST_REASONS=$reasons
  # Reads between runs go to the drill's own error file: left set, they landed in a run already judged and were never seen.
  RUN=""
}

ALL_OK=1
for scn in $SCENARIOS; do
  for i in $(seq 1 "$REPEAT"); do
    run_one "$scn" "$i" "$IMAGE"
    [ "$VERDICT" = PASS ] || ALL_OK=0
  done
done

# ---------- mutations: each must turn the drill FAIL ----------
for m in $MUTATIONS; do
  MUT=${m%%:*} mscn=${m#*:}
  patch=$ROOT/hack/takeover-drill/mutations/$MUT.patch
  [ -f "$patch" ] || die "no mutation $patch"
  src=$(mktemp -d)
  cp -r go.mod go.sum cmd api internal "$src"/
  cp .dockerignore "$src"/
  (cd "$src" && patch -p1 --quiet <"$patch") >>"$LOG" 2>&1 || die "mutation $MUT does not apply"
  build_manager "takeover-drill-manager:mut-$MUT" "$src" || die "mutation $MUT build failed"
  rm -rf "$src"
  kind load docker-image --name "$CLUSTER" "takeover-drill-manager:mut-$MUT" >>"$LOG" 2>&1 || die "kind load mutation failed"
  k -n "$SYS" set image deploy/"$DEP" manager="takeover-drill-manager:mut-$MUT" >>"$LOG" 2>&1 || die "mutation $MUT image not set"
  k -n "$SYS" rollout status deploy/"$DEP" --timeout=180s >>"$LOG" 2>&1 || die "mutated manager not ready"
  # The old leader's lease outlives its Pod; the first run waits for a holder from the mutated build.
  # Without one the run would test the unmutated build, and a PASS would read as a blind check.
  deadline=$(($(date +%s) + 60)) mutated=""
  while [ "$(date +%s)" -lt "$deadline" ]; do
    h=$(by_deadline "$deadline" holder) &&
      img=$(by_deadline "$deadline" kr --absent-ok "leader image" -n "$SYS" get pod "${h%%_*}" -o jsonpath='{.spec.containers[0].image}') &&
      [[ $img == *"mut-$MUT"* ]] && { mutated=1; break; }
    sleep 1
  done
  [ -n "$mutated" ] || die "no leader from the mutated build $MUT within 60s"
  [ -n "${MUT_EXPECT[$MUT]:-}" ] || die "mutation $MUT has no expected failure in MUT_EXPECT"
  run_one "$mscn" 1 "mut-$MUT"
  caught=1
  IFS='|' read -ra want <<<"${MUT_EXPECT[$MUT]}"
  for w in "${want[@]}"; do grep -qF -- "$w" <<<"$LAST_REASONS" || caught=""; done
  if [ "$VERDICT" != FAIL ]; then
    log "mutation $MUT: drill said $VERDICT, so a check is blind"; ALL_OK=0
  elif grep -qE "$INFRA_RE" <<<"$LAST_REASONS"; then
    log "mutation $MUT: the run failed on the drill's own reads or takeover, so it says nothing about the check"; ALL_OK=0
  elif [ -z "$caught" ]; then
    log "mutation $MUT: the run failed, but not with '${MUT_EXPECT[$MUT]}', so the intended check did not catch it"; ALL_OK=0
  else
    log "mutation $MUT: caught by its intended check ('${MUT_EXPECT[$MUT]}')"
  fi
  k -n "$SYS" set image deploy/"$DEP" manager="$IMAGE" >>"$LOG" 2>&1
  k -n "$SYS" rollout status deploy/"$DEP" --timeout=180s >>"$LOG" 2>&1
done
MUT=""

k -n "$SYS" get cm -l takeover-drill.lkhun9311.github.io/fuse=true -o yaml >"$OUT/fuses.yaml" 2>&1
column -t -s $'\t' "$RESULTS" | tee -a "$LOG"
if [ -s "$OUT/read-errors.txt" ]; then
  log "$(wc -l <"$OUT/read-errors.txt") reads outside any run failed"; ALL_OK=0
fi
[ "$ALL_OK" = 1 ] && { log "DRILL PASS"; exit 0; }
log "DRILL FAIL"
exit 1
