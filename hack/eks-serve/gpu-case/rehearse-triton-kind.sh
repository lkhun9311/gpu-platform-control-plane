#!/usr/bin/env bash
# Rehearses the GPU case's Triton phase (triton.sh) on a throwaway kind cluster with stub servers, twice:
#
#   1. as committed: both rounds, both servers, the three concurrencies, the copy and score_triton.py must all complete;
#   2. with "enableServiceLinks":false taken back out of a copy: the vLLM stub must exit on VLLM_PORT as vLLM 0.31.0
#      did on 2026-12-06, and the phase must stop within minutes, not at WAIT_READY, with the Pod's failure saved.
#
#   hack/eks-serve/gpu-case/rehearse-triton-kind.sh [evidence directory]
#
# What it fakes: both servers and the benchmark client are triton-stub/*.py in a Python image, without a GPU.
# So it shows the phase's control flow and the Pod spec, never a number about vLLM or Triton.
# It creates one kind cluster with a name of its own, pins its nodes to CPUSET (default 16-31), and deletes it on exit.
set -uo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# The cluster is created and deleted through kind-owned, so a cluster this run did not create is never deleted.
# shellcheck source=hack/lib/kind-owned.sh
. "$HERE/../../lib/kind-owned.sh" || exit 2
EX="${1:-$HERE/rehearsal-$(date -u +%Y%m%d)-triton}"
CLUSTER="${KIND_CLUSTER:-gpucase-triton-$(date -u +%Y%m%d%H%M%S)}"
CONTEXT="kind-$CLUSTER"
CPUSET="${CPUSET:-16-31}"
STUB_IMAGE=python:3.12-slim@sha256:5b5fe805d367f8f5a359ded6ab2652b7f9a206453ee6ee789c0045ba6ec15016
mkdir -p "$EX"
LOG="$EX/rehearsal.log"
log() { printf '%s  %s\n' "$(date -u +%H:%M:%S)" "$*" | tee -a "$LOG"; }
die() {
  log "REHEARSAL FAILED at: $*"
  exit 1
}
k() { kubectl --context "$CONTEXT" --request-timeout=30s "$@"; }

# The machine is shared, so the run refuses to start below MIN_AVAIL_GIB (default 8) available rather than push another
# session out; the ownership check in CI sets 0, since it creates nothing.
avail_kib=$(awk '/^MemAvailable:/ {print $2}' /proc/meminfo)
((avail_kib >= ${MIN_AVAIL_GIB:-8} * 1024 * 1024)) || die "MemAvailable is $((avail_kib / 1024)) MiB, under ${MIN_AVAIL_GIB:-8} GiB"

cleanup() {
  if ko_delete "$CLUSTER" "$KO_MARK" >>"$LOG" 2>&1; then log "deleted $CLUSTER"; else log "could not delete $CLUSTER"; fi
}
trap cleanup EXIT

log "cluster $CLUSTER"
# ko_create refuses a name that already exists, since such a cluster is someone else's.
ko_create "$CLUSTER" "$KO_MARK" --image "$KO_EKS_NODE_IMAGE" --config - >>"$LOG" 2>&1 <<EOF || die "kind create"
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
nodes:
  - role: control-plane
  - role: worker
  - role: worker
EOF
for node in $(kind get nodes --name "$CLUSTER"); do
  docker update --cpuset-cpus "$CPUSET" "$node" >>"$LOG" 2>&1 || die "pin $node to CPUs $CPUSET"
done
# The nodes pull the stub image themselves: `kind load` of a multi-platform image fails on a containerd image store
# ("content digest ... not found"), and the image is small.
echo "$STUB_IMAGE" >"$EX/stub-image.txt"
NODES="$CLUSTER-worker $CLUSTER-worker2"

# run_phase SCRIPT OUT: runs one copy of the phase against the stubs and prints its exit status and seconds taken.
# triton.sh starts a round only when its whole budget remains, so the deadline is the runner's own budget for every
# round, read from it; a shorter one stops the rehearsal before the stubs are ever measured.
triton_const() { sed -nE "s/^$1=([0-9]+)$/\1/p" "$HERE/triton.sh"; }
PHASE_BUDGET=$((${TRITON_ROUNDS:-4} * ($(triton_const WAIT_READY) + $(triton_const ROUND_SETUP) + $(triton_const SWEEP_BUDGET) * ${TRITON_SWEEPS:-1}) + 600))
run_phase() {
  local t0=$SECONDS rc
  CONTEXT="$CONTEXT" OUT="$2" DEADLINE=$(($(date +%s) + PHASE_BUDGET)) TRITON_STUB_IMAGE="$STUB_IMAGE" TRITON_NODES="$NODES" \
    bash "$1" >>"$LOG" 2>&1
  rc=$?
  echo "$rc $((SECONDS - t0))"
}

log "run 1: triton.sh as committed"
read -r rc secs <<<"$(run_phase "$HERE/triton.sh" "$EX/as-committed")"
log "run 1: exit $rc after ${secs}s"
[[ "$rc" == 0 ]] || die "run 1 stopped: $(cat "$EX/as-committed/STOPPED" 2>/dev/null)"
# A row is one engine in one cell of SHAPES, labelled round.sweep; triton.sh lists nine cells, so 18 rows per sweep.
want=$((18 * ${TRITON_ROUNDS:-4} * ${TRITON_SWEEPS:-1}))
rows=$(grep -c '^[1-6]\.s[1-5] | \(vllm\|triton\) | [a-z0-9]* | [0-9]* | [0-9]' "$EX/as-committed/triton-table.txt")
[[ "$rows" == "$want" ]] || die "run 1 scored $rows of $want rows"
# An exit status of 0 is not the verdict: every reading must have been made, and every record the scorer reads present.
! grep -q 'not read, a gate failed' "$EX/as-committed/triton-table.txt" || die "run 1 printed a reading withheld by a gate"
! grep -q 'not recorded' "$EX/as-committed/triton-table.txt" || die "run 1 lacks a record: $(grep 'not recorded' "$EX/as-committed/triton-table.txt")"
logs=$(ls "$EX"/as-committed/round*-s*-*-c*.prompts 2>/dev/null | wc -l)
[[ "$logs" == "$want" ]] || die "run 1 kept $logs prompt logs for $want results"
log "run 1: $want of $want rows, ready seconds: $(cat "$EX/as-committed/round1-ready-seconds.txt" | tr '\n' ' ')"

k delete namespace gpu-case-engines --wait=true >>"$LOG" 2>&1 || die "clear the namespace between runs"

log "run 2: the same phase with enableServiceLinks taken back out"
MUT="$EX/.mutant"
rm -rf "$MUT" && cp -r "$HERE" "$MUT" && rm -rf "$MUT"/rehearsal-*
sed -i 's/"enableServiceLinks":false,//' "$MUT/triton.sh"
grep -q '"enableServiceLinks":false' "$MUT/triton.sh" && die "the mutant still sets enableServiceLinks"
read -r rc secs <<<"$(run_phase "$MUT/triton.sh" "$EX/links-on")"
rm -rf "$MUT"
log "run 2: exit $rc after ${secs}s: $(cat "$EX/links-on/STOPPED" 2>/dev/null)"
[[ "$rc" != 0 ]] || die "run 2 completed with the link variables on; the stub did not reproduce the failure"
grep -q 'vllm: container engine terminated' "$EX/links-on/STOPPED" || die "run 2 stopped for another reason"
((secs < 600)) || die "run 2 took ${secs}s to stop; the wait did not fail fast"
# The round depends on a race: a container sees the Service's variables only if the Service exists when it starts.
# On EKS the 5 minute image pull settled it in round 1; here the image is preloaded, so round 1 may start first, and
# round 2, whose Pod is made while round 1's Service still exists, always loses it.
failed_dir="$(ls -d "$EX"/links-on/round*-vllm-failed 2>/dev/null | head -1)"
[[ -n "$failed_dir" ]] || die "run 2 saved no failure directory"
grep -q "VLLM_PORT 'tcp://" "$failed_dir/log.txt" || die "run 2 saved no log showing VLLM_PORT"
for f in pod.yaml describe.txt events.txt; do
  [[ -s "$failed_dir/$f" ]] || die "run 2 saved no $f"
done
log "PASS: run 1 completed all ${TRITON_ROUNDS:-4} rounds and scored $want rows; run 2 reproduced the VLLM_PORT exit and stopped in ${secs}s with the Pod saved"
