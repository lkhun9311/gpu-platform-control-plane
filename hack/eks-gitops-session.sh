#!/usr/bin/env bash
# Variables shared with conditionally sourced runner libraries look unused to single-file analysis.
# shellcheck disable=SC2034
# The paid EKS session that proves the GitOps path, from an empty account to an empty account.
#
# m5a-ephemeral-runbook.sh answers a different question. Its smoke test applies `config/` directly with
# kubectl, which demonstrates the operator and says nothing about whether Argo CD deploys it -- the gap two
# pre-spend reviews found. This one never touches `config/` by hand: it installs Argo CD, applies the root,
# and then asks the cluster what Argo produced.
#
# What it does NOT do, deliberately:
#   * it does not apply or destroy `infra/aws/bootstrap`. That root owns the state bucket, the state KMS key,
#     both ECR repositories and the budget; destroying it would take the state of everything else with it.
#     m5a destroys it because m5a is a "can this account build a cluster at all" test. This is not that.
#   * it does not scale up a GPU node unless SERVE=yes, which buys one g5.xlarge in `gpu_single` under an AWS
#     deadline and serves one request through the gateway to a controller-rendered engine
#     (docs/superpowers/specs/2026-10-12-serve-one-request-on-eks-design.md). It does CREATE three GPU node groups, because the cluster root always
#     does -- `gpu`, `gpu_single` and `gpu_shared` all build at `desired_size = 0`, which is the repository's
#     stated cost discipline (infra/aws/cluster/eks.tf:127). A node group with no nodes bills nothing. An
#     earlier version of this comment claimed the groups were not deployed at all, which was wrong.
#     `hack/eks-gitops-runbook.sh verify` expects 403/404 because no GPU is running, not because none exists.
#
# COST, measured on the 2026-09-25 run: 99 resources, of which the hourly ones are one EKS control plane
# ($0.10/h), one t3.large in the `cpu` group at desired_size 1 ($0.1043/h), ONE NAT gateway ($0.059/h) and
# one EIP -- about $0.26/h before data processing. `single_nat_gateway = true` (infra/aws/cluster/vpc.tf:106)
# and the run created exactly one; an earlier version of this comment said two, having miscounted the plan.
# The whole session, apply through destroy, took 25 minutes.
#
# The account's budget alarms have ALL already fired this month ($45.04 against a $30 ceiling), so AWS will
# send no new warning -- the TTL kill switch below is the only thing standing between a hung step and an
# overnight bill.
#
# Usage:
#   AWS_PROFILE=gpu-lab SESSION_CONFIRM=yes hack/eks-gitops-session.sh
#
# Environment:
#   SESSION_CONFIRM   must be `yes`; nothing touches AWS otherwise
#   TTL_MINUTES       kill-switch deadline                        (default 120)
#   EGRESS_CIDR       this machine's address, /32                 (default: asked of checkip.amazonaws.com)
#   REGION            AWS region                                  (default ap-northeast-2)
#   KEEP_UP           set to `yes` to skip the destroy at the end (the kill switch still fires)
#   STUDY             set to `holdcap` to run the hold-cap product transfer study on the card instead of the one
#                     request and recovery; implies SERVE=yes and needs TTL_MINUTES of about 300; with
#                     STUDY_ID=holdcap-product-repeat-2026-12-06 it runs the six cells three times and needs 590;
#                     STUDY_ID=holdcap-product-split-2026-12-07-r<k> runs one of the split repeat's three sessions;
#                     STUDY_ID=gpu-hours-saved-2026-12-12 runs the GPU-hours-saved study's nine cells on the same card
#                     (docs/superpowers/specs/2026-12-12-gpu-hours-saved-registration.md), only on g5.xlarge, with
#                     MAX_SPOT_PRICE at most its registered 0.68 (the default for it) and TTL_MINUTES of exactly 320;
#                     STUDY_ID=holdcap-capacity-2026-12-12 runs the capacity study's 21 cells on the same terms with
#                     TTL_MINUTES of exactly 560 (docs/superpowers/specs/2026-12-12-holdcap-capacity-registration.md);
#                     with INTEGRATION=yes it then keeps the card for hack/eks-integration/run.sh's phases (OTel and
#                     billing against the study's own vLLM, then gateway HA), whose INTEGRATION_BUDGET seconds (default
#                     5400) are added to the card's deadline and to that TTL, 650 minutes at the default; the study's
#                     cells keep their own deadline, which ends that budget before the card's, and the phases' images
#                     are built and pushed before the card is bought
#                     STUDY=prefixroute instead buys two g5.xlarge On-Demand in the `gpu` group and runs the prefix-aware
#                     routing study (docs/superpowers/specs/2026-10-27-prefix-aware-routing-design.md); only on a cluster
#                     this session creates, never with SERVE, TRAIN or KEEP_UP, and needs TTL_MINUTES of at least 415 and gh
#                     STUDY=gpucase buys the same two nodes through the same gates and runs the GPU case instead
#                     (hack/prefix-route/2026-12-04-gpu-case/README.md): four of the frozen routing cells, Triton against
#                     plain vLLM, and Open WebUI through the gateway; the same conditions on Spot (GPUCASE_MAX_SPOT, default and most 0.80; g5.2xlarge for the Triton phase alone), TTL_MINUTES that covers the phases it names (the session refuses a shorter one and prints the minimum; TRITON_ROUNDS, default 4, and TRITON_SWEEPS set the Triton phase), and a passing Triton runtime check
#                     STUDY=e2e buys nothing: after the GitOps baseline it clears what Argo CD deployed and runs the
#                     control-plane end-to-end harness (hack/e2e-kind/run.sh) on the CPU node, with its images pushed to
#                     the four gpu-platform-e2e/* ECR repositories; never with SERVE, TRAIN or KEEP_UP, a clean tree, docker,
#                     and TTL_MINUTES of at least (E2E_BUDGET + 3000) / 60
#                     STUDY=release buys the one gpu_single card SERVE buys, under its price gate, and runs the model release
#                     gate against controller-rendered vLLM engines on it (hack/eks-serve/release-study/README.md): v1, a
#                     healthy, a slow and a never-Ready candidate, each restored to the saved spec; implies SERVE=yes and
#                     needs TTL_MINUTES of at least 252
#                     STUDY=failover buys two cards of one type on Spot in the `gpu` group.
#                     It runs the pinned serving failover study with the controller image built from HEAD.
#                     It implies SERVE=yes, refuses every other paid mode and KEEP_UP, and needs TTL_MINUTES of at least 665
#                     and FAILOVER_STUDY_CONFIRM=yes (hack/serving-failover/README.md).
#                     STUDY=sched buys two g4dn.xlarge on Spot in the `gpu` group and runs the GPU half of the scheduling policy
#                     study; it needs SCHED_CONFIRM, and hack/lib/sched-session.sh documents its settings and its other shape.
#                     STUDY=late buys two g5.xlarge on Spot in the `gpu` group and measures for which bursts a second engine
#                     comes too late; it needs LATE_CONFIRM, and hack/lib/late-session.sh documents its settings.
#                     STUDY=wronganswers buys two g5.xlarge on Spot in the `gpu` group and counts the answers a rollout sends
#                     from the wrong model; it needs WRONG_CONFIRM, and hack/lib/wrong-session.sh documents its settings.
#                     STUDY=kindstudies repeats on two t3.large, On-Demand or Spot and without a GPU, the studies that have run only on kind,
#                     first the metering of three gateway replicas; it needs STUDIES_CONFIRM, and hack/lib/studies-session.sh documents its settings.
#   INTEGRATION_ONLY  with INTEGRATION=yes and STUDY=holdcap, skip the registered cells and run only the integration
#                     phases on the study's serve-ready engine while keeping its STUDY_ID and Spot ceiling (default no)
#   INTEGRATION_AFTER with INTEGRATION=yes, keep the integration stack and run this command against it before teardown
#                     (default empty); TARGET, KCTX and EKSINT_RUN identify the stack
#   INTEGRATION_AFTER_BUDGET  seconds reserved for INTEGRATION_AFTER within INTEGRATION_BUDGET (default 3600)
#                     STUDY=observe buys the same one gpu_single card and runs three cells against controller-rendered
#                     vLLM on it (hack/eks-serve/observe-study/README.md): the GPU observability timeline and the sustained
#                     capacity ladder against the GitOps gateway, then, with Argo CD's applications cleared, the OTel
#                     collector fault cell with images of this commit; implies SERVE=yes, needs a clean tree, docker, the
#                     gpu-platform-e2e/* ECR repositories and TTL_MINUTES of at least (SERVE_BUDGET + 3600) / 60
#   RELEASE_CARDS     with STUDY=release, 1 (default) for the one gpu_single card, or 2 for two cards of the same type in
#                     the `gpu` group on Spot under the same price gate, where every release surges onto the second card
#                     (engine.rollout Surge) and the claim is that no probe fails; never with any other study
#   E2E_BUDGET        with STUDY=e2e, the seconds the harness may run before it is stopped (default 2100)
#   TENANT_BOUNDARY   with STUDY=e2e, set to `yes` to run the tenant boundary suite after the harness, still buying nothing
#                     but a second t3.large: two CPU workers, the VPC CNI enforcing NetworkPolicy in standard mode while
#                     the baseline and the harness run, then switched to strict mode by a second apply of the cluster
#                     root that may change only the vpc-cni add-on, then hack/tenant-boundary/run.sh and attacks.sh with
#                     TB_PLATFORM=eks (hack/tenant-boundary/2026-12-09-eks/README.md); TTL_MINUTES of at least
#                     (E2E_BUDGET + BOUNDARY_LAB_BUDGET + BOUNDARY_ATTACK_BUDGET + 5700) / 60
#   GATEWAY_HA        with STUDY=e2e, set to `yes` to run the gateway HA study (hack/gateway-ha/rehearse-kind.sh with
#                     TARGET=existing, registration docs/superpowers/specs/2026-12-12-gateway-ha-registration.md) after
#                     the harness, on CPU stubs, buying nothing but a second CPU worker of the default type; never with
#                     TENANT_BOUNDARY; TTL_MINUTES of at least (E2E_BUDGET + GATEWAY_HA_BUDGET + 3600) / 60
#   GATEWAY_HA_BUDGET with GATEWAY_HA, the seconds the study may take, its image builds and pushes included (default 9000)
#   BOUNDARY_LAB_BUDGET    with TENANT_BOUNDARY, the seconds run.sh may take (default 1200)
#   BOUNDARY_ATTACK_BUDGET with TENANT_BOUNDARY, the seconds attacks.sh may take, its image builds included (default 4200)
#   BOUNDARY_SUITES        with TENANT_BOUNDARY, lab and then attacks or contract (default "lab attacks");
#                          contract is attacks.sh with TB_SUITE=contract (hack/tenant-boundary/2026-12-12-contract/README.md)
#   BOUNDARY_CONTRACT_BUDGET with contract among them, the seconds it may take, its image builds and the real engine's load included (default 5400)
#   BOUNDARY_GPU      with contract among them, set to `yes` to buy one g5.xlarge in gpu_single on Spot, through the same
#                     price gate and GPU deadline SERVE uses, for the contract's real vLLM engine (TB_REAL=vllm), which
#                     the EKS contract scorer requires; the card is bought when the contract starts and scaled to zero
#                     when it ends
#   OTEL_LOAD         with STUDY=e2e, set to `yes` to run the OTel export check under load (hack/otel-load-kind.sh,
#                     TARGET=existing) on this cluster's CPU nodes after the harness, and after the tenant boundary suite
#                     when both are set, with the images the harness pushed, buying nothing; it records into $EXDIR/otel
#                     and adds (OTEL_BUDGET + 1900) / 60 to the TTL_MINUTES STUDY=e2e needs
#   OTEL_BUDGET       with OTEL_LOAD, the seconds the run may take (default 1800)
#   PREFIX_MAX_PRICE  with STUDY=prefixroute or gpucase, the most an On-Demand hour of one node may cost, or nothing is bought (default 1.40, and at most 1.40 for prefixroute, its registered ceiling)
#   MAX_SPOT_PRICE    with STUDY, the most an hour of the card may cost in any zone, or nothing is bought (default 1.00)
#   IMAGE_MIRROR_WAIVED  why this session may pull its large images through the NAT gateway, when the ECR mirror does not
#                     hold them (hack/mirror-public-images.sh fills it); unset, such a session is refused
#   SERVE             set to `yes` to buy one GPU and serve one request; needs TTL_MINUTES of about 180 and gh
#   TRAIN             set to `ddp` to buy two g5.xlarge in the `gpu` group and run the multi-Pod DDP arms on them with
#                     NCCL (docs/superpowers/specs/2026-10-16-nccl-groundwork-design.md, section 5); only on a cluster
#                     this session creates, never with SERVE or KEEP_UP, and needs TTL_MINUTES of about 180 and gh
#   APPROVED_TRAIN_SHA256  with TRAIN, the sha256 of experiments/cpu-ddp/train.py the run's registration approved
#   TRAIN_ARMS        with TRAIN, the arms to run, in order          (default: pass no-sync bad-address one-rank-fails)
#   TRAIN_MAX_PRICE   with TRAIN, the most an On-Demand hour of one node may cost, or nothing is bought (default 1.40)
#   TRAIN_AZ          with TRAIN, the one availability zone the nodes must be in, such as ap-northeast-2a; unset, they
#                     may land in any zone that offers the type, and the record says which (default: unset)
#   TRAIN=allreduce   instead buys ONE g5.12xlarge (four A10G) in the `gpu` group and runs experiment C's arms on it
#                     (docs/superpowers/specs/2026-10-27-four-gpu-nccl-design.md); the same conditions as ddp, and
#                     TTL_MINUTES of at least 310. TRAIN_MAX_PRICE defaults to 6.98 in this mode
#   APPROVED_BENCH_SHA256  with TRAIN=allreduce, the sha256 of experiments/multi-gpu-throughput/allreduce_bench.py
#   APPROVED_STEP_SHA256   with TRAIN=allreduce, the sha256 of experiments/multi-gpu-throughput/ddp_step_bench.py
#   NCCLTESTS_IMAGE   with TRAIN=allreduce, the nccl-tests image built from experiments/multi-gpu-throughput/nccl-tests,
#                     named by digest (repository@sha256:...)
#   TRAIN=restart     instead buys THREE g5.xlarge (TWO for RESTART_STAGE=realtrain) in the `gpu` group in ap-northeast-2a, builds the EFS volume, and runs the
#                     distributed restart session's registered cases (docs/superpowers/specs/2026-11-01-distributed-restart-design.md,
#                     "The paid session: apparatus"); needs TRAIN_AZ=ap-northeast-2a, APPROVED_TRAIN_SHA256 of
#                     experiments/distributed-restart/train.py, a clean tree, RESTART_STAGE, and a credential and
#                     TTL_MINUTES that cover its waits. The DRAFT registration is not approved, and nothing here is an approval
#   RESTART_STAGE     with TRAIN=restart, `smoke` (reference, no-rng-control, dcgm-1, terminate-wait-1: the first paid
#                     stage, inspected before anything else is bought) or `full` (every kind at hack/lib/restart-session.sh's
#                     RESTART_REPS) or `retarget` (reference, no-rng-control, rank-kill and dcgm twice each: the changes made
#                     after full, docs/superpowers/specs/2026-11-04-restart-retarget-design.md) or `realtrain` (a small GPT
#                     on Tiny Shakespeare, two baselines, the RNG control, rank-kill, hang and terminate-wait three times
#                     each on two nodes, docs/superpowers/specs/2026-12-12-restart-real-training-design.md; needs
#                     RESTART_CORPUS and TTL_MINUTES of at least 267); a stage whose TTL_MINUTES and destroy outlive a
#                     720-minute credential is refused
#   RESTART_CORPUS    with RESTART_STAGE=realtrain, the path of Tiny Shakespeare's input.txt on this machine, checked
#                     against its pinned sha256 before anything is built
# RESTART_ON_DEMAND explicitly approves On-Demand for RESTART_STAGE=realtrain because the paid GPU run otherwise uses Spot.
# RESTART_MAX_SPOT_PRICE caps a realtrain Spot node-hour at 0.80 by default because a higher price must stop the purchase.

set -euo pipefail

self="$(readlink -f "$0")"
cd "$(dirname "$0")/.." || exit 1
export PATH="$HOME/.local/bin:$PWD/bin:$PATH"

# A session that buys GPUs bounds each paid phase by a cgroup of its own, so it must own its cgroup first; started
# without one, it starts itself again under a delegated scope (docs/superpowers/specs/2026-11-05-paid-phase-supervisor-design.md).
# shellcheck source=hack/lib/phase-supervisor.sh
. hack/lib/phase-supervisor.sh || exit 1
# The two-card studies end through train_down so their scale-down is a supervised paid phase.
if [[ -n "${TRAIN:-}" || "${STUDY:-}" == prefixroute || "${STUDY:-}" == gpucase || "${STUDY:-}" == failover || "${STUDY:-}" == sched || "${STUDY:-}" == late || "${STUDY:-}" == wronganswers ]]; then
  phase_supervisor_enter bash "$self" "$@" || {
    echo "FATAL: TRAIN=${TRAIN:-} STUDY=${STUDY:-} cannot bound its paid phases, so nothing is bought" >&2
    exit 1
  }
fi
# The 300 s restart_gpu_budget adds for the calls around the GPU waits, divided among them as each phase's deadline:
# the scale-up, the node dump, Z2, the qualification's last read and the TTL's removal 30 s each, the scorer 60 s, and
# the scale-down WAIT_GPU_GONE plus 90 s for its six requests.
SESSION_CALL=30
SESSION_SCORE_CALL=60
SESSION_SCALE_DOWN_EXTRA=90

REGION="${REGION:-ap-northeast-2}"
CLUSTER="${CLUSTER:-gpu-platform}"
TTL_MINUTES="${TTL_MINUTES:-120}"
CLUSTER_DIR=infra/aws/cluster
ARGO_DIR=infra/aws/argo-bootstrap
EXDIR="${EXDIR:-ex/eks-session-$(date -u +%Y%m%dT%H%M%SZ)}"

mkdir -p "$EXDIR"
# Absolute from here, because the watchdog below runs detached and writes into it by this path.
#
# The watchdog prefixed $PWD to a relative EXDIR, so an absolute one became $PWD//abs/...: its pid file was never
# written, the session died for want of a kill switch, and the watchdog it had just started lived on, due to destroy
# whatever cluster existed TTL_MINUTES later (found 2026-10-22 by hack/test/check-train-session-refusals.sh).
EXDIR="$(cd "$EXDIR" && pwd)" || exit 1
log() {
  printf '%s  [session] %s\n' "$(date -u +%H:%M:%SZ)" "$*" | tee -a "$EXDIR/session.log"
}
die() { printf '%s  [session] FATAL: %s\n' "$(date -u +%H:%M:%SZ)" "$*" | tee -a "$EXDIR/session.log" >&2; exit 1; }
# Bash arithmetic evaluates TTL_MINUTES as an expression and awk reads only its leading number, so the deadline checks
# and the cost check below would price two different TTLs; whole minutes are the one form both read alike.
[[ "$TTL_MINUTES" =~ ^[1-9][0-9]*$ ]] || die "TTL_MINUTES must be a whole number of minutes, not '$TTL_MINUTES'"

# The teardown's checks and the kill switch's program, sourced before anything can need them.
# shellcheck source=hack/lib/session-teardown.sh
. hack/lib/session-teardown.sh || die "could not source hack/lib/session-teardown.sh"
# The session lease the cloud-side reaper acts on if this laptop cannot finish (session-cloud-safety design).
# shellcheck source=hack/lib/session-lease.sh
. hack/lib/session-lease.sh || die "could not source hack/lib/session-lease.sh"

failures=0
ok() {
  printf '   ok   %s\n' "$*" | tee -a "$EXDIR/session.log"
}
bad() {
  printf '   FAIL %s\n' "$*" | tee -a "$EXDIR/session.log" >&2
  failures=$((failures + 1))
}
# Claim tracking is shared so contract-only boundary sessions can declare that no claim is expected.
# shellcheck source=hack/lib/claim-volumes.sh
. hack/lib/claim-volumes.sh || die "could not source hack/lib/claim-volumes.sh"

[[ "${SESSION_CONFIRM:-}" == "yes" ]] || die "SESSION_CONFIRM=yes is required; this spends money"
[[ -n "${AWS_PROFILE:-}" ]] || die "AWS_PROFILE is required (gpu-lab; gpu-lab-ro cannot decrypt the state)"
export AWS_REGION="$REGION"

for t in terraform kubectl aws helm; do
  command -v "$t" >/dev/null 2>&1 || die "missing tool: $t"
done
# The failover CPU preflight reads the cluster with jq and bounds each check with timeout, and gpu_up and the paid runner
# parse with python3 on this host, so a missing tool refuses here and not after the cluster or the cards are billing.
if [[ "${STUDY:-}" == failover ]]; then
  # Refused here and not only by its runner, which starts after two cards are bought.
  [[ "${FAILOVER_STUDY_CONFIRM:-}" == yes ]] ||
    die "STUDY=failover buys two cards for hours; it needs FAILOVER_STUDY_CONFIRM=yes beside SESSION_CONFIRM (hack/serving-failover/README.md)"
  for t in jq timeout python3; do
    command -v "$t" >/dev/null 2>&1 || die "STUDY=failover needs $t"
  done
fi

# The endpoint is private by default, so this machine has to be named to reach the API at all.
#
# The address comes from AWS rather than from a variable, because a stale CIDR produces a cluster that builds
# perfectly and then refuses every request from here -- a failure that costs the full session to discover.
EGRESS_CIDR="${EGRESS_CIDR:-}"
if [[ -z "$EGRESS_CIDR" ]]; then
  ip="$(curl -fsS --max-time 15 https://checkip.amazonaws.com 2>/dev/null | tr -d '\n' || true)"
  [[ -n "$ip" ]] || die "could not determine this machine's public address; set EGRESS_CIDR"
  EGRESS_CIDR="$ip/32"
fi
# The address itself stays out of the log, because session logs are committed as evidence and this one is the operator's.
log "API endpoint will admit this machine's address only (/32)"

# The session installs no tools, so the ones that ran are part of the record: a rehearsal on other versions
# rehearses a different script, which is how a kubectl wait cost a paid run before.
# sed, not head: head exits after its lines, a producer still writing then takes SIGPIPE, and under pipefail that
# status would end the session here, before the kill switch is armed, with no message saying why.
# No session is recorded as having stopped this way; a 20,000-line producer into head -2 exits 141 under this shell's options.
{
  kubectl version --client 2>&1 | sed -n 1,2p
  helm version --short 2>&1
  terraform version 2>&1 | sed -n 1p
  aws --version 2>&1
} >"$EXDIR/tool-versions.txt"

# --- SERVE=yes: what must hold before anything is built ---------------------------------------------------
SERVE="${SERVE:-}"
NODEGROUP="${NODEGROUP:-gpu_single}"
SERVE_INSTANCE_TYPE="${SERVE_INSTANCE_TYPE:-g5.xlarge}"
# Both types carry one A10G; g5.2xlarge has twice the vCPU and memory.
# It is allowed because Seoul had no g5.xlarge Spot capacity on 2026-12-08 while g5.2xlarge did.
# Anything else is refused: the engine's node affinity, the price gate and the hold-cap sizing all assume one A10G.
case "$SERVE_INSTANCE_TYPE" in
  g5.xlarge | g5.2xlarge) ;;
  *) die "SERVE_INSTANCE_TYPE=$SERVE_INSTANCE_TYPE is not g5.xlarge or g5.2xlarge, the one-A10G types gpu_single serves on" ;;
esac
# How many cards the serving path buys in $NODEGROUP; only the two-card release gate raises it.
SERVE_CARDS=1
RELEASE_CARDS="${RELEASE_CARDS:-}"
# How the release gate's cards are bought, SPOT or ON_DEMAND; read only with STUDY=release, which defaults it to SPOT.
RELEASE_CAPACITY="${RELEASE_CAPACITY:-}"
# The On-Demand ceiling per card, an hour: g5.xlarge listed at $1.237 in ap-northeast-2 on 2026-12-10.
RELEASE_OD_MAX_PRICE=1.40
WAIT_GPU_NODE="${WAIT_GPU_NODE:-900}"
WAIT_GPU_PLUGIN="${WAIT_GPU_PLUGIN:-600}"
WAIT_GPU_GONE="${WAIT_GPU_GONE:-600}"
# Every bounded wait from the card's purchase to its verified end, so the deadline can be checked to cover them
# all: node, plugin, HoldCap, request, recovery, request again, scale-down. The runbook's defaults are read here
# so the sum is of the waits that will actually run.
SERVE_BUDGET=$((WAIT_GPU_NODE + WAIT_GPU_PLUGIN + ${WAIT_SERVE_READY:-1500} + 300 + ${WAIT_SERVE_RECOVER:-1500} + 300 + WAIT_GPU_GONE + 300))
# STUDY=observe selects only a registered full or reduced cell before any infrastructure can be bought.
OBSERVE_VARIANT="${OBSERVE_VARIANT:-full}"
case "$OBSERVE_VARIANT" in
  full)
    OBSERVE_BUDGET="${OBSERVE_BUDGET:-17400}"
    OTEL_FAULT_BUDGET="${OTEL_FAULT_BUDGET:-7200}"
    OBSERVE_CONTRACT=experiments/gateway-sustained-capacity/contract.json
    OTEL_FAULT_CONTRACT=experiments/otel-collector-fault/contract.json
    OTEL_FAULT_BLOCKS="control graceful abrupt control graceful abrupt control graceful abrupt"
    ;;
  reduced)
    OBSERVE_BUDGET="${OBSERVE_BUDGET:-11000}"
    OTEL_FAULT_BUDGET="${OTEL_FAULT_BUDGET:-3600}"
    OBSERVE_CONTRACT=experiments/gateway-sustained-capacity/contract-reduced.json
    OTEL_FAULT_CONTRACT=experiments/otel-collector-fault/contract-reduced.json
    OTEL_FAULT_BLOCKS="control graceful abrupt"
    ;;
  *) die "OBSERVE_VARIANT must be full or reduced, not '$OBSERVE_VARIANT'" ;;
esac
OTEL_FAULT_WAITS=2400
# The study replaces the request and the recovery with six cells of at most 25 minutes each and 15 minutes of
# setup (docs/superpowers/specs/2026-10-15-holdcap-on-the-product-path-design.md); the deadline must cover them.
STUDY="${STUDY:-}"
# Whether the operator named a ceiling, so a study whose registration fixes one can default to it.
MAX_SPOT_PRICE_SET="${MAX_SPOT_PRICE:+1}"
MAX_SPOT_PRICE="${MAX_SPOT_PRICE:-1.00}"
# Set by every mode that checks its credential's expiry, so the account check below pins that credential into the
# environment (restart_credential_pin) and terraform runs on the credential that was checked.
CREDENTIAL_PIN=""
INTEGRATION="${INTEGRATION:-no}"
INTEGRATION_ONLY="${INTEGRATION_ONLY:-no}"
INTEGRATION_BUDGET="${INTEGRATION_BUDGET:-5400}"
INTEGRATION_PHASES="${INTEGRATION_PHASES:-trace-bill ha}"
INTEGRATION_AFTER="${INTEGRATION_AFTER:-}"
INTEGRATION_AFTER_BUDGET="${INTEGRATION_AFTER_BUDGET:-3600}"
[[ "$INTEGRATION_AFTER_BUDGET" =~ ^[1-9][0-9]*$ ]] ||
  die "INTEGRATION_AFTER_BUDGET must be whole seconds, not '$INTEGRATION_AFTER_BUDGET'"
case "$INTEGRATION_ONLY" in
  no) ;;
  yes)
    [[ "$INTEGRATION" == yes ]] || die "INTEGRATION_ONLY=yes requires INTEGRATION=yes"
    [[ "$STUDY" == holdcap ]] || die "INTEGRATION_ONLY=yes requires STUDY=holdcap"
    ;;
  *) die "INTEGRATION_ONLY must be yes or no, not '$INTEGRATION_ONLY'" ;;
esac
[[ -z "$INTEGRATION_AFTER" || "$INTEGRATION" == yes ]] || die "INTEGRATION_AFTER requires INTEGRATION=yes"
case "$INTEGRATION" in
  no) INTEGRATION_BUDGET=0 ;;
  yes)
    [[ "$INTEGRATION_BUDGET" =~ ^[1-9][0-9]*$ ]] || die "INTEGRATION_BUDGET must be whole seconds, not '$INTEGRATION_BUDGET'"
    RELEASE_BUDGET_S="${RELEASE_BUDGET_S:-300}"
    [[ "$RELEASE_BUDGET_S" =~ ^[1-9][0-9]*$ ]] || die "RELEASE_BUDGET_S must be whole seconds, not '$RELEASE_BUDGET_S'"
    # shellcheck source=hack/eks-integration/budgets.sh
    . hack/eks-integration/budgets.sh || die "could not source hack/eks-integration/budgets.sh"
    integration_phase_budget=0
    for integration_phase in $INTEGRATION_PHASES; do
      phase_budget="$(budget_of "$integration_phase")"
      [[ -n "$phase_budget" ]] || die "INTEGRATION_PHASES entry '$integration_phase' has no budget"
      integration_phase_budget=$((integration_phase_budget + phase_budget))
    done
    integration_after_required=0
    [[ -n "$INTEGRATION_AFTER" ]] && integration_after_required=$INTEGRATION_AFTER_BUDGET
    integration_required_budget=$((integration_phase_budget + RELEASE_BUDGET_S + integration_after_required))
    if ((INTEGRATION_BUDGET < integration_required_budget)); then
      if ((integration_after_required > 0)); then
        die "INTEGRATION_BUDGET=$INTEGRATION_BUDGET is less than $integration_required_budget: phase budgets total $integration_phase_budget, RELEASE_BUDGET_S=$RELEASE_BUDGET_S, and INTEGRATION_AFTER_BUDGET=$integration_after_required"
      fi
      die "INTEGRATION_BUDGET=$INTEGRATION_BUDGET is less than $integration_required_budget: phase budgets total $integration_phase_budget and RELEASE_BUDGET_S=$RELEASE_BUDGET_S"
    fi
    [[ "$STUDY" == holdcap ]] || die "INTEGRATION=yes runs on the hold-cap study's card, so it needs STUDY=holdcap"
    ;;
  *) die "INTEGRATION must be yes or no, not '$INTEGRATION'" ;;
esac
case "$STUDY" in
  "") ;;
  # STUDY_ID picks the registered run; the repeat runs its six cells three times, so the deadline covers eighteen.
  holdcap)
    SERVE=yes
    HOLDCAP_STUDY_ID="${STUDY_ID:-holdcap-product-transfer-bound-off-2026-10-21}"
    # shellcheck source=hack/eks-serve/holdcap-study/lib.sh
    . hack/eks-serve/holdcap-study/lib.sh || die "could not source hack/eks-serve/holdcap-study/lib.sh"
    HOLDCAP_REPEATS="$(holdcap_repeats "$HOLDCAP_STUDY_ID")" ||
      die "STUDY_ID=$HOLDCAP_STUDY_ID is not a registered run of the hold-cap study"
    # Three blocks of the study's arms: six cells for the hold-cap runs, nine for the GPU-hours-saved study.
    HOLDCAP_CELLS=$((3 * $(holdcap_arms "$HOLDCAP_STUDY_ID" | wc -w)))
    holdcap_cells_budget=0
    if [[ "$INTEGRATION_ONLY" != yes ]]; then
      holdcap_cells_budget=$((HOLDCAP_CELLS * HOLDCAP_REPEATS * $(holdcap_cell_budget "$HOLDCAP_STUDY_ID")))
    fi
    SERVE_BUDGET=$((WAIT_GPU_NODE + WAIT_GPU_PLUGIN + ${WAIT_SERVE_READY:-1500} + 900 + holdcap_cells_budget + WAIT_GPU_GONE + 300))
    # The integration phases run on the study's card after its cells, so the card's deadline and the TTL carry their
    # budget on top of the study's; only the capacity study was planned with them.
    if [[ "$INTEGRATION" == yes ]]; then
      [[ "$HOLDCAP_STUDY_ID" == "$CAPACITY_STUDY_ID" ]] ||
        die "INTEGRATION=yes is planned only after STUDY_ID=$CAPACITY_STUDY_ID, not $HOLDCAP_STUDY_ID"
      SERVE_BUDGET=$((SERVE_BUDGET + INTEGRATION_BUDGET))
    fi
    # A registration that fixes its card's price and TTL computed its worst-case bill from them, so neither may be raised.
    # The type is fixed with them, since the price gate reads the type and a g5.2xlarge is priced differently.
    study_spot="$(holdcap_max_spot "$HOLDCAP_STUDY_ID")"
    if [[ -n "$study_spot" ]]; then
      [[ -n "$MAX_SPOT_PRICE_SET" ]] || MAX_SPOT_PRICE="$study_spot"
      awk -v p="$MAX_SPOT_PRICE" -v c="$study_spot" 'BEGIN { exit !(p ~ /^[0-9]+(\.[0-9]+)?$/ && p + 0 <= c + 0) }' ||
        die "STUDY_ID=$HOLDCAP_STUDY_ID registers a Spot ceiling of \$$study_spot an hour; MAX_SPOT_PRICE=$MAX_SPOT_PRICE is above it or not a price"
      [[ "$SERVE_INSTANCE_TYPE" == g5.xlarge ]] ||
        die "STUDY_ID=$HOLDCAP_STUDY_ID registers g5.xlarge; SERVE_INSTANCE_TYPE=$SERVE_INSTANCE_TYPE was not priced by it"
    fi
    # The price gate reads SERVE_INSTANCE_TYPE for gpu_single, so a NODEGROUP named by hand would scale a group nobody
    # priced: the `gpu` group defaults to an On-Demand g4dn.12xlarge.
    [[ "$NODEGROUP" == gpu_single ]] ||
      die "STUDY=holdcap buys one card in gpu_single; NODEGROUP=$NODEGROUP would scale a group the price gate did not price"
    study_ttl="$(holdcap_max_ttl "$HOLDCAP_STUDY_ID")"
    if [[ "$INTEGRATION_ONLY" != yes ]]; then
      # The phases' minutes are the owner's addition to the registered ceiling, not the registration's, so the record says
      # the study's own bound and the integration's apart.
      [[ -n "$study_ttl" ]] && study_ttl=$((study_ttl + (INTEGRATION_BUDGET + 59) / 60))
      if [[ -n "$study_ttl" ]] && ((TTL_MINUTES > study_ttl)); then
        die "STUDY_ID=$HOLDCAP_STUDY_ID computed its cost ceiling for TTL_MINUTES of at most $study_ttl; it is $TTL_MINUTES"
      fi
    fi
    ;;
  # Two engines on two cards: the `gpu` group at two nodes, bought and released by the same gates TRAIN=ddp uses,
  # because gpu_single's max_size is 1. Node join, plugin, 900 s of setup, the engines' first start outside every
  # cell (run.sh's FIRST_START, 1,500 s), twelve cells of 1,500 s and the scale-down.
  prefixroute)
    PREFIX_GPU_BUDGET=$((WAIT_GPU_NODE + WAIT_GPU_PLUGIN + 900 + 1500 + 12 * 1500 + WAIT_GPU_GONE + 300))
    ;;
  # The GPU case on the same two cards: node join, plugin, setup, the scale-down, and then only the phases selected by
  # GPUCASE_PHASES: routing is the engines' first start and four cells of 1,500 s, Open WebUI is run.sh's OWUI_BUDGET
  # (1,500 s), and Triton is the cards' release (RELEASE_BUDGET, 300 s) and its TRITON_BUDGET.
  # A Triton-only session therefore does not hold the cards open for the 9,000 s of phases it never runs.
  # With all three phases the sum is what it was before the phases were counted.
  gpucase)
    # A sweep count outside triton.sh's 1 to 5 would only be refused after the cards are bought, so it is refused here.
    TRITON_SWEEPS="${TRITON_SWEEPS:-1}"
    [[ "$TRITON_SWEEPS" =~ ^[1-5]$ ]] || die "STUDY=gpucase: TRITON_SWEEPS must be 1 to 5, not '$TRITON_SWEEPS'"
    TRITON_ROUNDS="${TRITON_ROUNDS:-4}"
    [[ "$TRITON_ROUNDS" =~ ^[246]$ ]] || die "STUDY=gpucase: TRITON_ROUNDS must be 2, 4 or 6, not '$TRITON_ROUNDS'"
    export TRITON_SWEEPS TRITON_ROUNDS
    # triton.sh's own waits, read from it, so the card budget cannot drift from what the runner waits for.
    triton_const() { sed -nE "s/^$1=([0-9]+)$/\1/p" hack/eks-serve/gpu-case/triton.sh; }
    # The reserve each phase of run.sh keeps for its runner's stop, passed to it as TEARDOWN_RESERVE.
    GPUCASE_RESERVE=600
    TRITON_ROUND=$(($(triton_const WAIT_READY) + $(triton_const ROUND_SETUP) + $(triton_const SWEEP_BUDGET) * TRITON_SWEEPS))
    ((TRITON_ROUND > 0)) || die "STUDY=gpucase: could not read the round budget from hack/eks-serve/gpu-case/triton.sh"
    PREFIX_GPU_BUDGET=$((WAIT_GPU_NODE + WAIT_GPU_PLUGIN + 900 + WAIT_GPU_GONE + 300))
    # gpu-case/run.sh splits GPUCASE_PHASES on any whitespace, so the list is split the same way once, here, and every
    # check below and the runner read these words.
    # A first-line read or a match between single spaces once let a newline or a tab hide a phase from one check while
    # the runner still ran it.
    read -r -d '' -a GPUCASE_PHASE_LIST <<<"${GPUCASE_PHASES:-routing owui triton}" || true
    ((${#GPUCASE_PHASE_LIST[@]})) || die "STUDY=gpucase: GPUCASE_PHASES names no phase, so the cards would be bought for nothing"
    export GPUCASE_PHASES="${GPUCASE_PHASE_LIST[*]}"
    # Each phase costs what run.sh's phase_cost counts for it, and check-gpucase-pool-phase.sh compares the two: every
    # phase also keeps run.sh's 60 s guard of the cards and its own GPUCASE_RESERVE for a stop, counted once each here.
    for phase in "${GPUCASE_PHASE_LIST[@]}"; do
      PREFIX_GPU_BUDGET=$((PREFIX_GPU_BUDGET + 60 + GPUCASE_RESERVE))
      case "$phase" in
        # Four cells after the engines' first start, then 150 s for the collector's deletion.
        routing) PREFIX_GPU_BUDGET=$((PREFIX_GPU_BUDGET + 1500 + 4 * 1500 + 150)) ;;
        # The routing 2x2: the same first start, eight cells of the same 1,500 s and the same deletion.
        routing2x2) PREFIX_GPU_BUDGET=$((PREFIX_GPU_BUDGET + 1500 + 8 * 1500 + 150)) ;;
        owui) PREFIX_GPU_BUDGET=$((PREFIX_GPU_BUDGET + 1500)) ;;
        # The cards' release, then TRITON_ROUNDS rounds, as run.sh's TRITON_BUDGET counts them.
        triton) PREFIX_GPU_BUDGET=$((PREFIX_GPU_BUDGET + 300 + TRITON_ROUNDS * TRITON_ROUND)) ;;
        # The pooled-against-dedicated study: the cards' release, its engines' first start, six cells of 1,200 s, the
        # cards' release after it and the collector's deletion.
        pool) PREFIX_GPU_BUDGET=$((PREFIX_GPU_BUDGET + 300 + 1500 + 6 * 1200 + 300 + 150)) ;;
        *) die "STUDY=gpucase: GPUCASE_PHASES names '$phase', which is not routing, routing2x2, owui, triton or pool" ;;
      esac
    done
    # A phase named twice would buy a second study that refuses the first one's output directory, and run.sh finds a
    # phase's deadline by its name, so both copies would get the first one's.
    named=" "
    for phase in "${GPUCASE_PHASE_LIST[@]}"; do
      [[ "$named" == *" $phase "* ]] && die "STUDY=gpucase: GPUCASE_PHASES names $phase twice; each phase runs once a session"
      named="$named$phase "
    done
    # gpu-case/run.sh runs one routing study per session and skips the 2x2 when both are named.
    # Refusing the pair here costs nothing; finding it out in run.sh costs the cards and the first study.
    # The words are compared one by one, because a pattern over the joined list missed the two side by side.
    routing_named=0 routing2x2_named=0
    for phase in "${GPUCASE_PHASE_LIST[@]}"; do
      [[ "$phase" == routing ]] && routing_named=1
      [[ "$phase" == routing2x2 ]] && routing2x2_named=1
    done
    ((routing_named && routing2x2_named)) &&
      die "STUDY=gpucase: GPUCASE_PHASES names both routing and routing2x2; one session runs one routing study"
    # Open WebUI runs on the routing engines, which the pool and Triton phases delete to free both cards.
    # Restoring them would be a fresh first start of up to 1,500 s on paid cards that no budget counts, so the order is
    # refused here, before any purchase, instead.
    # A routing phase in between starts them again on its own budget, so it clears the refusal.
    cleared=""
    for phase in "${GPUCASE_PHASE_LIST[@]}"; do
      [[ "$phase" == owui && -n "$cleared" ]] &&
        die "STUDY=gpucase: GPUCASE_PHASES runs owui after $cleared, which deletes the routing engines owui runs on"
      [[ "$phase" == pool || "$phase" == triton ]] && cleared="${cleared:-$phase}"
      [[ "$phase" == routing || "$phase" == routing2x2 ]] && cleared=""
    done
    ;;
  # The release gate on the one card: its GitOps engine is removed before the purchase, so the card's budget is the
  # node, the plugin, the gate's own release_budget and the scale-down; serve-ready is not run.
  release)
    SERVE=yes
    # shellcheck source=hack/eks-serve/release-study/lib.sh
    . hack/eks-serve/release-study/lib.sh || die "could not source hack/eks-serve/release-study/lib.sh"
    SERVE_BUDGET=$((WAIT_GPU_NODE + WAIT_GPU_PLUGIN + RELEASE_PREPARE_S + $(release_budget) + WAIT_GPU_GONE + 300))
    # The price gate reads SERVE_INSTANCE_TYPE and terraform sizes the group this study chooses, so a NODEGROUP named by
    # hand would scale a group nobody priced: the `gpu` group defaults to an On-Demand g4dn.12xlarge.
    [[ "$NODEGROUP" == gpu_single ]] ||
      die "STUDY=release buys from the group RELEASE_CARDS chooses; NODEGROUP=$NODEGROUP would scale a group the price gate did not price"
    # A paid run with a rehearsal's shortened wait or corrupted saved spec would be scored only after the card was used.
    [[ -z "${REHEARSAL:-}${WAIT_S:-}${CORRUPT_LKG:-}" ]] ||
      die "STUDY=release refuses REHEARSAL, WAIT_S and CORRUPT_LKG: they belong to the kind rehearsal, not to a paid run"
    RELEASE_CARDS="${RELEASE_CARDS:-1}"
    case "$RELEASE_CARDS" in
      1) ;;
      # gpu_single's max_size is 1, so the second card comes from the `gpu` group, which TRAIN and the GPU case buy two of.
      # The surge holds both cards only while a release rolls out, but the group bills for both the whole time, so the
      # deadline is the same and the cost is twice the one card's.
      2)
        NODEGROUP=gpu
        SERVE_CARDS=2
        ;;
      *) die "STUDY=release: RELEASE_CARDS must be 1 or 2, not '$RELEASE_CARDS'" ;;
    esac
    export RELEASE_CARDS
    # Spot is what the registration first chose; On-Demand is its amendment before attempt 3, which lost no card to the
    # market (hack/eks-serve/release-study/README.md).
    # gpu_single is Spot in the cluster root with no variable to change it, so On-Demand cards always come from the
    # `gpu` group, which terraform then sizes for the card count and buys On-Demand.
    RELEASE_CAPACITY="${RELEASE_CAPACITY:-SPOT}"
    case "$RELEASE_CAPACITY" in
      SPOT) ;;
      ON_DEMAND) NODEGROUP=gpu ;;
      *) die "STUDY=release: RELEASE_CAPACITY must be SPOT or ON_DEMAND, not '$RELEASE_CAPACITY'" ;;
    esac
    export RELEASE_CAPACITY
    ;;
  # The failover budget is derived from each bounded wait the registered EKS flow executes.
  failover)
    SERVE=yes
    FAILOVER_MAX_SPOT_PRICE=0.68
    [[ -n "$MAX_SPOT_PRICE_SET" ]] || MAX_SPOT_PRICE="$FAILOVER_MAX_SPOT_PRICE"
    awk -v p="$MAX_SPOT_PRICE" -v c="$FAILOVER_MAX_SPOT_PRICE" 'BEGIN { exit !(p ~ /^[0-9]+(\.[0-9]+)?$/ && p + 0 <= c + 0) }' ||
      die "STUDY=failover fixes a Spot ceiling of \$$FAILOVER_MAX_SPOT_PRICE an hour; MAX_SPOT_PRICE=$MAX_SPOT_PRICE is above it or not a price"
    # shellcheck source=hack/lib/train-session.sh
    . hack/lib/train-session.sh || die "could not source hack/lib/train-session.sh"
    # The runner's own library adds up every wait run.sh makes, its preparation, each repetition's setup and measurement
    # and the cleanup's reserve, so the TTL cannot fall behind the runner.
    # In a shell of its own, because the library's names are the runner's and not this session's.
    FAILOVER_RUNNER_BUDGET=$(bash -c '. hack/serving-failover/lib.sh && study_budget_s') && [[ "$FAILOVER_RUNNER_BUDGET" =~ ^[1-9][0-9]*$ ]] ||
      die "STUDY=failover could not add up the runner's budget"
    # The runner that is paid for is the committed one, so its budget and what it does must not be another's.
    [[ -z "$(git status --porcelain -- hack/serving-failover 2>&1)" ]] || die "STUDY=failover needs hack/serving-failover as it is committed"
    # gpu_up caps node arrival at WAIT_GPU_NODE and plugin readiness at WAIT_GPU_PLUGIN.
    # failover_handoff ends the runner's own deadline 600 seconds before GPU_DEADLINE, beyond the reserve its cleanup keeps.
    # The TTL must preserve the supervised scale-down after GPU_DEADLINE because the failover paid phase may use all earlier time.
    # Rounding the scale-down interval to whole minutes keeps GPU_DEADLINE far enough ahead of KILL_AT for every request allowance.
    FAILOVER_HANDOFF_MARGIN=600
    # The CPU preflight's 1,680 s bound shares the 3,000 s pre-card allowance, because four past sessions took 14 to 16 minutes from terraform apply to the scale call.
    # If those steps overrun the allowance, gpu_up's remaining-time gate refuses before buying, so the TTL and worst case stay as derived.
    FAILOVER_PRE_CARD_ALLOWANCE=3000
    FAILOVER_SCALE_DOWN_BUDGET=$((WAIT_GPU_GONE + SESSION_SCALE_DOWN_EXTRA))
    FAILOVER_POST_CARD_ALLOWANCE=$FAILOVER_SCALE_DOWN_BUDGET
    SERVE_BUDGET=$((WAIT_GPU_NODE + WAIT_GPU_PLUGIN + FAILOVER_RUNNER_BUDGET + FAILOVER_HANDOFF_MARGIN))
    FAILOVER_MIN_TTL=$(((SERVE_BUDGET + FAILOVER_PRE_CARD_ALLOWANCE + FAILOVER_POST_CARD_ALLOWANCE + 59) / 60))
    ((TTL_MINUTES >= FAILOVER_MIN_TTL)) ||
      die "STUDY=failover needs TTL_MINUTES of at least $FAILOVER_MIN_TTL for its waits; it is $TTL_MINUTES"
    [[ "${KEEP_UP:-}" != yes ]] || die "STUDY=failover refuses KEEP_UP=yes because its cluster changes must be torn down"
    [[ -z "${TRAIN:-}" ]] || die "STUDY=failover refuses TRAIN=${TRAIN}; run one paid mode"
    [[ "$NODEGROUP" == gpu_single ]] ||
      die "STUDY=failover buys from the gpu group it prices; NODEGROUP=$NODEGROUP would scale a group the price gate did not price"
    [[ -z "$RELEASE_CARDS" ]] || die "STUDY=failover fixes two cards and does not read RELEASE_CARDS"
    # The runner refuses any other type, and by then two of them would be billing.
    [[ "$SERVE_INSTANCE_TYPE" == g5.xlarge ]] || die "STUDY=failover is registered on g5.xlarge, not SERVE_INSTANCE_TYPE=$SERVE_INSTANCE_TYPE"
    RELEASE_CARDS=2
    SERVE_CARDS=2
    NODEGROUP=gpu
    case "$RELEASE_CAPACITY" in
      "" | SPOT) RELEASE_CAPACITY=SPOT ;;
      ON_DEMAND) die "STUDY=failover runs on Spot only and refuses RELEASE_CAPACITY=ON_DEMAND" ;;
      *) die "STUDY=failover runs on Spot only and refuses RELEASE_CAPACITY=$RELEASE_CAPACITY" ;;
    esac
    export RELEASE_CARDS RELEASE_CAPACITY
    ;;
  # The three observability cells on the one card: the runner's two cells, then the collector fault cell, whose
  # clearing, image push, plugin and engine start are all inside its own budget.
  observe)
    SERVE=yes
    log "observe variant: $OBSERVE_VARIANT"
    [[ "$NODEGROUP" == gpu_single ]] ||
      die "STUDY=observe buys the one gpu_single card the price gate prices; NODEGROUP=$NODEGROUP would scale another group"
    [[ -z "${REHEARSAL:-}${REHEARSAL_SCALE:-}${ENGINE_FILE:-}${ENGINE_WAIT_S:-}" ]] ||
      die "STUDY=observe refuses REHEARSAL, REHEARSAL_SCALE, ENGINE_FILE and ENGINE_WAIT_S: they belong to the kind rehearsal"
    SERVE_BUDGET=$((WAIT_GPU_NODE + WAIT_GPU_PLUGIN + OBSERVE_BUDGET + OTEL_FAULT_BUDGET + OTEL_FAULT_WAITS + WAIT_GPU_GONE + 300))
    ;;
  # The control-plane end-to-end harness on the CPU node; it buys nothing, so it has no GPU budget.
  e2e) ;;
  # Their settings and gates are in hack/lib/sched-session.sh, hack/lib/late-session.sh, hack/lib/wrong-session.sh and hack/lib/studies-session.sh and run below, once the variables they fill exist.
  sched | late | wronganswers | kindstudies) ;;
  *) die "STUDY=$STUDY is not a study this session runs (holdcap, prefixroute, gpucase, release, failover, observe, e2e, sched, late, wronganswers, kindstudies)" ;;
esac
# A card count the session would ignore must not read as a two-card run.
[[ "$STUDY" == release || "$STUDY" == failover || -z "$RELEASE_CARDS" ]] || die "RELEASE_CARDS is read only with STUDY=release, not STUDY=${STUDY:-none}"
# A purchase type the session would ignore must not read as an On-Demand run either.
[[ "$STUDY" == release || "$STUDY" == failover || -z "$RELEASE_CAPACITY" ]] ||
  die "RELEASE_CAPACITY is read only with STUDY=release, not STUDY=${STUDY:-none}"

# release_on_demand_gates WHEN: the On-Demand list price of the release card against its ceiling, and the On-Demand G and
# VT quota's room for every card, each appended to the session's evidence under WHEN; prints one line, or why it refused.
# The Spot price the serving path reads is not what an On-Demand card costs, so it is neither read nor written here.
release_on_demand_gates() {
  local when="$1" price quota vcpu
  price="$(train_price_gate "$REGION" "$SERVE_INSTANCE_TYPE" "$RELEASE_OD_MAX_PRICE")" || {
    printf '%s: refused: %s\n' "$when" "$price" >>"$EXDIR/on-demand-price.txt"
    echo "$price"
    return 1
  }
  printf '%s: %s\n' "$when" "$price" >>"$EXDIR/on-demand-price.txt"
  vcpu="$(aws ec2 describe-instance-types --region "$REGION" --instance-types "$SERVE_INSTANCE_TYPE" \
    --query 'InstanceTypes[0].VCpuInfo.DefaultVCpus' --output text 2>&1)"
  [[ "$vcpu" =~ ^[1-9][0-9]*$ ]] || {
    echo "could not read $SERVE_INSTANCE_TYPE's default vCPU: ${vcpu:0:200}"
    return 1
  }
  quota="$(train_quota_gate "$REGION" $((vcpu * SERVE_CARDS)))" || {
    echo "$quota"
    return 1
  }
  echo "$price; $quota"
}
# Exported after the study chose its group, so the runbook's S2 compares the engine's node against the group bought.
export SERVE_INSTANCE_TYPE SERVE_NODEGROUP="$NODEGROUP"
if [[ "$SERVE" == yes ]]; then
  # The build, the baseline and the destroy are measured at 25 minutes for the whole 2026-09-25 cycle; an hour
  # is allowed for them here, on top of the card's budget.
  serve_ttl_min=$(((SERVE_BUDGET + 3600 + 59) / 60))
  if ((TTL_MINUTES * 60 < SERVE_BUDGET + 3600)); then
    die "SERVE=yes needs TTL_MINUTES of at least $serve_ttl_min for its waits; it is $TTL_MINUTES"
  fi
  if [[ "$INTEGRATION_ONLY" == yes ]] && ((TTL_MINUTES > serve_ttl_min + 30)); then
    die "INTEGRATION_ONLY TTL_MINUTES ceiling is $((serve_ttl_min + 30)); it is $TTL_MINUTES (minimum $serve_ttl_min plus 30 minutes)"
  fi
  # A study holds the card for hours, and the watchdog's destroy runs on this machine with this credential, so one
  # that expires first leaves the cluster and its NAT gateway billing with only the AWS-side GPU deadline to stop the
  # card; the repeat's 590 minutes are longer than many sign-ins last.
  if [[ "$STUDY" == holdcap || "$STUDY" == release || "$STUDY" == failover || "$STUDY" == observe ]]; then
    # shellcheck source=hack/lib/restart-session.sh
    . hack/lib/restart-session.sh || die "could not source hack/lib/restart-session.sh"
    why="$(restart_credential_refusal $((TTL_MINUTES + KILL_DESTROY_MINUTES)))" || die "STUDY=$STUDY: $why"
    log "$why"
    CREDENTIAL_PIN=yes
  fi
  # An On-Demand card dearer than its ceiling, or one the quota has no room for, is refused before the cluster bills;
  # gpu_up reads both again at the purchase.
  if [[ "$STUDY" == release && "$RELEASE_CAPACITY" == ON_DEMAND ]]; then
    # shellcheck source=hack/lib/train-session.sh
    . hack/lib/train-session.sh || die "could not source hack/lib/train-session.sh"
    why="$(release_on_demand_gates before-build)" || die "STUDY=release RELEASE_CAPACITY=ON_DEMAND: $why"
    log "STUDY=release RELEASE_CAPACITY=ON_DEMAND: $why"
  fi
fi

# --- TRAIN=ddp: what must hold before anything is built ---------------------------------------------------
#
# docs/superpowers/specs/2026-10-16-nccl-groundwork-design.md, section 5. The gates are functions in
# hack/lib/train-session.sh, tested by hack/test/check-train-session-lib.sh; this file only orders them.
TRAIN="${TRAIN:-}"
TRAIN_GROUP=gpu
TRAIN_INSTANCE_TYPE=g5.xlarge
TRAIN_NODES=2
TRAIN_NS=train-a
TRAIN_QUEUE=gpu-train-a
TRAIN_APP=gpu-platform-training
# The class config/training's quota policy names, and the card a g5.xlarge carries; the admission policy requires one.
TRAIN_GPU_CLASS=a10g
# What each node must advertise, and how many Pods the qualification job has; TRAIN=allreduce changes both.
TRAIN_GPUS_PER_NODE=1
TRAIN_QUAL_PODS=2
# Whether the operator named a ceiling, so a mode's own default applies only when nobody did.
TRAIN_MAX_PRICE_SET="${TRAIN_MAX_PRICE:+1}"
TRAIN_MAX_PRICE="${TRAIN_MAX_PRICE:-1.40}"
RESTART_MAX_SPOT_PRICE="${RESTART_MAX_SPOT_PRICE:-0.80}"
# Experiment C (TRAIN=allreduce): its price ceiling is the g5.12xlarge On-Demand list price read on 2026-10-26,
# $6.97442, rounded up to the cent, so any rise in the price refuses and the budget the owner approved stays the one
# that is spent (docs/superpowers/specs/2026-10-27-four-gpu-nccl-design.md, "Budget").
AR_MAX_PRICE_DEFAULT=6.98
# The registered per-job budget, and the warm job's wait; both are conventions the registration states.
AR_JOB_BUDGET=240
WAIT_WARM="${WAIT_WARM:-900}"
TRAIN_ARMS="${TRAIN_ARMS:-pass no-sync bad-address one-rank-fails}"
TRAIN_AZ="${TRAIN_AZ:-}"
# pytorch/pytorch:2.5.1-cuda12.4-cudnn9-runtime, the torch the CPU image installs, with CUDA; read from Docker Hub on
# 2026-10-22 as a single linux/amd64 manifest of 3,337,937,647 compressed bytes, which each node pulls once.
TRAIN_IMAGE=docker.io/pytorch/pytorch@sha256:c8268a92a69bd500f8be0e665b2630ee006dadaf7bfbc24249141b15ff622755
WAIT_TRAIN_SYNC="${WAIT_TRAIN_SYNC:-600}"
WAIT_TRAIN_QUEUE="${WAIT_TRAIN_QUEUE:-300}"
WAIT_QUAL_HELD="${WAIT_QUAL_HELD:-300}"
# The qualification job is the first to pull the image, so its wait covers the pull on both nodes.
WAIT_QUAL_RUN="${WAIT_QUAL_RUN:-1500}"
# The registered budget per arm, as the kind harness's, and a minute each for its submission and its collection.
TRAIN_ARM_BUDGET=300
TF_TRAIN_VARS=""
# The study's collector requests a whole CPU, and since Kueue joined the product the manifests' requests leave one t3.large less than that.
# On 2026-12-07 the collector never became Ready and the study stopped before its first cell.
# A second node of the same type gives it room without changing the type run 3 measured on.
if [[ "$STUDY" == holdcap ]]; then
  # The card is bought by terraform's gpu_single group, so the type the price gate checked has to reach it too.
  # Without this a session priced g5.2xlarge would still buy g5.xlarge, the type the variable defaults to.
  TF_TRAIN_VARS="-var=cpu_node_count=2 -var=gpu_single_node_instance_type=$SERVE_INSTANCE_TYPE"
  log "terraform variables for every apply and destroy: $TF_TRAIN_VARS"
fi
# The release gate buys the same gpu_single card, so the priced type must reach terraform too.
# Its client Pod asks for a tenth of a CPU, so it keeps the one CPU node the cluster root defaults to.
# Two cards come from the `gpu` group, which must then be sized for two, of the priced type, and on Spot, as the price
# gate assumed: the group's own default is On-Demand.
if [[ "$STUDY" == release || "$STUDY" == failover ]]; then
  # On-Demand takes the `gpu` group for one card too, since gpu_single has no purchase-type variable.
  if [[ "$RELEASE_CARDS" == 2 || "$RELEASE_CAPACITY" == ON_DEMAND ]]; then
    TF_TRAIN_VARS="-var=gpu_node_instance_type=$SERVE_INSTANCE_TYPE -var=gpu_max_nodes=$SERVE_CARDS -var=gpu_capacity_type=$RELEASE_CAPACITY"
  else
    TF_TRAIN_VARS="-var=gpu_single_node_instance_type=$SERVE_INSTANCE_TYPE"
  fi
  log "terraform variables for every apply and destroy: $TF_TRAIN_VARS"
fi
case "$TRAIN" in
  "") ;;
  ddp)
    [[ -z "$SERVE$STUDY" ]] || die "TRAIN=ddp with SERVE or STUDY would buy GPUs in two groups under one deadline; run one"
    # shellcheck source=hack/lib/train-session.sh
    . hack/lib/train-session.sh
    # shellcheck source=hack/lib/ddp-arms.sh
    . hack/lib/ddp-arms.sh
    # The code that runs is the code that was approved, checked before anything is bought for it; the analyzer
    # checks the same hash again, from what each rank recorded.
    [[ "${APPROVED_TRAIN_SHA256:-}" =~ ^[0-9a-f]{64}$ ]] ||
      die "TRAIN=ddp needs APPROVED_TRAIN_SHA256, the train.py hash the run's registration approved"
    train_sha="$(sha256sum experiments/cpu-ddp/train.py | cut -d' ' -f1)"
    [[ "$train_sha" == "$APPROVED_TRAIN_SHA256" ]] ||
      die "experiments/cpu-ddp/train.py is $train_sha, not the approved $APPROVED_TRAIN_SHA256"
    why="$(train_node_count_refusal "$TRAIN_NODES")" || die "$why"
    why="$(train_zone_refusal "$TRAIN_AZ")" || die "$why"
    log "TRAIN_AZ: $why"
    n_arms=0
    for arm in $TRAIN_ARMS; do
      ddp_arm_env "$arm" >/dev/null || die "TRAIN_ARMS names $arm, which is not an arm (pass no-sync bad-address one-rank-fails)"
      n_arms=$((n_arms + 1))
    done
    ((n_arms > 0)) || die "TRAIN_ARMS names no arm"
    # Every bounded wait from the sync to the verified end of the nodes, so the deadline can be checked to cover them.
    TRAIN_GPU_BUDGET=$((WAIT_GPU_NODE + WAIT_GPU_PLUGIN + WAIT_QUAL_RUN + n_arms * (TRAIN_ARM_BUDGET + 60) + WAIT_GPU_GONE + 300))
    TRAIN_BUDGET=$((WAIT_TRAIN_SYNC + WAIT_TRAIN_QUEUE + WAIT_QUAL_HELD + TRAIN_GPU_BUDGET))
    if ((TTL_MINUTES * 60 < TRAIN_BUDGET + 3600)); then
      die "TRAIN=ddp needs TTL_MINUTES of at least $(((TRAIN_BUDGET + 3600 + 59) / 60)) for its waits; it is $TTL_MINUTES"
    fi
    why="$(train_require_new_cluster "$CLUSTER" "$REGION" "${KEEP_UP:-}")" || die "$why"
    log "$why"
    # Passed to every apply and destroy of the cluster root, the watchdog's included, so each plans the same groups.
    TF_TRAIN_VARS="-var=gpu_node_instance_type=$TRAIN_INSTANCE_TYPE -var=gpu_max_nodes=$TRAIN_NODES"
    # Empty passes nothing, so an unpinned session plans exactly the groups it planned before the pin existed.
    [[ -z "$TRAIN_AZ" ]] || TF_TRAIN_VARS="$TF_TRAIN_VARS -var=gpu_availability_zone=$TRAIN_AZ"
    ;;
  allreduce)
    # Experiment C: one g5.12xlarge, its four A10Gs in one Pod against four Pods of one.
    [[ -z "$SERVE$STUDY" ]] || die "TRAIN=allreduce with SERVE or STUDY would buy GPUs in two groups under one deadline; run one"
    # shellcheck source=hack/lib/train-session.sh
    . hack/lib/train-session.sh
    # shellcheck source=hack/lib/allreduce-arms.sh
    . hack/lib/allreduce-arms.sh
    TRAIN_INSTANCE_TYPE=g5.12xlarge
    TRAIN_NODES=1
    TRAIN_GPUS_PER_NODE=4
    TRAIN_QUAL_PODS=1
    [[ -n "${TRAIN_MAX_PRICE_SET:-}" ]] || TRAIN_MAX_PRICE="$AR_MAX_PRICE_DEFAULT"
    # The code that runs is the code that was approved, checked before anything is bought; the scorer checks the
    # same hashes again, from what each rank recorded.
    for pair in "APPROVED_BENCH_SHA256 experiments/multi-gpu-throughput/allreduce_bench.py" \
      "APPROVED_STEP_SHA256 experiments/multi-gpu-throughput/ddp_step_bench.py"; do
      var="${pair%% *}" file="${pair#* }"
      [[ "${!var:-}" =~ ^[0-9a-f]{64}$ ]] || die "TRAIN=allreduce needs $var, the sha256 of $file the registration approved"
      sha="$(sha256sum "$file" | cut -d' ' -f1)"
      [[ "$sha" == "${!var}" ]] || die "$file is $sha, not the approved ${!var}"
    done
    # By digest, or the image that runs is whatever the tag names on the day.
    [[ "${NCCLTESTS_IMAGE:-}" =~ ^[a-z0-9.:/_-]+@sha256:[0-9a-f]{64}$ ]] ||
      die "TRAIN=allreduce needs NCCLTESTS_IMAGE, the built nccl-tests image named by digest (repository@sha256:...)"
    why="$(train_node_count_refusal "$TRAIN_NODES")" || die "$why"
    why="$(train_zone_refusal "$TRAIN_AZ")" || die "$why"
    log "TRAIN_AZ: $why"
    # Five smoke jobs and the registered twenty-five, each with a minute for its submission and collection.
    n_jobs=$((5 + 25))
    TRAIN_GPU_BUDGET=$((WAIT_GPU_NODE + WAIT_GPU_PLUGIN + WAIT_QUAL_RUN + WAIT_WARM + n_jobs * (AR_JOB_BUDGET + 60) + WAIT_GPU_GONE + 300))
    TRAIN_BUDGET=$((WAIT_TRAIN_SYNC + WAIT_TRAIN_QUEUE + WAIT_QUAL_HELD + TRAIN_GPU_BUDGET))
    if ((TTL_MINUTES * 60 < TRAIN_BUDGET + 3600)); then
      die "TRAIN=allreduce needs TTL_MINUTES of at least $(((TRAIN_BUDGET + 3600 + 59) / 60)) for its waits; it is $TTL_MINUTES"
    fi
    why="$(train_require_new_cluster "$CLUSTER" "$REGION" "${KEEP_UP:-}")" || die "$why"
    log "$why"
    TF_TRAIN_VARS="-var=gpu_node_instance_type=$TRAIN_INSTANCE_TYPE -var=gpu_max_nodes=$TRAIN_NODES"
    [[ -z "$TRAIN_AZ" ]] || TF_TRAIN_VARS="$TF_TRAIN_VARS -var=gpu_availability_zone=$TRAIN_AZ"
    log "TRAIN=allreduce: $TRAIN_NODES x $TRAIN_INSTANCE_TYPE of $TRAIN_GPUS_PER_NODE GPUs, price ceiling \$$TRAIN_MAX_PRICE, GPU budget ${TRAIN_GPU_BUDGET}s"
    ;;
  restart)
    # The distributed restart session: g5.xlarge for two ranks (and a spare, for every stage before realtrain), an EFS
    # volume, the stage's cases.
    [[ -z "$SERVE$STUDY" ]] || die "TRAIN=restart with SERVE or STUDY would buy GPUs in two groups under one deadline; run one"
    # shellcheck source=hack/lib/train-session.sh
    . hack/lib/train-session.sh
    # shellcheck source=hack/lib/ddp-arms.sh
    . hack/lib/ddp-arms.sh
    # shellcheck source=hack/lib/gpu-fault.sh
    . hack/lib/gpu-fault.sh
    # shellcheck source=hack/lib/restart-session.sh
    . hack/lib/restart-session.sh
    # The stage is named, never defaulted, because which cases are bought is the owner's decision, not this script's.
    RESTART_STAGE="${RESTART_STAGE:-}"
    restart_apply_stage
    TRAIN_NODES="$RESTART_GROUP_SIZE"
    # The provenance is a commit: the trainer is hashed from this tree and the scorer refuses a dirty one afterwards,
    # so a dirty tree is refused here, before anything is spent on a run the scorer would refuse.
    why="$(restart_clean_tree_refusal)" || die "$why"
    log "$why"
    [[ "${APPROVED_TRAIN_SHA256:-}" =~ ^[0-9a-f]{64}$ ]] ||
      die "TRAIN=restart needs APPROVED_TRAIN_SHA256, the $RESTART_TRAIN_PY hash the registration approved"
    train_sha="$(sha256sum "$RESTART_TRAIN_PY" | cut -d' ' -f1)"
    [[ "$train_sha" == "$APPROVED_TRAIN_SHA256" ]] || die "$RESTART_TRAIN_PY is $train_sha, not the approved $APPROVED_TRAIN_SHA256"
    why="$(train_node_count_refusal "$TRAIN_NODES")" || die "$why"
    why="$(restart_zone_refusal "$TRAIN_AZ")" || die "$why"
    log "TRAIN_AZ: $why"
    TRAIN_GPU_BUDGET="$(restart_gpu_budget 2>&1)" ||
      die "TRAIN=restart needs RESTART_STAGE=smoke, run and inspected first, RESTART_STAGE=full, retarget, corelimit or realtrain: $TRAIN_GPU_BUDGET"
    # RESTART_OUT is set to this when the cases start, long after the purchase this refusal is for.
    why="$(restart_launch_refusal "$EXDIR/restart")" || die "$why"
    log "$why"
    TRAIN_BUDGET=$((WAIT_TRAIN_SYNC + WAIT_TRAIN_QUEUE + WAIT_QUAL_HELD + TRAIN_GPU_BUDGET))
    why="$(restart_ttl_refusal "$RESTART_STAGE" "$TTL_MINUTES" "$TRAIN_GPU_BUDGET" $((WAIT_TRAIN_SYNC + WAIT_TRAIN_QUEUE + WAIT_QUAL_HELD)))" ||
      die "$why"
    log "$why"
    # The credential must outlive the watchdog's destroy too, which starts at TTL_MINUTES and is given
    # KILL_DESTROY_MINUTES, a bound the watchdog itself enforces.
    why="$(restart_credential_refusal $((TTL_MINUTES + KILL_DESTROY_MINUTES)))" || die "$why"
    log "$why"
    CREDENTIAL_PIN=yes
    why="$(train_require_new_cluster "$CLUSTER" "$REGION" "${KEEP_UP:-}")" || die "$why"
    log "$why"
    why="$(restart_capacity_refusal)" || die "$why"
    log "$why"
    RESTART_CAPACITY="$(restart_capacity)"
    RESTART_PRICE_CEILING="$TRAIN_MAX_PRICE"
    # Read before anything is built, and again at T4 and T5 before the nodes are bought: a cluster built for a session
    # that cannot buy its nodes is the session's cheapest way to waste money, not a free one.
    if [[ "$RESTART_CAPACITY" == SPOT ]]; then
      RESTART_PRICE_CEILING="$RESTART_MAX_SPOT_PRICE"
      why="$(train_spot_quota_gate "$REGION" $((4 * TRAIN_NODES)))" || die "$why"
      log "$why"
      why="$(train_spot_price_gate "$REGION" "$TRAIN_INSTANCE_TYPE" "$RESTART_MAX_SPOT_PRICE" "$TRAIN_AZ")" || die "$why"
      log "$why"
    else
      why="$(train_quota_gate "$REGION" $((4 * TRAIN_NODES)))" || die "$why"
      log "$why"
      why="$(train_price_gate "$REGION" "$TRAIN_INSTANCE_TYPE" "$TRAIN_MAX_PRICE")" || die "$why"
      log "$why"
    fi
    # Passed to every apply and destroy of the cluster root, the watchdog's included, so each plans the same resources.
    TF_TRAIN_VARS="-var=gpu_node_instance_type=$TRAIN_INSTANCE_TYPE -var=gpu_max_nodes=$TRAIN_NODES -var=gpu_availability_zone=$TRAIN_AZ -var=efs_enabled=true"
    [[ "$RESTART_CAPACITY" != SPOT ]] || TF_TRAIN_VARS="$TF_TRAIN_VARS -var=gpu_capacity_type=SPOT"
    log "TRAIN=restart: $TRAIN_NODES x $TRAIN_INSTANCE_TYPE on $RESTART_CAPACITY in $TRAIN_AZ, price ceiling \$$RESTART_PRICE_CEILING, GPU budget ${TRAIN_GPU_BUDGET}s"
    # Logged, because the watchdog's destroy is built from them and is the one command no test can watch run.
    log "terraform variables for every apply and destroy: $TF_TRAIN_VARS"
    ;;
  *) die "TRAIN=$TRAIN is not a training mode this session runs (ddp, allreduce, restart)" ;;
esac

# --- STUDY=prefixroute: what must hold before anything is built -------------------------------------------
PREFIX_MAX_PRICE="${PREFIX_MAX_PRICE:-1.40}"
# The prefix study registered this ceiling (docs/superpowers/specs/2026-10-27-prefix-aware-routing-design.md), so a higher
# one is refused before any purchase.
if [[ "$STUDY" == prefixroute ]]; then
  awk -v p="$PREFIX_MAX_PRICE" 'BEGIN { exit !(p ~ /^[0-9]+(\.[0-9]+)?$/ && p + 0 <= 1.40) }' ||
    die "STUDY=prefixroute registered an On-Demand ceiling of at most 1.40, not $PREFIX_MAX_PRICE"
fi
PREFIX_NODES=2
if [[ "$STUDY" == prefixroute || "$STUDY" == gpucase ]]; then
  [[ -z "$SERVE$TRAIN" ]] || die "STUDY=$STUDY with SERVE or TRAIN would buy GPUs in two groups under one deadline; run one"
  # The node gates are the training session's, tested by hack/test/check-train-session-lib.sh.
  # shellcheck source=hack/lib/train-session.sh
  . hack/lib/train-session.sh
  if ((TTL_MINUTES * 60 < PREFIX_GPU_BUDGET + 3600)); then
    die "STUDY=$STUDY needs TTL_MINUTES of at least $(((PREFIX_GPU_BUDGET + 3600 + 59) / 60)) for its waits; it is $TTL_MINUTES"
  fi
  # The Triton phase starts the frontend that only a runtime check has shown to import, so no card is bought without a
  # passing record of that check for the image triton.sh pins.
  if [[ "$STUDY" == gpucase ]]; then
    # Both types carry one A10G; g5.2xlarge has twice the vCPU and memory.
    # It exists because Seoul had no g5.xlarge Spot capacity on 2026-12-08 while g5.2xlarge did.
    # Anything else is refused, since every gate and the one-card qualification below assume one A10G per node.
    GPUCASE_INSTANCE_TYPE="${GPUCASE_INSTANCE_TYPE:-g5.xlarge}"
    case "$GPUCASE_INSTANCE_TYPE" in
      g5.xlarge | g5.2xlarge) TRAIN_INSTANCE_TYPE="$GPUCASE_INSTANCE_TYPE" ;;
      *) die "STUDY=gpucase: GPUCASE_INSTANCE_TYPE=$GPUCASE_INSTANCE_TYPE is not g5.xlarge or g5.2xlarge, the one-A10G types the case qualifies" ;;
    esac
    log "STUDY=gpucase: $PREFIX_NODES x $TRAIN_INSTANCE_TYPE on Spot"
    # The watchdog's destroy runs on this machine with this credential, so one that expires first leaves the cluster and
    # its NAT gateway billing with only the AWS-side GPU deadline to stop the cards.
    # shellcheck source=hack/lib/restart-session.sh
    . hack/lib/restart-session.sh
    why="$(restart_credential_refusal $((TTL_MINUTES + KILL_DESTROY_MINUTES)))" || die "STUDY=gpucase: $why"
    log "$why"
    CREDENTIAL_PIN=yes
    TRITON_CHECK_FILE="${TRITON_CHECK_FILE:-hack/prefix-route/2026-12-04-gpu-case/triton-frontend-runtime.txt}"
    # The pin is the one the paid phase runs, and the check script must test that same image.
    triton_pin="$(grep -o '^TRITON_IMAGE=nvcr.io/nvidia/tritonserver@sha256:[0-9a-f]*' hack/eks-serve/gpu-case/triton.sh 2>/dev/null | head -1 || true)"
    triton_pin="${triton_pin#TRITON_IMAGE=nvcr.io/nvidia/}"
    [[ -n "$triton_pin" ]] || die "STUDY=gpucase cannot read TRITON_IMAGE from hack/eks-serve/gpu-case/triton.sh"
    grep -qF "$triton_pin" hack/eks-serve/gpu-case/triton-frontend-check.sh 2>/dev/null ||
      die "STUDY=gpucase: triton-frontend-check.sh does not test $triton_pin, the image triton.sh runs"
    if ! grep -qx 'result: PASS' "$TRITON_CHECK_FILE" 2>/dev/null || ! grep -qF "$triton_pin" "$TRITON_CHECK_FILE"; then
      die "STUDY=gpucase needs a passing Triton runtime check of $triton_pin in $TRITON_CHECK_FILE (hack/eks-serve/gpu-case/triton-frontend-check.sh)"
    fi
  fi
  why="$(train_require_new_cluster "$CLUSTER" "$REGION" "${KEEP_UP:-}")" || die "$why"
  log "$why"
  # Passed to every apply and destroy of the cluster root, the watchdog's included, so each plans the same groups.
  TF_TRAIN_VARS="-var=gpu_node_instance_type=$TRAIN_INSTANCE_TYPE -var=gpu_max_nodes=$PREFIX_NODES"
  # The GPU case is bought on Spot only (the owner's rule for paid GPU runs): an unavailable or reclaimed card stops it,
  # and nothing falls back to On-Demand.
  if [[ "$STUDY" == gpucase ]]; then
    TF_TRAIN_VARS="$TF_TRAIN_VARS -var=gpu_capacity_type=SPOT"
  fi
fi
# The most an hour of one GPU case node may cost on Spot in its dearest zone, or nothing is bought.
GPUCASE_MAX_SPOT="${GPUCASE_MAX_SPOT:-0.80}"
# The case's settings allow a wider type and any price, so a session is held to what its phases registered before any purchase.
# Every registration of the case names a Spot gate of at most $0.80: the plan's section 7 and its Triton reruns
# (hack/prefix-route/2026-12-04-gpu-case/README.md), the routing 2x2's gate 5 and the pool study's gate 6.
# g5.2xlarge is registered for Triton alone; the routing studies and Open WebUI ran their registrations on g5.xlarge,
# the 2x2's makes another type the owner's decision before a purchase, and the pool study registered g5.xlarge.
if [[ "$STUDY" == gpucase ]]; then
  awk -v p="$GPUCASE_MAX_SPOT" 'BEGIN { exit !(p ~ /^[0-9]+(\.[0-9]+)?$/ && p + 0 <= 0.80) }' ||
    die "STUDY=gpucase: the gpu case registered a Spot gate of at most 0.80, not $GPUCASE_MAX_SPOT"
  for phase in "${GPUCASE_PHASE_LIST[@]}"; do
    [[ "$phase" == triton || "$TRAIN_INSTANCE_TYPE" == g5.xlarge ]] ||
      die "STUDY=gpucase: the routing, routing2x2, owui and pool phases registered g5.xlarge, and $phase would run on $TRAIN_INSTANCE_TYPE"
  done
  # The owner approved the case with a hard cap of $25 in total (hack/prefix-route/2026-12-04-gpu-case/README.md,
  # sections 3, 7 and 9), and every phase named lengthens both the cards' deadline and the TTL.
  # Later registrations set narrower ceilings of their own: $15 for section 11's Triton rerun, and $6 to $18 for the
  # routing 2x2 (hack/prefix-route/2026-12-09-routing-2x2/README.md, section 6).
  # The pool study's registration sets none, so it is held to the case's $25.
  # Each of those ceilings was set for a session of that phase alone, so it applies when the phase is the only one named.
  # A combined session is held to the case's $25, and any session may lower its cap, never raise it.
  GPUCASE_COST_CAP_SET="${GPUCASE_COST_CAP:+1}"
  GPUCASE_COST_CAP="${GPUCASE_COST_CAP:-25}"
  awk -v c="$GPUCASE_COST_CAP" 'BEGIN { exit !(c ~ /^[0-9]+(\.[0-9]+)?$/ && c + 0 <= 25) }' ||
    die "STUDY=gpucase: GPUCASE_COST_CAP may lower the case's \$25, not raise it; it is '$GPUCASE_COST_CAP'"
  gpucase_cap_label="the case's cap of \$$GPUCASE_COST_CAP"
  [[ -z "$GPUCASE_COST_CAP_SET" ]] || gpucase_cap_label="the session's cap of \$$GPUCASE_COST_CAP"
  for phase in "${GPUCASE_PHASE_LIST[@]}"; do
    ((${#GPUCASE_PHASE_LIST[@]} == 1)) || break
    case "$phase" in
      triton) registered=15 ;;
      routing2x2) registered=18 ;;
      *) continue ;;
    esac
    if awk -v r="$registered" -v c="$GPUCASE_COST_CAP" 'BEGIN { exit !(r + 0 < c + 0) }'; then
      GPUCASE_COST_CAP="$registered"
      gpucase_cap_label="the registered cap of \$$registered for $phase"
    fi
  done
  # The total is bounded the way the pool registration's section 6 bounds it, so a session's money ends at its clocks:
  # the cards at the gate until the GPU deadline, the cluster until the TTL plus the destroy the watchdog allows, and NAT
  # data for every download the named phases make.
  # The cluster's $0.364 an hour is the higher of the two figures the registrations used ($0.31 and $0.364).
  # NAT data is $0.059 a GB: 3 GB of small images, the 19.5 GB vLLM image on both nodes once for any vLLM phase, the
  # Triton and vLLM 0.31.0 images on both nodes (2 x 19.2 GB) for Triton, and 6.2 GB of weights at every engine start,
  # because the engines keep no weight cache.
  # Engine starts: routing 10 (section 3), the 2x2 18 and the pool study 14 (their registrations), Open WebUI's two
  # killed engines 2, and Triton's two engines in every round.
  GPUCASE_GPU_MIN=$(((PREFIX_GPU_BUDGET + 59) / 60 + 5))
  gpucase_cost="$(awk -v phases="${GPUCASE_PHASE_LIST[*]}" -v rounds="$TRITON_ROUNDS" \
    -v nodes="$PREFIX_NODES" -v gpu_min="$GPUCASE_GPU_MIN" -v gate="$GPUCASE_MAX_SPOT" \
    -v ttl="$TTL_MINUTES" -v destroy="$KILL_DESTROY_MINUTES" -v cap="$GPUCASE_COST_CAP" 'BEGIN {
      n = split(phases, p, " "); gb = 3; vllm = 0
      starts["routing"] = 10; starts["routing2x2"] = 18; starts["owui"] = 2; starts["pool"] = 14
      for (i = 1; i <= n; i++) {
        if (p[i] == "triton") { gb += 2 * 19.2 + 2 * rounds * 6.2 } else { vllm = 1; gb += starts[p[i]] * 6.2 }
      }
      gb += vllm * 19.5
      cards = nodes * gpu_min / 60 * gate; cluster = (ttl + destroy) / 60 * 0.364; nat = gb * 0.059
      total = cards + cluster + nat
      printf "deadline-bound total $%.2f for %s: %d cards for %d min at the $%s gate $%.2f, the cluster for %d min $%.2f, NAT data %.1f GB $%.2f\n", total, phases, nodes, gpu_min, gate, cards, ttl + destroy, cluster, gb, nat
      exit !(total <= cap + 0)
    }')" || die "STUDY=gpucase: the $gpucase_cost is above $gpucase_cap_label; name fewer phases or lower TTL_MINUTES, and nothing is bought"
  log "STUDY=gpucase: $gpucase_cost, within $gpucase_cap_label"
  # The phases' runners refuse an output directory that holds an earlier attempt, but only once both cards are billing,
  # and the session appends every GPU instance it sees to gpu-instances.txt, which the scale-down wait then reads.
  # So an EXDIR that holds either is refused here, before the session lease, the first call that reaches the cloud.
  for old in gpu-case prefix-route-study pool-study gpu-instances.txt; do
    [[ ! -e "$EXDIR/$old" ]] ||
      die "STUDY=gpucase needs an EXDIR without an earlier attempt: $EXDIR/$old exists; pick a new EXDIR, since every attempt is kept"
  done
  # The pool runner's traces and arm order need no cluster, so a mismatch is found before the purchase, not after it.
  if [[ " ${GPUCASE_PHASE_LIST[*]} " == *" pool "* ]]; then
    why="$(bash hack/eks-serve/pool-study/run.sh preflight 2>&1)" || die "STUDY=gpucase: the pool study's preflight: $why; nothing is bought"
    log "STUDY=gpucase: the pool study's preflight: $why"
  fi
fi
# The studies replay with benchharness, and a build after the nodes are scaled up spends card hours on a compiler and on
# module downloads, with a stalled one holding the cards to the deadline.
# So it is built here, before anything is bought, and the runners take it as BENCHHARNESS_BIN and check its commit.
if [[ "$STUDY" == prefixroute || "$STUDY" == gpucase ]]; then
  # shellcheck source=hack/eks-serve/harness-bin.sh
  . hack/eks-serve/harness-bin.sh
  why="$(harness_build_head "$PWD" "$EXDIR/benchharness" 900 2>&1)" ||
    die "STUDY=$STUDY: the harness did not build, and nothing is bought: $(tail -c 300 <<<"$why")"
  export BENCHHARNESS_BIN="$EXDIR/benchharness"
  log "STUDY=$STUDY: the harness is built before anything is bought: $BENCHHARNESS_BIN"
  # Argo CD runs the operator, the gateway and the CRDs from origin's deploy branch, not from this checkout.
  # A branch that is missing, behind main or built from other source would have these cards measure another build,
  # and the runners' own check of the CRD reads the cluster only after the cards are billing.
  # shellcheck source=hack/lib/deploy-pin.sh
  . hack/lib/deploy-pin.sh
  why="$(deploy_launch_gate HEAD)" || die "STUDY=$STUDY: $why; nothing is bought"
  log "STUDY=$STUDY: $why"
  # Kept, so that the purchase can be refused if the branch moves while the cluster is built.
  DEPLOY_GATED_SHA="$(sed -nE 's/^the deploy branch at ([0-9a-f]{40}) deploys .*/\1/p' <<<"$why")"
  [[ -n "$DEPLOY_GATED_SHA" ]] || die "STUDY=$STUDY: the launch gate passed but named no deploy commit: $why"
fi

# deploy_recheck: before a GPU purchase, the deploy branch still points at the commit the launch gate passed, and the
# cluster still runs it.
# The cluster is read once without waiting, because the deadline about to be armed was sized before this call.
# A session without the gate has nothing to compare and passes.
deploy_recheck() {
  [[ -n "${DEPLOY_GATED_SHA:-}" ]] || return 0
  local why
  why="$(deploy_still_at "$DEPLOY_GATED_SHA")" || {
    bad "$why; no GPU is bought"
    return 1
  }
  log "$why"
  deploy_cluster_wait 0
}

# How long a gated study waits for Argo CD to run the gated commit before its first purchase gate, and how often it reads.
# The cluster bills while it waits, and Argo CD reads a branch every three minutes by default, so ten minutes is three reads.
DEPLOY_SYNC_WAIT="${DEPLOY_SYNC_WAIT:-600}"
DEPLOY_SYNC_POLL="${DEPLOY_SYNC_POLL:-15}"
# A leading zero is refused, because Bash arithmetic reads 08 as an octal number it cannot parse.
[[ "$DEPLOY_SYNC_WAIT" =~ ^(0|[1-9][0-9]*)$ && "$DEPLOY_SYNC_POLL" =~ ^[1-9][0-9]*$ ]] ||
  die "DEPLOY_SYNC_WAIT and DEPLOY_SYNC_POLL are whole seconds, not '$DEPLOY_SYNC_WAIT' and '$DEPLOY_SYNC_POLL'"
# deploy_cluster_wait WAIT: the cluster runs DEPLOY_GATED_SHA, read until it does or WAIT seconds have passed.
# The baseline's runbook only warns when an Application is behind or rolled back, so a gated study decides it here.
# A session without the gate has nothing to compare and passes.
deploy_cluster_wait() {
  [[ -n "${DEPLOY_GATED_SHA:-}" ]] || return 0
  local deadline=$((SECONDS + $1)) why
  # deploy_read_cut: a read gets 30 s, or what the wait has left when that is less, since the cluster bills while it hangs.
  # It is asked before each read, so the second read does not get the time the first one spent.
  # -k 5 kills a read that ignores SIGTERM, as a kubectl stuck in its credential helper can.
  deploy_read_cut() {
    local left=$((deadline - SECONDS))
    if (($1 == 0 || left >= 30)); then echo 30; elif ((left >= 1)); then echo "$left"; else echo 1; fi
  }
  while :; do
    why="$( { timeout -k 5 "$(deploy_read_cut "$1")" kubectl --context "$CLUSTER" --request-timeout=20s -n argocd get applications.argoproj.io -o json &&
      echo --- &&
      timeout -k 5 "$(deploy_read_cut "$1")" kubectl --context "$CLUSTER" --request-timeout=20s -n gpu-platform-control-plane-system get pods -o json; } 2>&1 |
      deploy_cluster_runs "$DEPLOY_GATED_SHA")" && {
      ok "P0: $why"
      return 0
    }
    ((SECONDS + DEPLOY_SYNC_POLL <= deadline)) || break
    sleep "$DEPLOY_SYNC_POLL"
  done
  bad "P0: after $1 s, $why; no GPU is bought"
  return 1
}

# --- TENANT_BOUNDARY=yes: what must hold before anything is built --------------------------------------------
#
# The suite runs after the end-to-end harness on the same cluster, so it is an addition to STUDY=e2e and refused alone.
TENANT_BOUNDARY="${TENANT_BOUNDARY:-}"
BOUNDARY_LAB_BUDGET="${BOUNDARY_LAB_BUDGET:-1200}"
BOUNDARY_ATTACK_BUDGET="${BOUNDARY_ATTACK_BUDGET:-4200}"
BOUNDARY_CONTRACT_BUDGET="${BOUNDARY_CONTRACT_BUDGET:-5400}"
BOUNDARY_SUITES="${BOUNDARY_SUITES:-lab attacks}"
BOUNDARY_GPU="${BOUNDARY_GPU:-}"
# Every bounded phase the suite adds besides the two scripts, each the limit the code applies to it, so the TTL below is
# derived from the same numbers that bound the run.
# Clearing: the policies' delete (120 s), the ClusterQueues' and the flavor's (120 s each), the namespaces' wait (300 s),
# and up to 26 kubectl calls of 20 s each, the Argo CD and CRD reads among them.
BW_CLEAR=1180
BW_PLAN=600    # the strict-mode plan, its show and the guard, under timeout
BW_APPLY=900   # its apply, under timeout
BW_ROLLOUT=600 # the aws-node rollout
BW_RESTART=300 # each of the CoreDNS and EBS CSI controller restarts
BW_NS=300      # each wait for the suite's namespaces: after the lab, after the attacks, and before the volumes' release
BW_KILL=120    # each script's grace between TERM and KILL when it overruns its budget
BW_RELEASE=420 # the claim volumes' release (300 s) and the describe calls that find them
BW_MISC=300    # the StorageClass, the ECR login, the describe-addon and describe-cluster answers
BOUNDARY_WAITS=$((BW_CLEAR + BW_PLAN + BW_APPLY + BW_ROLLOUT + 2 * BW_RESTART + 3 * BW_NS + 2 * BW_KILL + BW_RELEASE + BW_MISC))
case "$TENANT_BOUNDARY" in
  "") ;;
  yes)
    [[ "$STUDY" == e2e ]] || die "TENANT_BOUNDARY=yes runs after the end-to-end harness, so it needs STUDY=e2e"
    for b in BOUNDARY_LAB_BUDGET BOUNDARY_ATTACK_BUDGET BOUNDARY_CONTRACT_BUDGET; do
      [[ "${!b}" =~ ^[1-9][0-9]*$ ]] || die "$b must be a whole number of seconds; it is '${!b}'"
    done
    # The attacks and the contract both install Kueue, the operator and the gateway and leave them for the cluster's
    # destroy, and each refuses a cluster that already holds them, so one session runs one of the two.
    case " $BOUNDARY_SUITES " in
      " lab " | " attacks " | " contract " | " lab attacks " | " lab contract ") ;;
      *) die "BOUNDARY_SUITES must be lab, then attacks or contract, each at most once; it is '$BOUNDARY_SUITES'" ;;
    esac
    case "$BOUNDARY_GPU" in
      "") ;;
      yes)
        [[ " $BOUNDARY_SUITES " == *" contract "* ]] || die "BOUNDARY_GPU=yes is for the contract's real engine, and BOUNDARY_SUITES is '$BOUNDARY_SUITES'"
        # The strict-mode apply may change only the vpc-cni add-on, so the card's type must be the root's default,
        # which needs no variable that would also change gpu_single.
        # gpu_up scales $NODEGROUP, and only gpu_single is the group the price gate's type describes.
        [[ "$NODEGROUP" == gpu_single ]] || die "BOUNDARY_GPU=yes buys in gpu_single only; NODEGROUP is $NODEGROUP"
        [[ "$SERVE_INSTANCE_TYPE" == g5.xlarge ]] ||
          die "BOUNDARY_GPU=yes buys gpu_single's default g5.xlarge only, so the strict-mode apply changes nothing else; SERVE_INSTANCE_TYPE is $SERVE_INSTANCE_TYPE"
        ;;
      *) die "BOUNDARY_GPU must be yes or unset; it is '$BOUNDARY_GPU'" ;;
    esac
    # The EKS contract scorer requires the real engine, so a contract without its card could only fail.
    [[ " $BOUNDARY_SUITES " != *" contract "* || "$BOUNDARY_GPU" == yes ]] ||
      die "BOUNDARY_SUITES=$BOUNDARY_SUITES needs BOUNDARY_GPU=yes, because the EKS contract requires its real vLLM engine"
    for t in jq make docker kustomize; do
      command -v "$t" >/dev/null 2>&1 || die "TENANT_BOUNDARY=yes needs $t"
    done
    # Both scripts select Namespaces from rendered manifests with PyYAML, and they find python3 on this same PATH.
    yaml_err="$(python3 -c 'import yaml' 2>&1)" || die "TENANT_BOUNDARY=yes needs PyYAML for python3: ${yaml_err:0:200}"
    # shellcheck source=hack/lib/boundary-gates.sh
    . hack/lib/boundary-gates.sh || die "could not source hack/lib/boundary-gates.sh"
    # The launch gate prices one worker type in one Region, so the session buys exactly that and nothing else.
    # A TF_VAR_ in the environment would reach Terraform beside the pinned -var arguments, so none is accepted.
    [[ "$REGION" == "$BOUNDARY_REGION" ]] || die "TENANT_BOUNDARY=yes runs only in $BOUNDARY_REGION, the Region its price gate reads; REGION is $REGION"
    tf_env="$(compgen -e | grep -E '^TF_(VAR_|CLI_ARGS)' | paste -sd' ' || true)"
    [[ -z "$tf_env" ]] || die "TENANT_BOUNDARY=yes refuses Terraform variables from the environment ($tf_env); the session pins its own"
    # Terraform also loads these files from the root unasked, and .gitignore hides them from the clean-tree check, so a
    # restart session's leftovers could add EFS or another worker to the priced configuration.
    # Terraform also loads dot-prefixed ones, even a bare .auto.tfvars.
    # find's -name matches a leading dot with *, on every Bash; compgen -G ignores dotglob on Bash 5.0 and 5.2.
    # A failed listing of a directory that exists is fatal, because an unread directory is not one without variable files.
    # An absent one holds none, and the apply that needs it fails on its own.
    tf_files=""
    [[ ! -e "$CLUSTER_DIR" ]] || tf_files="$(find "$CLUSTER_DIR" -mindepth 1 -maxdepth 1 ! -type d \( -name terraform.tfvars -o -name terraform.tfvars.json \
      -o -name '*.auto.tfvars' -o -name '*.auto.tfvars.json' \) -print 2>&1 | sort | paste -sd' '; exit "${PIPESTATUS[0]}")" ||
      die "TENANT_BOUNDARY=yes could not list $CLUSTER_DIR for variable files Terraform would load: $tf_files"
    [[ -z "$tf_files" ]] || die "TENANT_BOUNDARY=yes refuses variable files Terraform would load unasked ($tf_files); move them aside"
    # Earlier sessions reused EXDIR, and both scripts refuse a non-empty output directory, so an occupied one is refused
    # here, before the cluster is bought, rather than after the harness.
    if [[ -e "$EXDIR/boundary" ]] && [[ -n "$(ls -A "$EXDIR/boundary" 2>&1)" ]]; then
      die "TENANT_BOUNDARY=yes needs an empty $EXDIR/boundary; it holds an earlier run's records"
    fi
    # Two workers, because every boundary Pod is pinned to one of two nodes; enforcement on from the start, in the
    # agent's standard mode, so the baseline and the harness, whose namespaces carry no policy, run as they did.
    # The watchdog's destroy plans with the same values.
    TF_TRAIN_VARS="-var=cpu_node_count=2 -var=node_instance_type=$BOUNDARY_INSTANCE_TYPE -var=network_policy_enabled=true -var=network_policy_strict=false"
    log "TENANT_BOUNDARY=yes: terraform variables for every apply and destroy: $TF_TRAIN_VARS"
    ;;
  *) die "TENANT_BOUNDARY must be yes or unset; it is '$TENANT_BOUNDARY'" ;;
esac
BOUNDARY_TOTAL=0
# BOUNDARY_WAITS already holds the namespace waits and kill graces of two scripts, so a suite left out keeps its share of
# them, which only lengthens the TTL, and the contract adds its own.
if [[ "$TENANT_BOUNDARY" == yes ]]; then
  BOUNDARY_TOTAL=$BOUNDARY_WAITS
  [[ " $BOUNDARY_SUITES " != *" lab "* ]] || BOUNDARY_TOTAL=$((BOUNDARY_TOTAL + BOUNDARY_LAB_BUDGET))
  [[ " $BOUNDARY_SUITES " != *" attacks "* ]] || BOUNDARY_TOTAL=$((BOUNDARY_TOTAL + BOUNDARY_ATTACK_BUDGET))
  [[ " $BOUNDARY_SUITES " != *" contract "* ]] || BOUNDARY_TOTAL=$((BOUNDARY_TOTAL + BOUNDARY_CONTRACT_BUDGET + BW_NS + BW_KILL))
  # The card's own waits: its node, its plugin, its scale-down, and five minutes of calls around them.
  [[ "$BOUNDARY_GPU" != yes ]] || BOUNDARY_TOTAL=$((BOUNDARY_TOTAL + WAIT_GPU_NODE + WAIT_GPU_PLUGIN + WAIT_GPU_GONE + 300))
fi
# What gpu_up checks the card's deadline against: everything from its purchase to its verified scale-down, the wait
# for the contract's namespaces included.
BOUNDARY_GPU_BUDGET=$((WAIT_GPU_NODE + WAIT_GPU_PLUGIN + BOUNDARY_CONTRACT_BUDGET + BW_KILL + BW_NS + WAIT_GPU_GONE + 300))

# --- OTEL_LOAD=yes: what must hold before anything is built --------------------------------------------------
#
# The run pulls the images the end-to-end harness pushed, so it is an addition to STUDY=e2e and refused alone.
OTEL_LOAD="${OTEL_LOAD:-}"
OTEL_BUDGET="${OTEL_BUDGET:-1800}"
# Every bounded phase the run adds besides the script, each the limit the code applies to it, as BOUNDARY_WAITS does.
OW_CLEAR=1180 # the same clearing as BW_CLEAR, of whatever the harness or the suite left installed
OW_KILL=120   # the script's grace between TERM and KILL when it overruns its budget
OW_NS=300     # the wait for the namespaces the run labelled as its own
OW_MISC=300   # the aws-node mode, the harness's record and the few kubectl calls of 20 s each around the run
OTEL_WAITS=$((OW_CLEAR + OW_KILL + OW_NS + OW_MISC))
OTEL_DIR="$EXDIR/otel"
# The label hack/otel-load-kind.sh puts on the namespaces and policies it deletes at its end, read here to finish the
# job when its budget cut it short.
OTEL_OWN_LABEL=otel-load.lkhun9311.github.io/run
case "$OTEL_LOAD" in
  "") ;;
  yes)
    [[ "$STUDY" == e2e ]] || die "OTEL_LOAD=yes runs with the end-to-end harness's images, so it needs STUDY=e2e"
    [[ "$OTEL_BUDGET" =~ ^[1-9][0-9]*$ ]] || die "OTEL_BUDGET must be a whole number of seconds; it is '$OTEL_BUDGET'"
    for t in jq kustomize python3; do
      command -v "$t" >/dev/null 2>&1 || die "OTEL_LOAD=yes needs $t"
    done
    yaml_err="$(python3 -c 'import yaml' 2>&1)" || die "OTEL_LOAD=yes needs PyYAML for python3: ${yaml_err:0:200}"
    # boundary_public_ips is the scan the record goes through before it may be archived.
    # shellcheck source=hack/lib/boundary-gates.sh
    . hack/lib/boundary-gates.sh || die "could not source hack/lib/boundary-gates.sh"
    # The script writes into a directory that exists without asking, so an earlier run's files would read as this one's.
    if [[ -e "$OTEL_DIR" ]] && [[ -n "$(ls -A "$OTEL_DIR" 2>&1)" ]]; then
      die "OTEL_LOAD=yes needs an empty $OTEL_DIR; it holds an earlier run's records"
    fi
    ;;
  *) die "OTEL_LOAD must be yes or unset; it is '$OTEL_LOAD'" ;;
esac
OTEL_TOTAL=0
[[ "$OTEL_LOAD" != yes ]] || OTEL_TOTAL=$((OTEL_BUDGET + OTEL_WAITS))

# --- GATEWAY_HA=yes: what must hold before anything is built -------------------------------------------------
#
# The study runs after the end-to-end harness, on the operator and CRDs the harness leaves installed, so it is an
# addition to STUDY=e2e and refused alone.
GATEWAY_HA="${GATEWAY_HA:-}"
GATEWAY_HA_BUDGET="${GATEWAY_HA_BUDGET:-9000}"
GATEWAY_HA_DIR="$EXDIR/gateway-ha"
# The runner's grace between TERM and KILL, and the namespaces' deletion after it, so the TTL covers both.
GATEWAY_HA_WAITS=600
GATEWAY_HA_TOTAL=0
case "$GATEWAY_HA" in
  "") ;;
  yes)
    [[ "$STUDY" == e2e ]] || die "GATEWAY_HA=yes runs after the end-to-end harness, so it needs STUDY=e2e"
    # Both would set the worker group, and the boundary's strict network mode would change what the study measures.
    [[ "$TENANT_BOUNDARY" != yes ]] || die "GATEWAY_HA=yes does not combine with TENANT_BOUNDARY=yes; run them in separate sessions"
    # The OTel run clears whatever the harness left installed and brings its own load, so it would cut into the study.
    [[ "$OTEL_LOAD" != yes ]] || die "GATEWAY_HA=yes does not combine with OTEL_LOAD=yes; run them in separate sessions"
    [[ "$GATEWAY_HA_BUDGET" =~ ^[1-9][0-9]*$ ]] || die "GATEWAY_HA_BUDGET must be a whole number of seconds; it is '$GATEWAY_HA_BUDGET'"
    for t in jq make docker go python3; do
      command -v "$t" >/dev/null 2>&1 || die "GATEWAY_HA=yes needs $t"
    done
    # The runner refuses a non-empty output directory, so an occupied one is refused here, before the cluster bills.
    if [[ -e "$GATEWAY_HA_DIR" ]] && [[ -n "$(ls -A "$GATEWAY_HA_DIR" 2>&1)" ]]; then
      die "GATEWAY_HA=yes needs an empty $GATEWAY_HA_DIR; it holds an earlier run's records"
    fi
    # Three gateway replicas, two stubs, Redis and a client that requests a whole CPU do not fit beside the product on
    # one t3.large, and a second node of the default type also gives the hostname spread two domains.
    # The watchdog's destroy plans with the same values.
    TF_TRAIN_VARS="-var=cpu_node_count=2"
    log "GATEWAY_HA=yes: terraform variables for every apply and destroy: $TF_TRAIN_VARS"
    GATEWAY_HA_TOTAL=$((GATEWAY_HA_BUDGET + GATEWAY_HA_WAITS))
    ;;
  *) die "GATEWAY_HA must be yes or unset; it is '$GATEWAY_HA'" ;;
esac

# --- STUDY=e2e: what must hold before anything is built ----------------------------------------------------
#
# The harness pushes its four images to <registry>/gpu-platform-e2e/{controller,gateway,benchharness,control-api}
# (infra/aws/bootstrap/ecr.tf) and refuses a dirty tree, so both are checked here, before the cluster bills.
E2E_BUDGET="${E2E_BUDGET:-2100}"
E2E_REPOS=(gpu-platform-e2e/controller gpu-platform-e2e/gateway gpu-platform-e2e/benchharness gpu-platform-e2e/control-api)
# STUDY=observe pushes the collector fault cell's images to the same repositories, built from this commit.
if [[ "$STUDY" == observe ]]; then
  command -v docker >/dev/null 2>&1 || die "STUDY=observe needs docker to build the collector fault cell's images"
  for t in jq kustomize python3 go; do
    command -v "$t" >/dev/null 2>&1 || die "STUDY=observe needs $t"
  done
  dirty="$(git status --porcelain -- . 2>&1)" || die "STUDY=observe could not read the tree: ${dirty:0:200}"
  [[ -z "$dirty" ]] || die "STUDY=observe: the working tree has uncommitted changes, and its images and runner come from a commit"
  repos_out="$(aws ecr describe-repositories --region "$REGION" --repository-names "${E2E_REPOS[@]}" \
    --query 'repositories[].repositoryName' --output text 2>&1)" ||
    die "STUDY=observe could not read its ECR repositories (${E2E_REPOS[*]}): ${repos_out:0:200}"
  for r in "${E2E_REPOS[@]}"; do
    grep -qw -- "$r" <<<"$repos_out" || die "STUDY=observe: ECR repository $r is missing"
  done
  # shellcheck source=hack/lib/boundary-gates.sh
  . hack/lib/boundary-gates.sh || die "could not source hack/lib/boundary-gates.sh"
fi

if [[ "$STUDY" == e2e ]]; then
  [[ -z "$SERVE$TRAIN" ]] || die "STUDY=e2e runs on the CPU node and buys nothing; it does not combine with SERVE or TRAIN"
  [[ "${KEEP_UP:-}" != yes ]] ||
    die "STUDY=e2e refuses KEEP_UP=yes: it clears what Argo CD deployed, so the cluster it would leave up is not the GitOps one"
  [[ "$E2E_BUDGET" =~ ^[1-9][0-9]*$ ]] || die "E2E_BUDGET must be a whole number of seconds; it is '$E2E_BUDGET'"
  # About 25 minutes for the cluster, Argo CD and the baseline, then at most 15 for clearing it and 10 for releasing the
  # Postgres volume (e2e_clear_gitops and e2e_release_volumes).
  # TENANT_BOUNDARY=yes adds its suite and waits (BOUNDARY_TOTAL), so its refusal names the whole session's need.
  # OTEL_LOAD=yes adds its run and waits (OTEL_TOTAL) the same way, and GATEWAY_HA=yes its study (GATEWAY_HA_TOTAL).
  if ((TTL_MINUTES * 60 < E2E_BUDGET + BOUNDARY_TOTAL + OTEL_TOTAL + GATEWAY_HA_TOTAL + 3000)); then
    die "STUDY=e2e needs TTL_MINUTES of at least $(((E2E_BUDGET + BOUNDARY_TOTAL + OTEL_TOTAL + GATEWAY_HA_TOTAL + 3000 + 59) / 60)) for its waits; it is $TTL_MINUTES"
  fi
  # shellcheck source=hack/lib/restart-session.sh
  . hack/lib/restart-session.sh
  why="$(restart_credential_refusal $((TTL_MINUTES + KILL_DESTROY_MINUTES)))" || die "STUDY=e2e: $why"
  log "$why"
  CREDENTIAL_PIN=yes
  command -v docker >/dev/null 2>&1 || die "STUDY=e2e needs docker to build the harness's images"
  dirty="$(git status --porcelain -- . ':!hack/e2e-kind/runs' 2>&1)" || die "STUDY=e2e could not read the tree: ${dirty:0:200}"
  [[ -z "$dirty" ]] || die "STUDY=e2e: the working tree has uncommitted changes, and the harness runs only a commit"
  repos_out="$(aws ecr describe-repositories --region "$REGION" --repository-names "${E2E_REPOS[@]}" \
    --query 'repositories[].repositoryName' --output text 2>&1)" ||
    die "STUDY=e2e could not read its ECR repositories (${E2E_REPOS[*]}); apply them in infra/aws/bootstrap first: ${repos_out:0:200}"
  for r in "${E2E_REPOS[@]}"; do
    grep -qw -- "$r" <<<"$repos_out" || die "STUDY=e2e: ECR repository $r is missing"
  done
fi

if [[ "$SERVE" == yes || -n "$TRAIN" || "$STUDY" == prefixroute || "$STUDY" == gpucase || "$STUDY" == sched || "$STUDY" == late || "$STUDY" == wronganswers || "$STUDY" == kindstudies || "$STUDY" == e2e ]]; then
  # The nightly destroy removes the whole cluster and neither deadline covers it. Its cron has been seen to drift
  # by hours, so a time window is not enough: a destroy run queued or in progress refuses too, and the residual
  # risk -- a late cron firing inside the session -- is the operator's to rule out by disabling the workflow.
  # Disabled by hand, its schedule cannot fire at all, so only then is the window not enforced; the pending-run check
  # holds either way, because disabling a workflow does not cancel a run already queued.
  command -v gh >/dev/null 2>&1 || die "gh is needed to check the nightly destroy workflow before buying a card"
  destroy_state="$(gh api repos/lkhun9311/gpu-platform-control-plane/actions/workflows/destroy.yml --jq .state 2>&1)" ||
    die "could not read the nightly destroy workflow's state ($destroy_state)"
  # The retarget registration requires the workflow disabled whatever the hour, because a run scheduled after the one
  # look below at the queue would not be seen (codex gpt-6-astra attack of the retarget registration).
  if [[ "$TRAIN" == restart ]]; then
    why="$(restart_destroy_refusal "$destroy_state")" || die "$why"
  fi
  if [[ "$destroy_state" == disabled_manually ]]; then
    log "the nightly destroy workflow is disabled_manually, so its 18:00 UTC window is not enforced"
  else
    now_min=$((10#$(date -u +%H) * 60 + 10#$(date -u +%M)))
    destroy_min=$((18 * 60))
    ((destroy_min <= now_min - 120)) && destroy_min=$((destroy_min + 1440))
    if ((destroy_min - now_min < TTL_MINUTES + 120 && destroy_min - now_min > -120)); then
      die "the nightly destroy (.github/workflows/destroy.yml, 18:00 UTC, state '$destroy_state') falls within two hours of this session's ${TTL_MINUTES} min; disable the workflow (gh workflow disable destroy.yml) or start later"
    fi
  fi
  # Every run of the workflow's whole history is listed and each not completed is counted: the five latest once hid an
  # older one still waiting for its environment's approval, and asking status by status missed a run that moved from
  # pending to in_progress between two of the questions (codex gpt-6-astra attacks of the retarget registration).
  # --paginate applies the filter to each page, so the counts are added up here.
  counts="$(gh api --paginate "repos/lkhun9311/gpu-platform-control-plane/actions/workflows/destroy.yml/runs?per_page=100" \
    --jq '[.workflow_runs[] | select(.status != "completed")] | length' 2>&1)" ||
    die "could not list the destroy workflow's runs ($counts)"
  destroy_runs=0
  for n in $counts; do
    [[ "$n" =~ ^[0-9]+$ ]] || die "GitHub answered '$n' for the destroy runs not completed, not a count"
    destroy_runs=$((destroy_runs + n))
  done
  [[ -n "$counts" ]] || die "GitHub listed no page of destroy runs, so none is shown to be finished"
  [[ "$destroy_runs" == 0 ]] || die "$destroy_runs destroy workflow run(s) are not completed; wait for them"
  if [[ "$TRAIN" == restart ]]; then
    why="$(restart_corpus_refusal)" || die "$why"
    log "$why"
  fi
fi

# --- STUDY=sched: what must hold before anything is built (hack/lib/sched-session.sh) ------------------
if [[ "$STUDY" == sched ]]; then
  # shellcheck source=hack/lib/sched-session.sh
  . hack/lib/sched-session.sh || die "could not source hack/lib/sched-session.sh"
  sched_gates
fi

# --- STUDY=late: what must hold before anything is built (hack/lib/late-session.sh) --------------------
if [[ "$STUDY" == late ]]; then
  # shellcheck source=hack/lib/late-session.sh
  . hack/lib/late-session.sh || die "could not source hack/lib/late-session.sh"
  late_gates
fi

# --- STUDY=wronganswers: what must hold before anything is built (hack/lib/wrong-session.sh) -----------
if [[ "$STUDY" == wronganswers ]]; then
  # shellcheck source=hack/lib/wrong-session.sh
  . hack/lib/wrong-session.sh || die "could not source hack/lib/wrong-session.sh"
  wrong_gates
fi

# --- STUDY=kindstudies: what must hold before anything is built (hack/lib/studies-session.sh) ----------
if [[ "$STUDY" == kindstudies ]]; then
  # shellcheck source=hack/lib/studies-session.sh
  . hack/lib/studies-session.sh || die "could not source hack/lib/studies-session.sh"
  studies_gates
fi

# --- The account, read before anything is created -----------------------------------------------------
#
# A profile name is not an account: credentials in the environment take precedence over AWS_PROFILE, so a shell left
# holding another account's keys would build there, and the state bucket's account would only refuse at init
# (gpt-6-astra's review of 116092ef, r5 finding 8).
for v in AWS_ACCESS_KEY_ID AWS_SECRET_ACCESS_KEY AWS_SESSION_TOKEN; do
  [[ -z "${!v:-}" ]] || die "$v is set in the environment, and environment credentials take precedence over AWS_PROFILE=$AWS_PROFILE; unset it"
done
# The checked credential becomes the environment's here, after the refusal above has shown the environment held none of
# its own, and before the account is read, so the account checked is the pinned credential's.
# Everything after this line, the kill switch's destroy included, runs on it; restart_credential_pin says why.
# The expiry is measured again on the credential exported, since minutes may have passed since the first check.
if [[ -n "$CREDENTIAL_PIN" ]]; then
  restart_credential_pin $((TTL_MINUTES + KILL_DESTROY_MINUTES)) || die "the credential to pin: $RESTART_CREDENTIAL_WHY"
  log "$RESTART_CREDENTIAL_WHY"
fi
# The account, the state bucket and its key come from the environment or the lab file outside this public repository.
# LAB_ACCOUNT is the expected value the caller's account is compared with, so it is never read from that caller.
# Loading here also exports TF_VAR_allowed_account_ids, which the applies below and the kill switch armed after this need.
# shellcheck source=hack/lib/lab-env.sh
. hack/lib/lab-env.sh || die "could not source hack/lib/lab-env.sh"
lab_env_load LAB_ACCOUNT STATE_BUCKET STATE_KMS || die "the lab's coordinates are not set"
caller_account="$(aws sts get-caller-identity --query Account --output text 2>&1)" ||
  die "could not read the caller's account: $caller_account"
[[ "$caller_account" == "$LAB_ACCOUNT" ]] ||
  die "the credentials are for account $caller_account; paid sessions run only in gpu-lab ($LAB_ACCOUNT)"

# --- The large images, in the account's ECR before anything is created ---------------------------------
#
# A node falls back to the public registry without a word, so a mirror that lacks an image shows only on the bill.
# In December 2026 1,747 GB crossed the NAT gateway, for about $103.
# shellcheck source=hack/lib/node-mirror.sh
. hack/lib/node-mirror.sh || die "could not source hack/lib/node-mirror.sh"
MIRROR_DIR="$EXDIR/node-mirror"
mkdir -p "$MIRROR_DIR" || die "could not make $MIRROR_DIR"
if why="$(mirror_preflight "$REGION" "$MIRROR_DIR")"; then
  log "$why"
elif [[ -n "${IMAGE_MIRROR_WAIVED:-}" ]]; then
  log "$why; allowed, because: $IMAGE_MIRROR_WAIVED"
else
  die "$why; run hack/mirror-public-images.sh, or say why not in IMAGE_MIRROR_WAIVED"
fi

# --- TENANT_BOUNDARY=yes: the registered price and schema gates, before anything is armed or billed -------------
if [[ "$TENANT_BOUNDARY" == yes ]]; then
  mkdir -p "$EXDIR/boundary" || die "could not make $EXDIR/boundary"
  # The marker goes in before any output and leaves only when the final scan finds the record clean, so a session that
  # stopped early, or a TTL that killed it, leaves a record that still says it was never scanned.
  echo "not scanned for public addresses; see boundary_run in hack/eks-gitops-session.sh" >"$EXDIR/boundary/DO-NOT-ARCHIVE" ||
    die "could not mark $EXDIR/boundary"
  gate="$(boundary_price_gate "$EXDIR/boundary")" || die "TENANT_BOUNDARY=yes: $gate"
  log "TENANT_BOUNDARY=yes: $gate"
  gate="$(boundary_schema_gate "$EXDIR/boundary" "$REGION")" || die "TENANT_BOUNDARY=yes: $gate"
  log "TENANT_BOUNDARY=yes: $gate"
fi

# --- STUDY=failover preparation, completed before the lease and watchdog are armed ---------------------

# failover_prepare pins the runner and builds the controller before the session leaves any safety record behind.
FAILOVER_OPERATOR_IMAGE=""
failover_prepare() {
  local root="$EXDIR/serving-failover" source="$EXDIR/serving-failover/source"
  local head launched_at registry repository tag digest image
  [[ ! -e "$root/run" ]] || { bad "failover: output path already exists at $root/run"; return 1; }
  # The CPU preflight refuses a used output directory only after the cluster exists, so a reused one is refused here.
  [[ ! -e "$root/preflight" ]] || { bad "failover: output path already exists at $root/preflight"; return 1; }
  head="$(git rev-parse HEAD 2>&1)" || { bad "failover: could not read HEAD: $head"; return 1; }
  [[ "$head" =~ ^[0-9a-f]{40}$ ]] || { bad "failover: HEAD is not a commit hash: $head"; return 1; }
  launched_at=$(date +%s)
  # A clean extraction root keeps files absent from this commit out of a reused evidence directory.
  rm -rf "$source" || { bad "failover: could not remove the previous pinned source"; return 1; }
  mkdir -p "$source" || { bad "failover: could not make the pinned runner and image source"; return 1; }
  printf '%s\n' "$head" >"$root/tooling-commit.txt" || { bad "failover: could not record $head"; return 1; }
  git archive "$head" | tar -x -C "$source" || { bad "failover: could not stage the pinned source from $head"; return 1; }
  registry="$LAB_ACCOUNT.dkr.ecr.$REGION.amazonaws.com"
  repository=gpu-platform-e2e/controller
  tag="failover-${head:0:12}-${launched_at}"
  image="$registry/$repository:$tag"
  aws ecr describe-repositories --region "$REGION" --repository-names "$repository" \
    --query 'repositories[0].repositoryName' --output text >>"$root/image.log" 2>&1 || {
    bad "failover: ECR repository $repository is unavailable"
    return 1
  }
  aws ecr get-login-password --region "$REGION" 2>>"$root/image.log" |
    docker login --username AWS --password-stdin "$registry" >>"$root/image.log" 2>&1 || {
    bad "failover: docker could not log in to the controller registry"
    return 1
  }
  # shellcheck source=hack/lib/build-stages.sh
  . hack/lib/build-stages.sh && drop_old_build_stages >>"$root/image.log" 2>&1
  DOCKER_BUILDKIT=0 docker build --cpuset-cpus "${CPUSET:-16-31}" --build-arg TARGETARCH=amd64 \
    -t "$image" -f "$source/Dockerfile" "$source" >>"$root/image.log" 2>&1 || {
    bad "failover: controller image build failed"
    return 1
  }
  docker push "$image" >>"$root/image.log" 2>&1 || { bad "failover: controller image push failed"; return 1; }
  digest="$(aws ecr describe-images --region "$REGION" --repository-name "$repository" --image-ids imageTag="$tag" \
    --query 'imageDetails[0].imageDigest' --output text 2>>"$root/image.log")" || {
    bad "failover: could not resolve the pushed controller digest"
    return 1
  }
  [[ "$digest" =~ ^sha256:[0-9a-f]{64}$ ]] || { bad "failover: ECR returned an invalid controller digest"; return 1; }
  FAILOVER_OPERATOR_IMAGE="$registry/$repository@$digest"
  printf '%s\n' "$FAILOVER_OPERATOR_IMAGE" >"$root/operator-image.txt" || {
    bad "failover: could not record the controller image"
    return 1
  }
  ok "failover: pinned tooling and controller image from $head"
}

if [[ "$STUDY" == failover ]] && ! failover_prepare; then
  die "the failover runner or controller image could not be prepared before cluster apply"
fi
# Preparation can consume the credential margin, so refusal here must precede every safety record.
if [[ "$STUDY" == failover && -n "$CREDENTIAL_PIN" ]]; then
  why="$(restart_credential_expiry_refusal $((TTL_MINUTES + KILL_DESTROY_MINUTES)) \
    <<<"{\"Expiration\": \"${AWS_CREDENTIAL_EXPIRATION:-}\"}")" ||
    die "the pinned credential would not outlast the session after failover preparation: $why"
fi

# --- STUDY=kindstudies: its images, before the lease and watchdog are armed ----------------------------
if [[ "$STUDY" == kindstudies ]]; then
  why="$(studies_prepare)" || die "STUDY=kindstudies: $why; no cluster is built"
  log "STUDY=kindstudies: $why"
  why="$(studies_still_rehearsed)" || die "STUDY=kindstudies: $why; no cluster is built"
fi

# --- The session lease, armed before the kill switch and before anything is created --------------------
#
# Before the watchdog, because a refusal here must leave nothing armed: a watchdog armed and then left by this refusal
# would destroy the shared state's cluster at its TTL (the adversarial review of this design, round 1).
# The watchdog below runs on this machine and dies with it. The lease is read every five minutes by the session reaper
# in the account (infra/aws/bootstrap/reaper.tf), which deletes this session's billing resources once the lease's
# deadline passes: the watchdog's TTL plus its destroy allowance plus fifteen minutes, so the laptop's own destroy always
# has its turn first and the reaper acts only when that never came (r5 finding 3, proposal P1).
# A watchdog still armed from an earlier session would destroy this one's cluster at its own TTL, because every session
# builds into the same state (killswitch_others).
others="$(killswitch_others | paste -sd' ')"
[[ -z "$others" ]] || die "a kill switch watchdog from an earlier session is still armed (pid $others) and would destroy this session's cluster when it fires; disarm it (kill -- -PID) once its own cluster is confirmed gone, then start again"
# A lease covers only a cluster this session creates, and every session of every name builds into the one
# cluster/terraform.tfstate, so any cluster already in the Region, of this name or another, belongs to a session this
# one would replace or the reaper would delete (round 3 of the adversarial review). It is torn down first.
if ! existing="$(aws eks list-clusters --region "$REGION" --query clusters --output text 2>&1)"; then
  die "could not list the Region's EKS clusters: ${existing:0:200}"
fi
existing="$(tr -s ' \t\n' ' ' <<<"$existing" | sed 's/^ //; s/ $//; s/^None$//')"
[[ -z "$existing" ]] ||
  die "an EKS cluster already exists in $REGION ($existing); every session shares one terraform state, so tear it down first"
LEASE_REAP_AT=$(($(date +%s) + TTL_MINUTES * 60 + KILL_DESTROY_MINUTES * 60 + 15 * 60))
# The lease is named for this session, not the cluster: a delayed removal of an earlier session's lease then cannot
# remove this one, and the watchdog, the reaper and the teardown all name exactly this session's.
LEASE_KEY="$(lease_key "$(basename "$EXDIR")-$(date -u +%Y%m%dT%H%M%SZ)")"
lease_arm "$LEASE_KEY" "$REGION" "$LEASE_REAP_AT" "$CLUSTER" 2>>"$EXDIR/session.log" ||
  die "could not arm the session lease (see session.log); refusing to create anything the cloud side could not clean up"
log "session lease armed: $(lease_name "$LEASE_KEY"), reaped from $(lease_iso "$LEASE_REAP_AT") if nothing tears down first"

# --- The kill switch, armed before anything is created ------------------------------------------------
#
# Budgets are not a kill switch: their data updates a few times a day, and this month's thresholds have all
# been crossed already, so nothing will warn. A detached watchdog destroys the cluster after TTL_MINUTES
# whether this script finishes, hangs, or the terminal dies.
KILL_LOG="$EXDIR/ttl-kill-switch.log"
KILL_PIDFILE="$EXDIR/ttl.pid"
# A reused EXDIR holds the last session's pid, which the loop below read before the new watchdog wrote its own; the
# session would then disarm a dead process and leave its live watchdog to destroy the cluster (gpt-6-astra's defect
# review of #505).
rm -f "$KILL_PIDFILE" && [[ ! -e "$KILL_PIDFILE" ]] || die "could not remove the stale $KILL_PIDFILE before arming the kill switch"
# This session's pid goes with it, so a session still running at the TTL is stopped before the destroy, rather than left
# holding the state lock the destroy needs.
# Under systemd-run the watchdog gets a scope of its own, or the unit's stop would kill it with the session.
# The pinned credential cannot refresh, and the watchdog's TTL starts here, not at the pin, so the pin's margin is spent
# by every call between the two.
# Its expiry is measured again against the watchdog's own deadline before the watchdog is armed.
if [[ -n "$CREDENTIAL_PIN" ]]; then
  why="$(restart_credential_expiry_refusal $((TTL_MINUTES + KILL_DESTROY_MINUTES)) \
    <<<"{\"Expiration\": \"${AWS_CREDENTIAL_EXPIRATION:-}\"}")" ||
    die "the pinned credential would not outlast the kill switch armed now: $why"
fi
mapfile -t KILL_SCOPE < <(killswitch_scope "$(basename "$EXDIR")")
"${KILL_SCOPE[@]}" setsid nohup bash -c "$(killswitch_program "$KILL_PIDFILE" "$KILL_LOG" "$PWD" $((TTL_MINUTES * 60)) \
  $((KILL_DESTROY_MINUTES * 60)) "${AWS_PROFILE:-}" "$REGION" "$CLUSTER_DIR" "$CLUSTER" "$TF_TRAIN_VARS" "$EXDIR" "" $$ \
  "$(lease_name "$LEASE_KEY")")" >/dev/null 2>&1 &
# The watchdog reports its own pid, because `$!` here is the setsid process and not the watchdog.
#
# setsid forks the new session leader and exits, so `$!` names something that is already dead by the time the
# run ends -- and the disarm at the end killed it and nothing else. The first run of this script logged "kill
# switch disarmed" and left two watchdog processes alive, due to fire two hours later against whatever
# cluster existed then. So the watchdog writes its pid and the disarm reads it back, and refusing to build
# without one is deliberate: a session with no working kill switch is the thing this file exists to prevent.
KILL_PID=""
# Five seconds, since registering a systemd scope takes longer than a bare setsid.
for _ in $(seq 25); do
  KILL_PID="$(cat "$KILL_PIDFILE" 2>/dev/null || true)"
  [[ -n "$KILL_PID" ]] && break
  sleep 0.2
done
[[ -n "$KILL_PID" ]] || die "the TTL watchdog never reported its pid; refusing to create anything without a kill switch"
killswitch_outside_unit "$KILL_PID" ||
  die "the TTL watchdog (pid $KILL_PID) is in this session's systemd unit and would die with it; refusing to create anything"
log "TTL kill switch armed: PID $KILL_PID, fires in ${TTL_MINUTES}m, log $KILL_LOG"
# When it fires, so the GPU deadline can be set to beat it rather than to a fresh TTL of its own.
KILL_AT=$(($(date +%s) + TTL_MINUTES * 60))
# watchdog_gone is killswitch_gone of this session's watchdog (hack/lib/session-teardown.sh), which ignores a zombie.
watchdog_gone() { killswitch_gone "$KILL_PID"; }

# ttl_role_from_state: the TTL role's ARN from the bootstrap root's state, or nothing, with one line saying why.
# The bootstrap root is not initialised in a worktree, so its "Backend initialization required" block filled the session
# log of all three paid restart runs while ttl_arm read the role from IAM as designed, and one copy of the read sent the
# error to /dev/null; the error goes to terraform.log, and the session log says what was done instead.
ttl_role_from_state() {
  local arn
  if arn="$(terraform -chdir=infra/aws/bootstrap output -raw ttl_scaledown_role_arn 2>>"$EXDIR/terraform.log")"; then
    printf '%s' "$arn"
  else
    log "the bootstrap root's state was not read (its error is in terraform.log), so ttl_arm reads the TTL role from IAM" >&2
  fi
}

# disarm stops the watchdog and any destroy it has already started (killswitch_disarm).
disarm() {
  local out
  out="$(killswitch_disarm "$KILL_PID" "$KILL_PIDFILE")" || {
    bad "the TTL watchdog or its destroy survived disarming ($out); kill them by hand before the next session"
    return 1
  }
}

# --- Build ---------------------------------------------------------------------------------------------

log "terraform init (cluster)"
terraform -chdir="$CLUSTER_DIR" init -input=false -reconfigure \
  -backend-config="bucket=$STATE_BUCKET" -backend-config="kms_key_id=$STATE_KMS" \
  >>"$EXDIR/terraform.log" 2>&1 || die "cluster init"

# tag_session_mounts: the project tag on the restart volume's interfaces, for the reaper and CI (tag_mount_interfaces).
#
# Not a bad(): that would count as a failed baseline and stop the session from buying what it was paid to measure.
# The warning is repeated at the end, and the session's own teardown does not need the tag.
MOUNT_TAG_WARNING=""
tag_session_mounts() {
  local fs why
  [[ "$TF_TRAIN_VARS" == *"-var=efs_enabled=true"* ]] || return 0
  fs="$(timeout -k 5 120 terraform -chdir="$CLUSTER_DIR" output -raw efs_file_system_id 2>>"$EXDIR/terraform.log")" || fs=""
  if why="$(tag_mount_interfaces "$REGION" "$fs")"; then
    log "the mount target's interface carries the project tag: $why"
    return 0
  fi
  MOUNT_TAG_WARNING="WARNING: the EFS mount target's interface has no project tag ($why). If this session cannot tear itself down, the reaper may be refused and the file system then stays and bills: tag it by hand (aws ec2 create-tags --resources <eni> --tags Key=project,Value=gpu-platform-control-plane)"
  log "$MOUNT_TAG_WARNING" >&2
}

started=$(date +%s)
log "terraform apply (cluster) -- this is where the billing starts"
# CLUSTER is passed to Terraform, not only to kubectl.
#
# The name reached `aws eks update-kubeconfig` and never reached the root that creates the cluster, so both
# sides fell back to their own default and agreed by luck. Setting CLUSTER to anything else would have built
# one cluster and pointed every later step at another -- and the destroy below would have torn down the
# default rather than the one this session made.
terraform -chdir="$CLUSTER_DIR" apply -auto-approve -input=false \
  -var="region=$REGION" -var="cluster_name=$CLUSTER" -var="api_public_access_cidrs=[\"$EGRESS_CIDR\"]" $TF_TRAIN_VARS \
  >>"$EXDIR/terraform.log" 2>&1 || {
  # An apply that failed late can already have made the mount target.
  tag_session_mounts
  die "cluster apply failed; the kill switch still holds at PID $KILL_PID"
}
tag_session_mounts
log "cluster up in $(( $(date +%s) - started ))s"

endpoint="$(terraform -chdir="$CLUSTER_DIR" output -raw cluster_endpoint)"
ca="$(terraform -chdir="$CLUSTER_DIR" output -raw cluster_ca)"
[[ -n "$endpoint" && -n "$ca" ]] || die "cluster outputs are empty; argo-bootstrap cannot authenticate"

aws eks update-kubeconfig --name "$CLUSTER" --region "$REGION" --alias "$CLUSTER" \
  >>"$EXDIR/terraform.log" 2>&1 || die "update-kubeconfig"
# This cluster's VPC, read while the cluster exists, so the teardown's CNI sweep can be bound to it rather than to
# whichever project-tagged VPC happens to be the only one left (sweep_leaked_cni_enis).
SESSION_VPC="$(aws eks describe-cluster --region "$REGION" --name "$CLUSTER" \
  --query 'cluster.resourcesVpcConfig.vpcId' --output text 2>>"$EXDIR/terraform.log")" || SESSION_VPC=""
if [[ "$SESSION_VPC" =~ ^vpc-[0-9a-f]+$ ]]; then
  printf '%s\n' "$SESSION_VPC" >"$EXDIR/vpc-id.txt"
  # The reaper finds the VPC by the cluster while the cluster exists and by its name after; the record is the third way.
  lease_update "$LEASE_KEY" "$REGION" vpc_id "$SESSION_VPC" 2>>"$EXDIR/session.log" ||
    log "warning: could not record the VPC in the session lease; the reaper falls back to the cluster and the VPC's name"
else
  log "warning: could not read this cluster's VPC ('${SESSION_VPC:0:80}'); a CNI sweep at teardown will delete nothing"
  SESSION_VPC=""
fi
why="$(mirror_nat "$REGION" "$SESSION_VPC" "$MIRROR_DIR/nat.txt")" || log "warning: $why; the gigabytes through it will be NO RESULT"

log "terraform init + apply (argo-bootstrap): the pinned argo-cd chart, installed by its own root"
terraform -chdir="$ARGO_DIR" init -input=false -reconfigure \
  -backend-config="bucket=$STATE_BUCKET" -backend-config="kms_key_id=$STATE_KMS" \
  >>"$EXDIR/terraform.log" 2>&1 || die "argo init"
# The cluster's name and region too: the providers' token helper authenticates for var.cluster_name, whose default is
# gpu-platform, so a session with another CLUSTER installed nothing and paid for the cluster meanwhile (gpt-6-astra's
# review of 116092ef, r5 finding 10).
terraform -chdir="$ARGO_DIR" apply -auto-approve -input=false \
  -var="cluster_endpoint=$endpoint" -var="cluster_ca=$ca" -var="cluster_name=$CLUSTER" -var="region=$REGION" \
  >>"$EXDIR/terraform.log" 2>&1 || die "argo apply"
ok "Argo CD installed by its own Terraform root"

# --- The claim -----------------------------------------------------------------------------------------
#
# Every step below is the same script the clean-kind rehearsal passed, against the same bars.
export CONTEXT="$CLUSTER"
for step in apply seed-key verify; do
  log "runbook: $step"
  if EXDIR="$EXDIR/runbook-$step" hack/eks-gitops-runbook.sh "$step" >>"$EXDIR/session.log" 2>&1; then
    ok "runbook $step"
  else
    bad "runbook $step (see $EXDIR/runbook-$step)"
  fi
done

# --- Serving one request on a GPU (SERVE=yes) ------------------------------------------------------------
#
# docs/superpowers/specs/2026-10-12-serve-one-request-on-eks-design.md, section 2. Off unless asked for, because
# it buys a card on top of the cluster.
GPU_TTL_FILE="$EXDIR/gpu-ttl-schedule.txt"
GPU_INSTANCES_FILE="$EXDIR/gpu-instances.txt"
SCALED_UP=""
GPU_ARMED=""
kc() { kubectl --context "$CLUSTER" --request-timeout=20s "$@"; }
# session_kubectl_by DEADLINE ARGS...: the kubectl binary with ARGS, cut at 20 s or at DEADLINE (on the phase_mono clock), refused once
# DEADLINE has passed.
# A shared library's own kubectl calls carry only a request timeout, which a hanging credential helper outlasts, so a
# phase that buys time on GPUs runs them with `kubectl() { session_kubectl_by ...; }` in its substitution (codex
# gpt-6-astra attack of the retarget registration, which held T6 past its budget with a sleeping kubectl).
session_kubectl_by() {
  local t=$(($1 - $(phase_mono))) bin
  shift
  ((t <= 20)) || t=20
  ((t >= 1)) || {
    echo "the phase's deadline has passed; kubectl $* was not run" >&2
    return 1
  }
  bin="$(type -P kubectl)" || {
    echo "no kubectl on PATH" >&2
    return 127
  }
  timeout -k 2 "$t" "$bin" "$@"
}
# with_kubectl_by DEADLINE FN ARGS...: FN with its kubectl calls through session_kubectl_by DEADLINE, for a paid phase;
# the override is set inside the phase's subshell, so it ends with the phase.
with_kubectl_by() {
  local dl="$1"
  shift
  # shellcheck disable=SC2329  # called by FN
  kubectl() { session_kubectl_by "$dl" "$@"; }
  "$@"
}

# ready_names reads a list of objects as JSON on stdin and prints the names of those whose Ready condition is
# True. kubectl's JSONPath cannot do this: a filter nested inside a filter is refused as "unterminated filter",
# and with stderr discarded that refusal read as "nothing is Ready".
ready_names() {
  python3 -c '
import json, sys
try:
    items = json.load(sys.stdin).get("items", [])
except Exception:
    sys.exit(3)
for o in items:
    conds = (o.get("status") or {}).get("conditions") or []
    if any(c.get("type") == "Ready" and c.get("status") == "True" for c in conds):
        print(o["metadata"]["name"])
'
}

# The serving steps run with one evidence directory, because serve-sync records the tenant key the later steps
# send: a fresh directory per step would leave them with no key and read as the chain failing.
serve_step() {
  log "runbook: $1"
  if EXDIR="$EXDIR/runbook-serve" hack/eks-gitops-runbook.sh "$1" >>"$EXDIR/session.log" 2>&1; then
    ok "runbook $1"
    return 0
  fi
  bad "runbook $1 (see $EXDIR/runbook-serve)"
  return 1
}

# release_step runs one phase of the release gate; prepare runs before the card, with no GPU deadline yet, so it gets
# the session's own; run gets the card's, less the teardown's ten minutes.
# prepare pins the runner and everything it reads from the commit it records, and run launches that copy, never the
# checkout's: the card is held for hours, and a checkout changed meanwhile would otherwise run, apply and score other
# files under the recorded commit's name.
# A checkout cannot change this session's own text the same way: git replaces a file rather than rewriting it, and bash
# keeps reading the one it opened at launch.
release_step() {
  local deadline=$KILL_AT runner=hack/eks-serve/release-study/run.sh
  if [[ "$1" == run ]]; then
    deadline=$GPU_DEADLINE
    runner="$EXDIR/release-study/tooling/hack/eks-serve/release-study/run.sh"
    [[ -f "$runner" ]] || {
      bad "release gate run: prepare pinned no runner at $runner"
      return 1
    }
  fi
  log "release gate: $1 ($runner)"
  if CONTEXT="$CLUSTER" EXDIR="$EXDIR" STUDY_DEADLINE="$deadline" TEARDOWN_RESERVE=600 RELEASE_CARDS="$RELEASE_CARDS" \
    RELEASE_CAPACITY="$RELEASE_CAPACITY" REHEARSAL=0 WAIT_S="" CORRUPT_LKG="" bash "$runner" "$1" >>"$EXDIR/session.log" 2>&1; then
    ok "release gate $1: $(head -1 "$EXDIR/release-study/verdict.txt" 2>/dev/null || echo "finished, no verdict yet")"
    return 0
  fi
  bad "release gate $1: $(cat "$EXDIR/release-study/STOPPED" 2>/dev/null || head -1 "$EXDIR/release-study/verdict.txt" 2>/dev/null || echo 'no reason recorded')"
  return 1
}

# failover_handoff gives the pinned runner the card deadline less the requested ten-minute margin.
failover_handoff() {
  local runner="$EXDIR/serving-failover/source/hack/serving-failover/run.sh"
  local out="$EXDIR/serving-failover/run" deadline=$((GPU_DEADLINE - 600)) pinned
  pinned=$(cat "$EXDIR/serving-failover/tooling-commit.txt") || return 1
  # Empty takes the registered repetitions and window from the runner, whatever the launching shell exported.
  TARGET=eks CONTEXT="$CLUSTER" CONFIRM_CONTEXT="$CLUSTER" OPERATOR_IMAGE="$FAILOVER_OPERATOR_IMAGE" \
    FAILOVER_STUDY_CONFIRM="${FAILOVER_STUDY_CONFIRM:-}" DEADLINE="$deadline" PINNED_COMMIT="$pinned" \
    WINDOW="" ARMS="" KEEP=0 CLIENT_IMAGE="" bash "$runner" "$out"
}

# failover_step supervises the paid runner and reports the first verdict or stop reason it left.
failover_step() {
  local runner="$EXDIR/serving-failover/source/hack/serving-failover/run.sh"
  local out="$EXDIR/serving-failover/run" deadline summary
  [[ -f "$runner" ]] || { bad "failover: no pinned runner at $runner"; return 1; }
  [[ ! -e "$out" ]] || { bad "failover: output path already exists at $out"; return 1; }
  deadline=$(($(phase_mono) + GPU_DEADLINE - $(date +%s)))
  log "study: failover, until $(date -u -d "@$((GPU_DEADLINE - 600))" +%H:%M:%SZ)"
  if paid_phase failover "$deadline" failover_handoff >>"$EXDIR/session.log" 2>&1; then
    summary="$(head -1 "$out/verdict.txt" 2>/dev/null || head -1 "$out/STOPPED" 2>/dev/null || echo 'no verdict recorded')"
    ok "failover: ${summary:-no verdict recorded}"
    return 0
  fi
  summary="$(head -1 "$out/verdict.txt" 2>/dev/null || head -1 "$out/STOPPED" 2>/dev/null || echo 'no reason recorded')"
  bad "failover: ${summary:-no reason recorded}"
  return 1
}

# failover_preflight runs the pinned CPU-only checks, so a cluster that would refuse the study refuses it before a card bills.
# Its bound is the script's eight check bounds, its 150 s namespace cleanup and 60 s of slack,
# so the outer timeout never cuts the cleanup that keeps the probe namespace from outliving the check.
FAILOVER_PREFLIGHT_BOUND=$((60 + 30 + 60 + 60 + 300 + 60 + 300 + 600 + 150 + 60))
failover_preflight() {
  local runner="$EXDIR/serving-failover/source/hack/serving-failover/preflight-cpu.sh"
  local out="$EXDIR/serving-failover/preflight" reason="" rc=0
  [[ -f "$runner" ]] || { bad "failover CPU preflight: no pinned runner at $runner; no card is bought"; return 1; }
  # An empty CLIENT_IMAGE selects the pinned default here and in failover_handoff alike, so the image the preflight pulls
  # is the one the paid runner's client uses, whatever the launching shell exported.
  TARGET=eks CONTEXT="$CLUSTER" CONFIRM_CONTEXT="$CLUSTER" OPERATOR_IMAGE="$FAILOVER_OPERATOR_IMAGE" DEADLINE="$KILL_AT" \
    PREFLIGHT_GRACE_S=120 ENGINE_NS=serve-a CLIENT_IMAGE="" \
    timeout --kill-after=30 "$FAILOVER_PREFLIGHT_BOUND" bash "$runner" "$out" >>"$EXDIR/session.log" 2>&1 || rc=$?
  if ((rc == 0)); then
    ok "failover CPU preflight"
    return 0
  fi
  if [[ -f "$out/FAILED" ]]; then
    IFS= read -r reason <"$out/FAILED" || true
  fi
  # A refusal (exit 2) or a timeout writes no FAILED, so the exit status is what names it.
  bad "failover CPU preflight: ${reason:-exit $rc with no recorded check, see session.log}; no card is bought"
  return 1
}

# observe_step runs one phase of the observe study, prepare before the card and run on it, as release_step does.
# run's deadline leaves the collector fault cell its whole budget and waits, so the ladder stops early rather than it.
observe_step() {
  local deadline=$KILL_AT runner=hack/eks-serve/observe-study/run.sh
  if [[ "$1" == run ]]; then
    deadline=$((GPU_DEADLINE - OTEL_FAULT_BUDGET - OTEL_FAULT_WAITS))
    runner="$EXDIR/observe-study/tooling/hack/eks-serve/observe-study/run.sh"
    [[ -f "$runner" ]] || {
      bad "observe run: prepare pinned no runner at $runner"
      return 1
    }
  fi
  log "observe: $1 ($runner)"
  if env -u REHEARSAL -u REHEARSAL_SCALE -u ENGINE_FILE -u ENGINE_WAIT_S \
    CONTEXT="$CLUSTER" EXDIR="$EXDIR" STUDY_DEADLINE="$deadline" TEARDOWN_RESERVE=600 \
    OBSERVE_CONTRACT="$OBSERVE_CONTRACT" \
    bash "$runner" "$1" >>"$EXDIR/session.log" 2>&1; then
    ok "observe $1: $(tail -1 "$EXDIR/observe-study/run.log" 2>/dev/null)"
    return 0
  fi
  bad "observe $1: $(cat "$EXDIR/observe-study/STOPPED" 2>/dev/null || tail -1 "$EXDIR/observe-study/run.log" 2>/dev/null)"
  return 1
}

# observe_fault_cell: the collector fault cell on the card, with the first tenant on the pinned vLLM engine.
# The harness installs its own Kueue, operator and gateway, so Argo CD's applications go first, as STUDY=e2e clears
# them; the NVIDIA device plugin goes with them and is applied again from this commit, or no Pod could have the card.
# Its images are this commit's, built and pushed here, because the cell's span counters exist in no released image.
observe_fault_cell() {
  local dir="$EXDIR/otel-fault" registry tag commit rc=0 verdict found gpus i
  mkdir -p "$dir"
  # This study's engine holds the card and is no Application's, so clearing Argo CD's would leave it holding it.
  kc -n serve-a delete inferencedeployment observe --ignore-not-found --wait=true --timeout=300s >>"$dir/clear.log" 2>&1 ||
    { bad "otel fault: the observe engine was not deleted, so the card is not free"; return 1; }
  e2e_wait 300 kc -n serve-a get pod -l app.kubernetes.io/instance=observe -o name ||
    { bad "otel fault: the observe engine's Pod outlived its deletion by 300 s"; return 1; }
  if (($(date +%s) + OTEL_FAULT_BUDGET + OTEL_FAULT_WAITS > GPU_DEADLINE)); then
    bad "otel fault: $((GPU_DEADLINE - $(date +%s)))s are left on the card, short of its ${OTEL_FAULT_BUDGET}s and waits"
    return 1
  fi
  commit="$(git rev-parse HEAD)"
  tag="observe-${commit:0:12}"
  registry="$LAB_ACCOUNT.dkr.ecr.$REGION.amazonaws.com"
  log "otel fault: images $tag"
  aws ecr get-login-password --region "$REGION" 2>>"$dir/build.log" |
    docker login --username AWS --password-stdin "$registry" >>"$dir/build.log" 2>&1 ||
    { bad "otel fault: docker could not log in to $registry"; return 1; }
  for spec in "docker-build IMG=$registry/gpu-platform-e2e/controller:$tag" \
    "docker-build-gateway GATEWAY_IMG=$registry/gpu-platform-e2e/gateway:$tag" \
    "docker-build-benchharness BENCHHARNESS_IMG=$registry/gpu-platform-e2e/benchharness:$tag"; do
    # shellcheck disable=SC2086 # the target and its variable are two words.
    make $spec >>"$dir/build.log" 2>&1 || { bad "otel fault: make $spec failed (build.log)"; return 1; }
    docker push "${spec#*=}" >>"$dir/build.log" 2>&1 || { bad "otel fault: push ${spec#*=} failed"; return 1; }
  done
  log "otel fault: clearing what Argo CD deployed"
  E2E_DIR="$dir" e2e_clear_gitops || { bad "otel fault: Argo CD's applications did not clear (see $dir/clear.log)"; return 1; }
  # The plugin goes to kube-system: the clearing deleted the namespace its manifest names, and the harness below refuses
  # a cluster that already holds that namespace, so creating it again here would only move the failure.
  kustomize build config/nvidia-device-plugin | sed 's/^  namespace: .*/  namespace: kube-system/' | kc apply -f - >>"$dir/clear.log" 2>&1 ||
    { bad "otel fault: the NVIDIA device plugin could not be applied again"; return 1; }
  gpus=0
  for i in $(seq 1 60); do
    gpus="$(kc get nodes -o jsonpath='{range .items[*]}{.status.allocatable.nvidia\.com/gpu}{"\n"}{end}' 2>>"$dir/clear.log" |
      awk '{s += $1} END {print s + 0}')" || gpus=0
    ((gpus >= 1)) && break
    sleep 10
  done
  ((gpus >= 1)) || { bad "otel fault: no node advertised a GPU within 600 s of the plugin's return"; return 1; }
  printf 'image_tag=%s\nimage_commit=%s\n' "$tag" "$commit" >"$dir/inputs.txt"
  log "otel fault: the run, at most ${OTEL_FAULT_BUDGET}s"
  env -u KEEP -u N -u C -u STUB_URI -u EXPORT_INTERVAL_MS -u LOAD_TIMEOUT -u JAEGER_WAIT -u CLUSTER -u BLOCKS -u PACE_RPS \
    -u BLOCK_S -u FAULT_AT_S -u FAULT_HOLD_S -u SETTLE_S -u MAX_TOKENS \
    TARGET=existing ENGINE=vllm KUBE_CONTEXT="$CLUSTER" CONFIRM_CONTEXT="$CLUSTER" IMAGE_PREFIX="$registry/gpu-platform-e2e" \
    IMAGE_TAG="$tag" IMAGE_COMMIT="$commit" NETPOL_ALLOW_ALL=no OUT="$dir/run" KUSTOMIZE="$(command -v kustomize)" \
    CONTRACT="$OTEL_FAULT_CONTRACT" BLOCKS="$OTEL_FAULT_BLOCKS" PACE_RPS=10 BLOCK_S=210 \
    FAULT_AT_S=30 FAULT_HOLD_S=90 SETTLE_S=180 MAX_TOKENS=16 C=64 \
    timeout --signal=TERM --kill-after=120 "$OTEL_FAULT_BUDGET" bash hack/otel-load-kind.sh >"$dir/console.log" 2>&1 || rc=$?
  verdict="$(jq -r '.verdict // empty' "$dir/run/cell-verdict.json" 2>/dev/null || true)"
  if ((rc == 0)) && [[ "$verdict" == PASS ]]; then
    ok "otel fault: the cell scored PASS"
  else
    bad "otel fault: exit $rc, cell verdict '${verdict:-none}' ($(tail -1 "$dir/console.log")); see $dir/run"
  fi
  if found="$(boundary_public_ips "$dir")"; then
    ok "otel fault: no public IPv4 address in $dir"
  else
    echo "a public IPv4 address, or a file the scan could not read: $found" >"$dir/DO-NOT-ARCHIVE"
    bad "otel fault: $dir holds a public IPv4 address or an unreadable file: $found"
  fi
  return 0
}

# gpu_up runs as a condition, which switches errexit off inside it, so every command here is checked by hand:
# a guard whose query failed must refuse, never read the failure as an empty answer.
gpu_up() {
  # Another GPU group already billing would outlive this session's deadline, which names only $NODEGROUP.
  local ng_list ng sz others=""
  ng_list="$(aws eks list-nodegroups --cluster-name "$CLUSTER" --query 'nodegroups[?starts_with(@, `gpu`)]' --output text 2>&1)" || {
    bad "could not list $CLUSTER's node groups, so whether another card is running is unknown: $ng_list"
    return 1
  }
  for ng in $ng_list; do
    sz="$(aws eks describe-nodegroup --cluster-name "$CLUSTER" --nodegroup-name "$ng" --query 'nodegroup.scalingConfig.desiredSize' --output text 2>&1)" || {
      bad "could not read $ng's size; an unreadable node group is not a stopped one"
      return 1
    }
    [[ "$ng" == "$NODEGROUP" || "$sz" == 0 ]] || others="$others $ng($sz)"
  done
  [[ -z "$others" ]] || { bad "another GPU node group is already running:$others"; return 1; }

  # The price is read at purchase, because the figures in the repository disagree with each other; a session
  # that cannot say what it paid does not buy.
  # An On-Demand release card is priced from the list price into on-demand-price.txt, and no spot-price.txt is written,
  # so the evidence never shows a Spot price for a card that was not bought on Spot.
  if [[ "$STUDY" == release && "$RELEASE_CAPACITY" == ON_DEMAND ]]; then
    local od
    od="$(release_on_demand_gates purchase)" || {
      bad "$od; nothing is bought"
      return 1
    }
    ok "$od"
  elif ! aws ec2 describe-spot-price-history --region "$REGION" --instance-types "$SERVE_INSTANCE_TYPE" \
    --product-descriptions "Linux/UNIX" --start-time "$(date -u +%Y-%m-%dT%H:%M:%SZ)" \
    --query 'SpotPriceHistory[].[AvailabilityZone,SpotPrice]' --output text >"$EXDIR/spot-price.txt" 2>&1 ||
    [[ ! -s "$EXDIR/spot-price.txt" ]]; then
    bad "could not read the $SERVE_INSTANCE_TYPE Spot price ($(head -c 200 "$EXDIR/spot-price.txt")); no card is bought unpriced"
    return 1
  fi
  # A study holds the card for hours, so its price is a gate, not a record. Every zone is judged, because the
  # node group chooses the zone and this script does not.
  if [[ -n "$STUDY" && "$RELEASE_CAPACITY" != ON_DEMAND ]]; then
    local dear
    dear="$(awk -v max="$MAX_SPOT_PRICE" 'NF == 2 && $2 + 0 > max + 0 {printf "%s %s; ", $1, $2}' "$EXDIR/spot-price.txt")"
    if [[ -n "$dear" ]]; then
      bad "the $SERVE_INSTANCE_TYPE Spot price exceeds the study's ceiling of \$$MAX_SPOT_PRICE an hour in: $dear; nothing is bought"
      return 1
    fi
    ok "Spot price at most \$$MAX_SPOT_PRICE an hour in every zone ($(tr '\t\n' ' ;' <"$EXDIR/spot-price.txt"))"
  fi

  # The AWS deadline fires before the laptop watchdog, so the card is the first thing to go whichever clock
  # wins, and it must leave the serving steps their whole budget.
  local left_min gpu_min gpu_gap_min=10
  left_min=$(((KILL_AT - $(date +%s)) / 60))
  if [[ "$STUDY" == failover ]]; then
    gpu_gap_min=$(((FAILOVER_SCALE_DOWN_BUDGET + 59) / 60))
  fi
  gpu_min=$((left_min - gpu_gap_min))
  if ((gpu_min * 60 < SERVE_BUDGET)); then
    bad "the watchdog fires in ${left_min} min, leaving the card ${gpu_min} min against the ${SERVE_BUDGET}s its steps may take; raise TTL_MINUTES"
    return 1
  fi
  # The release and failover Spot studies opt out of Capacity Rebalance for the reason and with the cost stated in hack/lib/capacity-rebalance.sh.
  # Every other purchase keeps the setting EKS gave its group.
  # It goes before the deadlines, so a refusal leaves nothing armed and buys nothing.
  if [[ "$STUDY" == release || "$STUDY" == failover ]] && [[ "$RELEASE_CAPACITY" == SPOT ]]; then
    # shellcheck source=hack/lib/capacity-rebalance.sh
    . hack/lib/capacity-rebalance.sh
    local why
    why="$(rebalance_off "$CLUSTER" "$NODEGROUP" "$EXDIR/capacity-rebalance.txt")" || {
      bad "$why; no card is bought while the group may replace it on a rebalance recommendation"
      return 1
    }
    ok "$why"
  fi
  TTL_ROLE_ARN="${TTL_ROLE_ARN:-$(ttl_role_from_state)}"
  export TTL_ROLE_ARN
  # shellcheck source=hack/lib/gpu-ttl.sh
  . hack/lib/gpu-ttl.sh
  # The last read of the deploy branch before the deadline is armed and the cards are bought.
  deploy_recheck || return 1
  if ! ttl_arm "$CLUSTER" "$NODEGROUP" "$gpu_min" 2>>"$EXDIR/session.log"; then
    bad "could not register the GPU deadline; no card is bought without one"
    return 1
  fi
  # Marked and recorded here, before the lease is asked: the schedule exists from this line on, whatever fails next.
  # The lease write used to stand between the two, and its failure left a schedule that the teardown did not remove
  # and that no file named as this session's, so a clean teardown counted it as something still charging.
  GPU_ARMED=1
  if ! printf '%s\n' "$TTL_SCHEDULE_NAME" >"$GPU_TTL_FILE"; then
    bad "could not record the GPU deadline's name; the watchdog could not remove it later"
    return 1
  fi
  # The cloud-side copy of the same deadline, which holds the group at zero until no instance is left; the schedule
  # above asks once.
  if ! lease_set_gpu "$LEASE_KEY" "$REGION" $(($(date +%s) + gpu_min * 60)) "$NODEGROUP" 2>>"$EXDIR/session.log"; then
    bad "could not add the GPU deadline to the session lease; no node is bought without it"
    return 1
  fi
  GPU_DEADLINE=$(($(date +%s) + gpu_min * 60))
  ok "GPU deadline armed for ${gpu_min} min: $TTL_SCHEDULE_NAME"

  log "scaling $NODEGROUP to $SERVE_CARDS -- the card(s) start billing here"
  # Marked before the call, not after: a response lost after AWS accepted it would otherwise leave nothing to
  # scale back down.
  SCALED_UP=1
  aws eks update-nodegroup-config --cluster-name "$CLUSTER" --nodegroup-name "$NODEGROUP" \
    --scaling-config "minSize=0,maxSize=$SERVE_CARDS,desiredSize=$SERVE_CARDS" >>"$EXDIR/session.log" 2>&1 || {
    bad "could not scale $NODEGROUP up"
    return 1
  }
  # Recorded, not judged: the cards are bought by now, and a value that came back on is for the evidence to show.
  if [[ "$STUDY" == release || "$STUDY" == failover ]] && [[ "$RELEASE_CAPACITY" == SPOT ]]; then
    log "$(rebalance_read "$CLUSTER" "$NODEGROUP" "$EXDIR/capacity-rebalance.txt")"
  fi

  # Accepted is not arrived: a Spot refusal, or On-Demand capacity the zone lacks, leaves the request standing with no node.
  # Ready nodes, not the names listed, since a replaced Spot node can linger NotReady.
  # Every card asked for, since a surge with one card has nowhere to start the new engine.
  local deadline=$((SECONDS + WAIT_GPU_NODE)) nodes="" node
  while ((SECONDS < deadline)); do
    nodes="$(kc get nodes -l "eks.amazonaws.com/nodegroup=$NODEGROUP" \
      -o json 2>/dev/null | ready_names | head -"$SERVE_CARDS")"
    (($(grep -c . <<<"$nodes") == SERVE_CARDS)) && break
    sleep 15
  done
  (($(grep -c . <<<"$nodes") == SERVE_CARDS)) ||
    { bad "$(grep -c . <<<"$nodes") of $SERVE_CARDS Ready $NODEGROUP node(s) within ${WAIT_GPU_NODE}s (capacity, or the bootstrap)"; return 1; }
  # The instances this session bought, by their own IDs, so the scale-down can follow each to terminated.
  # printf, not the pipeline's own output: jsonpath ends without a newline, and the next ID appended to the file
  # would be glued onto this one.
  local iid
  for node in $nodes; do
    iid="$(kc get node "$node" -o jsonpath='{.spec.providerID}' 2>/dev/null | sed 's|.*/||')"
    [[ -n "$iid" ]] && printf '%s\n' "$iid" >>"$GPU_INSTANCES_FILE"
    ok "GPU node joined: $node (${iid:-no instance ID read})"
  done

  # S1: the real plugin's Pod Ready on each node and its card advertised, with no simulator anywhere, since the
  # simulator also advertises one GPU and would satisfy the count alone.
  deadline=$((SECONDS + WAIT_GPU_PLUGIN))
  local gpus="" plugin="" sims="" short
  while ((SECONDS < deadline)); do
    short=""
    for node in $nodes; do
      gpus="$(kc get node "$node" -o jsonpath='{.status.allocatable.nvidia\.com/gpu}' 2>/dev/null)"
      plugin="$(kc get pods -A -l app.kubernetes.io/component=nvidia-device-plugin --field-selector "spec.nodeName=$node" \
        -o json 2>/dev/null | ready_names | head -1)"
      [[ "$gpus" == 1 && -n "$plugin" ]] || short="$short $node(nvidia.com/gpu=${gpus:-none}, plugin '${plugin:-none}')"
    done
    [[ -z "$short" ]] && break
    sleep 10
  done
  sims="$(kc get pods -A -l app.kubernetes.io/component=gpu-simulator -o name 2>&1)" || sims="unreadable: $sims"
  # gpu-node.json keeps the one-card name and shape; a second card's record goes beside it.
  local n=0
  for node in $nodes; do
    n=$((n + 1))
    if ((n == 1)); then
      kc get node "$node" -o json >"$EXDIR/gpu-node.json" 2>/dev/null || true
    else
      kc get node "$node" -o json >"$EXDIR/gpu-node-$n.json" 2>/dev/null || true
    fi
  done
  kc get pods -A -l app.kubernetes.io/component=nvidia-device-plugin -o wide >"$EXDIR/gpu-plugin-pods.txt" 2>&1 || true
  if [[ -n "$short" ]]; then
    bad "S1: within ${WAIT_GPU_PLUGIN}s not every node advertised one GPU with a Ready plugin Pod:$short (gpu-plugin-pods.txt)"
    return 1
  fi
  if [[ -n "$sims" ]]; then
    bad "S1: the simulator is present ($sims), so the advertised GPU cannot be attributed to the real plugin"
    return 1
  fi
  ok "S1: a Ready plugin on each of $(tr '\n' ' ' <<<"$nodes"), each advertising nvidia.com/gpu: 1, and no simulator runs"
}

# record_instance_time IDS...: what services/billing needs to rate this session's instance time, written beside the
# rest of the evidence.
# instances.tsv names each instance gpu-1, gpu-2, ... in ID order, never by its ID, so the file needs no redaction.
# An interval is closed only for an instance EC2 itself reports terminated in the same read.
# Its end is EC2's own termination time from StateTransitionReason when it states one ("transition-reason"); otherwise
# it is the time of this read, which follows the termination, so an upper bound ("observed-after").
# Any other instance, including one that could not be read, is written as an open interval: no end time and end_source
# "open", which services/billing refuses to rate, so a still-running card is never billed as if it had stopped.
# spot-price-history.json is describe-spot-price-history over the closed instances' whole span, as the CLI prints it.
# Recorded, never judged: a failure here is logged and costs the session nothing but this record.
record_instance_time() {
  local tsv="$EXDIR/instances.tsv" n=0 i row type az life launch state reason end src first="" last="" types=""
  printf 'label\tinstance_type\tavailability_zone\tlifecycle\tlaunch_time\tend_time\tend_source\n' >"$tsv"
  for i in "$@"; do
    n=$((n + 1))
    row="$(aws ec2 describe-instances --region "$REGION" --instance-ids "$i" \
      --query 'Reservations[0].Instances[0].[InstanceType,Placement.AvailabilityZone,InstanceLifecycle,LaunchTime,State.Name,StateTransitionReason]' \
      --output text 2>&1)" || {
      log "instances.tsv: could not read gpu-$n, so it is recorded as an open interval"
      printf 'gpu-%s\t-\t-\t-\t-\t\topen\n' "$n" >>"$tsv"
      continue
    }
    IFS=$'\t' read -r type az life launch state reason <<<"$row"
    [[ "$life" == spot ]] || life=on-demand
    if [[ "$state" != terminated ]]; then
      log "instances.tsv: gpu-$n is ${state:-in no state EC2 reported}, not terminated, so its interval is left open"
      printf 'gpu-%s\t%s\t%s\t%s\t%s\t\topen\n' "$n" "$type" "$az" "$life" "$launch" >>"$tsv"
      continue
    fi
    if [[ "$reason" =~ \(([0-9]{4}-[0-9]{2}-[0-9]{2})\ ([0-9]{2}:[0-9]{2}:[0-9]{2})\ GMT\) ]]; then
      end="${BASH_REMATCH[1]}T${BASH_REMATCH[2]}+00:00"
      src=transition-reason
    else
      end="$(date -u +%Y-%m-%dT%H:%M:%S+00:00)"
      src=observed-after
    fi
    printf 'gpu-%s\t%s\t%s\t%s\t%s\t%s\t%s\n' "$n" "$type" "$az" "$life" "$launch" "$end" "$src" >>"$tsv"
    [[ "$life" == spot ]] || continue
    [[ -z "$first" || "$launch" < "$first" ]] && first="$launch"
    [[ -z "$last" || "$end" > "$last" ]] && last="$end"
    [[ " $types " == *" $type "* ]] || types="$types $type"
  done
  [[ -n "$first" ]] || return 0
  # shellcheck disable=SC2086  # one argument per instance type
  aws ec2 describe-spot-price-history --region "$REGION" --instance-types $types --product-descriptions "Linux/UNIX" \
    --start-time "$first" --end-time "$last" --output json >"$EXDIR/spot-price-history.json" 2>&1 ||
    log "spot-price-history.json: describe-spot-price-history failed ($(head -c 200 "$EXDIR/spot-price-history.json"))"
}

# Reached on every exit once the card or its deadline exists: from the normal path, and from the EXIT trap after
# an error or a signal. Errexit is off inside, because a cleanup that stops at its first failed command is the
# one that leaves the card billing.
gpu_down() {
  local -
  set +e
  [[ -n "$SCALED_UP$GPU_ARMED" ]] || return 0
  # A deadline with no purchase behind it is removed at once.
  # The reads below wait for instances to go, up to WAIT_GPU_GONE when the group cannot be read, and there are none to wait for.
  if [[ -z "$SCALED_UP" ]]; then
    if ttl_disarm 2>>"$EXDIR/session.log"; then
      rm -f "$GPU_TTL_FILE"
      GPU_ARMED=""
    else
      bad "the GPU deadline $(cat "$GPU_TTL_FILE" 2>/dev/null) could not be removed; delete it before the next session"
    fi
    return 0
  fi
  if [[ -n "$SCALED_UP" ]]; then
    # While the node still exists, because its list of images goes with it.
    mirror_nodes "$CLUSTER" "$MIRROR_DIR/nodes.jsonl"
    log "scaling $NODEGROUP to 0"
    # Retried: an update still in progress answers ResourceInUseException, and one refusal must not be the end.
    local i out accepted=""
    for i in 1 2 3 4 5 6; do
      if out="$(aws eks update-nodegroup-config --cluster-name "$CLUSTER" --nodegroup-name "$NODEGROUP" \
        --scaling-config "minSize=0,maxSize=$SERVE_CARDS,desiredSize=0" 2>&1)"; then
        accepted=1
        break
      fi
      printf 'scale-down attempt %s: %s\n' "$i" "$out" >>"$EXDIR/session.log"
      sleep 20
    done
    [[ -n "$accepted" ]] || bad "the scale-down of $NODEGROUP was refused six times; the GPU deadline and the cluster destroy still stand"
  fi
  # Followed by instance, not by a tag search: the ones this session recorded at join, together with whatever
  # the node group's Auto Scaling group holds now, which also covers a launch that never became a Ready node
  # and a Spot replacement. A terminated instance reads terminated or not at all; stopped is not terminated,
  # since a stopped instance keeps its volume. A group that cannot be read is not an empty one.
  local deadline=$((SECONDS + WAIT_GPU_GONE)) ids left="" st asg_names asg_ids unreadable
  while ((SECONDS < deadline)); do
    unreadable=""
    asg_ids=""
    if asg_names="$(aws eks describe-nodegroup --cluster-name "$CLUSTER" --nodegroup-name "$NODEGROUP" \
      --query 'nodegroup.resources.autoScalingGroups[].name' --output text 2>&1)"; then
      if [[ -n "${asg_names// /}" && "$asg_names" != None ]]; then
        # shellcheck disable=SC2086
        asg_ids="$(aws autoscaling describe-auto-scaling-groups --auto-scaling-group-names $asg_names \
          --query 'AutoScalingGroups[].Instances[].InstanceId' --output text 2>&1)" || {
          unreadable="the Auto Scaling group: $asg_ids"
          asg_ids=""
        }
      fi
    else
      unreadable="the node group: $asg_names"
    fi
    [[ "$asg_ids" == None ]] && asg_ids=""
    # Kept once seen: the group stops listing an instance as it goes, before it is terminated, and an ID
    # dropped at that point would leave the instance unchecked.
    [[ -n "$asg_ids" ]] && printf '%s\n' $asg_ids >>"$GPU_INSTANCES_FILE"
    ids="$(sort -u "$GPU_INSTANCES_FILE" 2>/dev/null | sed '/^$/d' | tr '\n' ' ')"
    left=""
    for i in $ids; do
      st="$(aws ec2 describe-instances --region "$REGION" --instance-ids "$i" \
        --query 'Reservations[].Instances[].State.Name' --output text 2>&1)"
      case "$st" in
        terminated | *InvalidInstanceID.NotFound*) ;;
        *) left="$left $i(${st//$'\n'/ })" ;;
      esac
    done
    [[ -z "$left" && -z "$asg_ids" && -z "$unreadable" ]] && break
    sleep 15
  done
  local desired
  desired="$(aws eks describe-nodegroup --cluster-name "$CLUSTER" --nodegroup-name "$NODEGROUP" \
    --query 'nodegroup.scalingConfig.desiredSize' --output text 2>&1)"
  printf 'desiredSize=%s instances=%s still-up=%s group-holds=%s unreadable=%s\n' "$desired" "${ids:-none}" "${left:-none}" "${asg_ids:-none}" "${unreadable:-none}" >"$EXDIR/gpu-down.txt"
  # shellcheck disable=SC2086  # one argument per instance ID
  [[ -n "$ids" ]] && record_instance_time $ids
  if [[ -n "$SCALED_UP" && ( "$desired" != 0 || -n "$left" || -n "$asg_ids" || -n "$unreadable" ) ]]; then
    bad "S6: $NODEGROUP at desiredSize=$desired, instances still up:${left:- none}, group holds:${asg_ids:- none}${unreadable:+, could not read $unreadable}; the GPU deadline stays armed"
    return 0
  fi
  [[ -n "$SCALED_UP" ]] && ok "S6 (GPU half): $NODEGROUP at desiredSize 0 and instance(s) ${ids:-none recorded} terminated"
  SCALED_UP=""
  # Removed only once the card is verifiably gone; a leftover schedule makes the next session refuse to arm.
  if ttl_disarm 2>>"$EXDIR/session.log"; then
    rm -f "$GPU_TTL_FILE"
    GPU_ARMED=""
  else
    bad "the GPU deadline $(cat "$GPU_TTL_FILE" 2>/dev/null) could not be removed; delete it before the next session"
  fi
}

# --- Training on two GPUs with NCCL (TRAIN=ddp) -------------------------------------------------------------
#
# train_run runs as a condition, which switches errexit off inside it, so every step's status is checked by hand.
# Nothing is bought until T1 to T5 hold, and those are what the cluster can show with no GPU node at all.
TRAIN_DIR="$EXDIR/train"
train_run() {
  local why ids
  mkdir -p "$TRAIN_DIR" "$EXDIR/ddp"
  why="$(train_sync_app "$CLUSTER" "$TRAIN_APP" "$WAIT_TRAIN_SYNC")" || { bad "T1: $why"; return 1; }
  ok "T1: $why"
  why="$(train_only_clusterqueue "$CLUSTER" "$TRAIN_QUEUE" "$WAIT_TRAIN_QUEUE")" || { bad "T2: $why"; return 1; }
  ok "T2: $why"
  if [[ "$TRAIN" == restart ]]; then
    restart_before_purchase || return 1
  fi

  if [[ "$TRAIN" == allreduce ]]; then
    AR_CONTEXT="$CLUSTER" AR_NS="$TRAIN_NS" AR_QUEUE="$TRAIN_QUEUE" AR_TORCH_IMAGE="$TRAIN_IMAGE"
    AR_NCCLTESTS_IMAGE="$NCCLTESTS_IMAGE" AR_GPU_CLASS="$TRAIN_GPU_CLASS" AR_OUT="$EXDIR/c" AR_BUDGET="$AR_JOB_BUDGET"
    AR_BENCH_FILE=experiments/multi-gpu-throughput/allreduce_bench.py AR_STEP_FILE=experiments/multi-gpu-throughput/ddp_step_bench.py
    AR_SCORER=experiments/multi-gpu-throughput/analyze.py
    mkdir -p "$AR_OUT/qualification"
    # The qualification job: one Pod of four GPUs in the nccl-tests image, submitted while no GPU node exists, so
    # T3 shows Kueue and the operator answering before anything is bought; once the node exists it records what Q
    # reads (docs/superpowers/specs/2026-10-27-four-gpu-nccl-design.md, "The session").
    ar_render_job train-qualify nccltests-1pod4gpu "$(ar_qualification_body)" \
      >"$TRAIN_DIR/qualification.json" || { bad "could not render the qualification job"; return 1; }
  else
    DDP_CONTEXT="$CLUSTER" DDP_NS="$TRAIN_NS" DDP_QUEUE="$TRAIN_QUEUE" DDP_IMAGE="$TRAIN_IMAGE"
    DDP_SCRIPT=/tmp/train.py DDP_OUT="$EXDIR/ddp" DDP_BUDGET="$TRAIN_ARM_BUDGET" DDP_GPU_CLASS="$TRAIN_GPU_CLASS"
    DDP_PRELUDE="$(ddp_prelude_for experiments/cpu-ddp/train.py "$DDP_SCRIPT" nccl)" || { bad "could not encode train.py"; return 1; }
    # The qualification job: two ranks of one GPU each, submitted while no GPU node exists (design, correction 2).
    # Each rank only asks whether CUDA answers, so a pass is about admission, placement and the image, not training.
    # A rank that finds CUDA stays up sixty seconds: the operator records Running only while it sees both ranks Ready,
    # and does not backfill it on completion, so a rank that exited at once could leave T7 refusing a healthy cluster
    # (codex review of c649f2b). A rank that finds none exits at once.
    ddp_render_job train-qualify "exec python -c 'import sys, time, torch; ok = torch.cuda.is_available(); ok and time.sleep(60); sys.exit(0 if ok else 3)'" \
      >"$TRAIN_DIR/qualification.json" || { bad "could not render the qualification job"; return 1; }
  fi
  why="$(kc apply -f "$TRAIN_DIR/qualification.json" 2>&1)" || { bad "T3: the qualification job was refused: $why"; return 1; }
  why="$(train_qualification_held "$CLUSTER" "$TRAIN_NS" train-qualify "$WAIT_QUAL_HELD" "$TRAIN_QUAL_PODS")" || { bad "T3: $why"; return 1; }
  ok "T3: $why"
  if [[ "$TRAIN" == restart && "$(restart_capacity)" == SPOT ]]; then
    why="$(train_spot_price_gate "$REGION" "$TRAIN_INSTANCE_TYPE" "$RESTART_MAX_SPOT_PRICE" "$TRAIN_AZ")" || { bad "T4: $why"; return 1; }
  else
    why="$(train_price_gate "$REGION" "$TRAIN_INSTANCE_TYPE" "$TRAIN_MAX_PRICE")" || { bad "T4: $why"; return 1; }
  fi
  ok "T4: $why"
  printf '%s\n' "$why" >"$TRAIN_DIR/price.txt"
  local vcpu
  vcpu="$(aws ec2 describe-instance-types --region "$REGION" --instance-types "$TRAIN_INSTANCE_TYPE" \
    --query 'InstanceTypes[0].VCpuInfo.DefaultVCpus' --output text 2>&1)"
  [[ "$vcpu" =~ ^[1-9][0-9]*$ ]] || { bad "T5: could not read $TRAIN_INSTANCE_TYPE's default vCPU: ${vcpu:0:200}"; return 1; }
  if [[ "$TRAIN" == restart && "$(restart_capacity)" == SPOT ]]; then
    why="$(train_spot_quota_gate "$REGION" $((vcpu * TRAIN_NODES)))" || { bad "T5: $why"; return 1; }
  else
    why="$(train_quota_gate "$REGION" $((vcpu * TRAIN_NODES)))" || { bad "T5: $why"; return 1; }
  fi
  ok "T5: $why"
  # Z1: the zones of the subnets the group was created with, read from AWS before anything bills.
  why="$(train_group_subnet_zones "$CLUSTER" "$REGION" "$TRAIN_GROUP" "$TRAIN_AZ")" || { bad "Z1: $why"; return 1; }
  ok "Z1: $why"
  # K1: every paid phase below runs under paid_phase, so the bound is shown to work, by killing a sleeper in a cgroup
  # this session made, before anything is bought.
  why="$(phase_supervisor_ready)" || { bad "K1: $why; no node is bought without it"; return 1; }
  ok "K1: $why"

  # The AWS deadline fires before the laptop watchdog, so the nodes are the first thing to go whichever clock wins,
  # and it must leave the GPU steps their whole budget.
  local left_min gpu_min
  left_min=$(((KILL_AT - $(date +%s)) / 60))
  gpu_min=$((left_min - 10))
  if ((gpu_min * 60 < TRAIN_GPU_BUDGET)); then
    bad "the watchdog fires in ${left_min} min, leaving the nodes ${gpu_min} min against the ${TRAIN_GPU_BUDGET}s their steps may take; raise TTL_MINUTES"
    return 1
  fi
  # Experiment C and realtrain register the GPU budget as the bound, so a fast setup must not leave the nodes a longer leash than the registration.
  gpu_min="$(train_gpu_deadline_minutes "$TRAIN" "${RESTART_STAGE:-}" "$TRAIN_GPU_BUDGET" "$gpu_min")"
  TTL_ROLE_ARN="${TTL_ROLE_ARN:-$(ttl_role_from_state)}"
  export TTL_ROLE_ARN
  # shellcheck source=hack/lib/gpu-ttl.sh
  . hack/lib/gpu-ttl.sh
  # The last read of the deploy branch before the deadline is armed and the cards are bought.
  deploy_recheck || return 1
  if ! ttl_arm "$CLUSTER" "$TRAIN_GROUP" "$gpu_min" 2>>"$EXDIR/session.log"; then
    bad "could not register the GPU deadline; no node is bought without one"
    return 1
  fi
  # Marked and recorded here, before the lease is asked: the schedule exists from this line on, whatever fails next.
  # The lease write used to stand between the two, and its failure left a schedule that the teardown did not remove
  # and that no file named as this session's, so a clean teardown counted it as something still charging.
  GPU_ARMED=1
  if ! printf '%s\n' "$TTL_SCHEDULE_NAME" >"$GPU_TTL_FILE"; then
    bad "could not record the GPU deadline's name; the watchdog could not remove it later"
    return 1
  fi
  # The cloud-side copy of the same deadline, which holds the group at zero until no instance is left; the schedule
  # above asks once.
  if ! lease_set_gpu "$LEASE_KEY" "$REGION" $(($(date +%s) + gpu_min * 60)) "$TRAIN_GROUP" 2>>"$EXDIR/session.log"; then
    bad "could not add the GPU deadline to the session lease; no node is bought without it"
    return 1
  fi
  ok "GPU deadline armed for ${gpu_min} min: $TTL_SCHEDULE_NAME"

  log "scaling $TRAIN_GROUP to $TRAIN_NODES -- the nodes start billing here"
  # Marked before the call, not after: a response lost after AWS accepted it would otherwise leave nothing to
  # scale back down. The record exists before it too, because the scale-down refuses without one.
  : >>"$GPU_INSTANCES_FILE"
  SCALED_UP=1
  # From here every call runs in a paid phase: a cgroup killed whole at its deadline, so no client, credential helper or
  # descendant of one can hold the session past it (docs/superpowers/specs/2026-11-05-paid-phase-supervisor-design.md).
  paid_phase scale-up $(($(phase_mono) + SESSION_CALL)) aws eks update-nodegroup-config --cluster-name "$CLUSTER" --nodegroup-name "$TRAIN_GROUP" \
    --scaling-config "minSize=0,maxSize=$TRAIN_NODES,desiredSize=$TRAIN_NODES" >>"$EXDIR/session.log" 2>&1 || {
    bad "could not scale $TRAIN_GROUP up"
    return 1
  }
  local qdl=$(($(phase_mono) + WAIT_GPU_NODE + WAIT_GPU_PLUGIN))
  ids="$(paid_phase t6 "$qdl" with_kubectl_by "$qdl" \
    train_qualify_nodes "$CLUSTER" "$TRAIN_GROUP" "$TRAIN_NODES" $((WAIT_GPU_NODE + WAIT_GPU_PLUGIN)) "$TRAIN_GPUS_PER_NODE")" || {
    bad "T6: $ids"
    return 1
  }
  awk '{print $2}' <<<"$ids" >>"$GPU_INSTANCES_FILE"
  ok "T6: $(paste -sd';' <<<"$ids")"
  paid_phase node-dump $(($(phase_mono) + SESSION_CALL)) kc get nodes -o json >"$TRAIN_DIR/nodes.json" 2>>"$EXDIR/session.log" || true
  # Z2: the zone each qualified node runs in, which every rank's figure inherits; with TRAIN_AZ, all of them in it.
  local zones
  local zdl=$(($(phase_mono) + SESSION_CALL))
  zones="$(paid_phase z2 "$zdl" with_kubectl_by "$zdl" train_node_zones "$CLUSTER" "$TRAIN_GROUP" "$TRAIN_AZ")" || { bad "Z2: $zones"; return 1; }
  printf '%s\n' "$zones" >"$TRAIN_DIR/node-zones.txt"
  ok "Z2: $(paste -sd';' <<<"$zones")"
  local rdl=$(($(phase_mono) + WAIT_QUAL_RUN))
  why="$(paid_phase t7 "$rdl" with_kubectl_by "$rdl" \
    train_qualification_released "$CLUSTER" "$TRAIN_NS" train-qualify "$WAIT_QUAL_RUN")" || { bad "T7: $why"; return 1; }
  ok "T7: $why"
  paid_phase qualification-final $(($(phase_mono) + SESSION_CALL)) kc -n "$TRAIN_NS" get mltrainingjob train-qualify -o json \
    >"$TRAIN_DIR/qualification-final.json" 2>>"$EXDIR/session.log" || true
  if [[ "$TRAIN" == allreduce ]]; then
    train_run_allreduce "$ids" "$zones"
    return
  fi
  if [[ "$TRAIN" == restart ]]; then
    train_run_restart "$ids" "$zones"
    return
  fi

  # The arms, as experiments/multi-pod-ddp/ registers them, with the provenance the analyzer reads its bar from.
  {
    echo "commit=$(git rev-parse HEAD)"
    echo "dirty_files=$(git status --porcelain | wc -l)"
    echo "kubectl=$(kubectl version --client -o json | python3 -c 'import json,sys;print(json.load(sys.stdin)["clientVersion"]["gitVersion"])')"
    echo "kueue=$(sed -n 's/^version=//p' config/kueue-controller/RELEASE)"
    echo "train_py_sha256=$train_sha"
    echo "approved_train_py_sha256=$APPROVED_TRAIN_SHA256"
    echo "workload_image=$TRAIN_IMAGE"
    echo "nodes=$(paste -sd' ' <<<"$ids")"
    echo "train_az=${TRAIN_AZ:-unpinned}"
    echo "node_zones=$(paste -sd' ' <<<"$zones")"
    echo "profile=nccl"
    echo "arms=$TRAIN_ARMS"
  } >"$EXDIR/ddp/provenance.txt"
  local arm
  for arm in $TRAIN_ARMS; do
    ddp_run_arm "$arm" || bad "arm $arm could not be run: $(cat "$EXDIR/ddp/$arm/VOID" 2>/dev/null)"
  done
  if python3 experiments/multi-pod-ddp/analyze.py --profile nccl --script-sha256 "$APPROVED_TRAIN_SHA256" "$EXDIR/ddp" \
    >"$EXDIR/ddp/verdict.txt" 2>&1; then
    ok "T8: every arm PASS under the nccl profile ($EXDIR/ddp/verdict.txt)"
  else
    bad "T8: not every arm passed under the nccl profile: $(grep -E '^(PASS|FAIL|VOID)' "$EXDIR/ddp/verdict.txt" | paste -sd';')"
  fi
}

# Reached on every exit once the nodes or their deadline exist, from the normal path and from the EXIT trap.
# Errexit is off inside, because a cleanup that stops at its first failed command is the one that leaves nodes billing.
# train_run_allreduce IDS ZONES: experiment C on the qualified node, from Q through the scorer.
#
# Q is read from the qualification job's own log; T7b pulls the torch image and shows torch sees four devices; then
# the smoke jobs and the registered jobs (hack/lib/allreduce-arms.sh), and the scorer over all of it.
train_run_allreduce() {
  local ids="$1" zones="$2" node why
  node="$(awk 'NR == 1 {print $1}' <<<"$ids")"
  if ! kc -n "$TRAIN_NS" logs -l batch.kubernetes.io/job-name=train-qualify --tail=-1 \
    >"$AR_OUT/qualification/qualification.log" 2>>"$EXDIR/session.log"; then
    bad "Q: the qualification job's log could not be read"
    return 1
  fi
  cp "$TRAIN_DIR/qualification-final.json" "$AR_OUT/qualification/" 2>>"$EXDIR/session.log"
  why="$(python3 - "$AR_OUT/qualification" <<'PY'
import sys
sys.path.insert(0, "experiments/multi-gpu-throughput")
import analyze
from pathlib import Path
faults = analyze.judge_qualification(Path(sys.argv[1]))
print("; ".join(faults) or "four distinct UUIDs, one driver, a 4 x 4 topology and 1 GiB of /dev/shm")
sys.exit(1 if faults else 0)
PY
)" || { bad "Q: $why"; return 1; }
  ok "Q: $why"
  # The warm job pulls the torch image, so it is given the warm wait rather than a measured job's budget.
  AR_BUDGET="$WAIT_WARM" ar_run_job c-warm allreduce-1pod4gpu "$AR_OUT/warm" "$(ar_warm_body)"
  if [[ "$(python3 -c 'import json,sys; print((json.load(open(sys.argv[1])).get("status") or {}).get("phase"))' "$AR_OUT/warm/final-mltj.json" 2>&1)" != Succeeded ]]; then
    bad "T7b: the warm job did not succeed ($(grep -h AR_WARM "$AR_OUT"/warm/log-*.txt 2>&1 | head -1))"
    return 1
  fi
  ok "T7b: $(grep -h AR_WARM "$AR_OUT"/warm/log-*.txt | head -1)"
  {
    echo "commit=$(git rev-parse HEAD)"
    echo "dirty_files=$(git status --porcelain | wc -l)"
    echo "kueue=$(sed -n 's/^version=//p' config/kueue-controller/RELEASE)"
    echo "approved_bench_sha256=$APPROVED_BENCH_SHA256"
    echo "approved_step_sha256=$APPROVED_STEP_SHA256"
    echo "torch_image=$TRAIN_IMAGE"
    echo "nccltests_image=$NCCLTESTS_IMAGE"
    echo "node=$node"
    echo "nodes=$(paste -sd' ' <<<"$ids")"
    echo "train_az=${TRAIN_AZ:-unpinned}"
    echo "node_zones=$(paste -sd' ' <<<"$zones")"
    echo "order_seed=$AR_ORDER_SEED"
    echo "job_budget_seconds=$AR_BUDGET"
    echo "nodegroup_release=$(aws eks describe-nodegroup --cluster-name "$CLUSTER" --nodegroup-name "$TRAIN_GROUP" \
      --query 'nodegroup.releaseVersion' --output text 2>&1 | head -1)"
  } >"$AR_OUT/provenance.txt"
  AR_SCORER_ARGS="--bench-sha256 $APPROVED_BENCH_SHA256 --step-sha256 $APPROVED_STEP_SHA256 --node $node"
  if ar_run_all; then
    ok "the smoke jobs passed and every registered job ran"
  else
    bad "the arms stopped: $(cat "$AR_OUT/STOPPED" 2>&1)"
  fi
  if python3 "$AR_SCORER" "$AR_OUT" --bench-sha256 "$APPROVED_BENCH_SHA256" --step-sha256 "$APPROVED_STEP_SHA256" \
    >"$AR_OUT/verdict.txt" 2>&1; then
    ok "T8: every registered job valid ($AR_OUT/verdict.txt)"
  else
    bad "T8: not every job was valid: $(grep -cE '^INVALID' "$AR_OUT/verdict.txt") invalid line(s), see $AR_OUT/verdict.txt"
  fi
}

# restart_before_purchase: what TRAIN=restart needs from the cluster before any GPU node exists (R1 to R4).
#
# The volume, the operator and the fault path are all checkable with no GPU, so a cluster that cannot run the
# registered cases is found while it costs a control plane, not three cards.
# Every failure is a bad(), because train_run runs as a condition, where a helper's non-zero status alone ends nothing.
restart_before_purchase() {
  local why fs
  RESTART_CONTEXT="$CLUSTER" RESTART_REGION="$REGION" RESTART_CLUSTER="$CLUSTER" RESTART_GROUP="$TRAIN_GROUP"
  RESTART_NS="$TRAIN_NS" RESTART_QUEUE="$TRAIN_QUEUE" RESTART_OUT="$EXDIR/restart" RESTART_SYS=gpu-platform-control-plane-system
  RESTART_INSTANCES_FILE="$GPU_INSTANCES_FILE"
  mkdir -p "$RESTART_OUT"
  fs="$(terraform -chdir="$CLUSTER_DIR" output -raw efs_file_system_id 2>>"$EXDIR/session.log")"
  RESTART_FS_ID="$fs"
  # The reaper also matches the file system by its Name tag; the recorded id is the one it cannot mistake.
  [[ -z "$fs" ]] || lease_update "$LEASE_KEY" "$REGION" efs_id "$fs" 2>>"$EXDIR/session.log" ||
    log "warning: could not record the EFS id in the session lease; the reaper falls back to its Name tag"
  why="$(restart_render_volume "$fs" "$TRAIN_NS" 2>&1 >"$RESTART_OUT/volume.yaml")" || { bad "R1: $why"; return 1; }
  why="$(kc apply -f "$RESTART_OUT/volume.yaml" 2>&1)" || { bad "R1: the volume was refused: ${why:0:300}"; return 1; }
  why="$(kc -n "$TRAIN_NS" wait --for=jsonpath='{.status.phase}'=Bound "pvc/$RESTART_CLAIM" --timeout=120s 2>&1)" ||
    { bad "R1: the claim did not bind: ${why:0:300}"; return 1; }
  ok "R1: $RESTART_CLAIM is Bound to $fs"
  why="$(restart_operator_gate)" || { bad "R2: $why"; return 1; }
  ok "R2: $why"
  why="$(restart_reader)" || { bad "R3: $why"; return 1; }
  ok "R3: $why"
  why="$(restart_seed_corpus)" || { bad "R3 corpus: $why"; return 1; }
  ok "R3 corpus: $why"
  why="$(restart_enable_fault_path)" || { bad "R4: $why"; return 1; }
  ok "R4: $why"
  # R2 again: until R4 turned automated sync off, a promotion could sync a different operator after R2 read it, and R4
  # would roll that one out with the fault flags (gpt-6-astra's defect review of #505).
  why="$(restart_operator_gate)" || { bad "R2 after R4: $why"; return 1; }
  ok "R2 after R4: $why"
}

# train_run_restart IDS ZONES: the registered cases on the qualified nodes, scored as they end and at the end.
train_run_restart() {
  local ids="$1" zones="$2" warmed="$EXDIR/restart/warmed.txt" out
  : >"$warmed"
  {
    echo "commit=$(git rev-parse HEAD)"
    echo "dirty_files=$(git status --porcelain | wc -l)"
    echo "train_py_sha256=$(sha256sum "$RESTART_TRAIN_PY" | cut -d' ' -f1)"
    echo "approved_train_py_sha256=$APPROVED_TRAIN_SHA256"
    echo "workload_image=$RESTART_IMAGE"
    echo "steps=$RESTART_STEPS"
    echo "step_sleep=$RESTART_STEP_SLEEP"
    echo "ballast_mb=$RESTART_BALLAST_MB"
    echo "collective_timeout=$RESTART_COLLECTIVE_TIMEOUT"
    echo "rendezvous_timeout=$RESTART_RENDEZVOUS_TIMEOUT"
    echo "case_budget=$RESTART_CASE_BUDGET"
    echo "stage=$RESTART_STAGE"
    echo "group_size=$RESTART_GROUP_SIZE"
    echo "workload_env=$RESTART_WORKLOAD_ENV"
    echo "fault_window=$RESTART_FAULT_MIN_STEP-$RESTART_FAULT_MAX_STEP"
    echo "gpu_budget_s=$TRAIN_GPU_BUDGET"
    echo "efs=$RESTART_FS_ID"
    echo "train_az=$TRAIN_AZ"
    echo "nodes=$(paste -sd' ' <<<"$ids")"
    echo "node_zones=$(paste -sd' ' <<<"$zones")"
    echo "cases=$(restart_cases | paste -sd' ')"
  } >"$RESTART_OUT/provenance.txt"
  # The three first nodes are warmed in parallel under one RESTART_WARM_BUDGET, the share restart_gpu_budget gives them.
  # Under restart_by as a whole, as between cases, so its creates and deletes are refused past the share as well.
  local wdl=$(($(phase_mono) + RESTART_WARM_BUDGET))
  out="$(paid_phase r5 "$wdl" restart_by "$wdl" restart_prepare_nodes "$warmed" "$wdl")" || { bad "R5: $out"; return 1; }
  ok "R5: $out"
  out="$(paid_phase r6 $(($(phase_mono) + RESTART_SIGNAL_BUDGET)) restart_fault_path_ready "$RESTART_SIGNAL_BUDGET")" || { bad "R6: $out"; return 1; }
  ok "R6: $out"
  restart_run "$warmed" 2>&1 | tee -a "$RESTART_OUT/run.log" "$EXDIR/session.log"
  if paid_phase r7 $(($(phase_mono) + SESSION_SCORE_CALL)) python3 experiments/distributed-restart/score_eks.py "$RESTART_OUT" \
    >"$RESTART_OUT/verdict.txt" 2>&1; then
    ok "R7: every registered case ACCEPTED ($RESTART_OUT/verdict.txt)"
  else
    bad "R7: not every registered case was accepted: $(grep -cE '^(FAILED|VOID|NOTRUN|REFUSED)' "$RESTART_OUT/verdict.txt") line(s), see $RESTART_OUT/verdict.txt"
  fi
}

train_down() {
  local - why p
  set +e
  # A phase an exit or a signal left running is ended first, with everything it started.
  phase_kill_all >>"$EXDIR/session.log" 2>&1
  for p in "${DDP_COLLECTORS[@]}" "${AR_COLLECTORS[@]}"; do kill "$p" 2>>"$EXDIR/session.log"; done
  DDP_COLLECTORS=()
  AR_COLLECTORS=()
  [[ -n "$SCALED_UP$GPU_ARMED" ]] || return 0
  # Whether anything was bought, kept because a scale-down that succeeds clears the mark it is read from.
  local ids bought="$SCALED_UP"
  if [[ -n "$SCALED_UP" ]]; then
    # While the nodes still exist, because their lists of images go with them.
    mirror_nodes "$CLUSTER" "$MIRROR_DIR/nodes.jsonl"
    log "scaling $TRAIN_GROUP to 0"
    if why="$(paid_phase scale-down $(($(phase_mono) + WAIT_GPU_GONE + SESSION_SCALE_DOWN_EXTRA)) \
      train_scale_down "$CLUSTER" "$REGION" "$TRAIN_GROUP" "$GPU_INSTANCES_FILE" "$WAIT_GPU_GONE")"; then
      ok "S6 (GPU half): $why"
      SCALED_UP=""
    else
      bad "S6: $why; the GPU deadline stays armed"
    fi
  fi
  # A GPU case that could not copy a stopped study's rows out kept its collector, and the cluster's destroy would take
  # the only copy of those requests with it, so they are tried once more here, after the cards are released.
  # The export ends its own calls within 120 s, and the outer timeout and `|| true` keep it from holding up the destroy.
  # A run that armed its deadline and bought nothing started no collector, so there is nothing to ask the cluster for.
  if [[ "${STUDY:-}" == gpucase && -n "$bought" ]]; then
    timeout -k 5 150 env CONTEXT="$CLUSTER" EXDIR="$EXDIR" EXPORT_LEFT_S=120 bash hack/eks-serve/gpu-case/export-left.sh \
      >>"$EXDIR/session.log" 2>&1 || true
  fi
  # Training and study runs end here rather than in gpu_down, so billing's instance record is written here too.
  # It runs after a failed scale-down as well, where an instance still up is recorded as an open interval.
  ids="$(sort -u "$GPU_INSTANCES_FILE" 2>/dev/null | sed '/^$/d' | tr '\n' ' ')"
  # shellcheck disable=SC2086  # one argument per instance ID
  [[ -n "$ids" ]] && record_instance_time $ids
  [[ -z "$SCALED_UP" ]] || return 0
  # Removed only once the nodes are verifiably gone; a leftover schedule makes the next session refuse to arm.
  if paid_phase ttl-disarm $(($(phase_mono) + SESSION_CALL)) ttl_disarm 2>>"$EXDIR/session.log"; then
    rm -f "$GPU_TTL_FILE"
    GPU_ARMED=""
  else
    bad "the GPU deadline $(cat "$GPU_TTL_FILE" 2>/dev/null) could not be removed; delete it before the next session"
  fi
}

if [[ -n "$TRAIN" ]]; then
  # From here an error or a signal ends the run through train_down, as SERVE's does through gpu_down.
  trap 'train_down' EXIT
  trap 'exit 130' INT
  trap 'exit 143' TERM
  trap 'exit 129' HUP
  if ((failures > 0)); then
    # The GitOps baseline is the ground the training claim stands on; a failure there buys no node.
    bad "the GitOps baseline failed ($failures check(s)), so no GPU is bought and nothing is trained"
  else
    train_run || true
  fi
  train_down
fi

# --- The prefix-aware routing study on two GPUs (STUDY=prefixroute) -------------------------------------------
#
# prefix_run runs as a condition, which switches errexit off inside it, so every gate's status is checked by hand.
# It buys the two nodes with the training session's gates and releases them through train_down, whose group is gpu.
prefix_run() {
  local why vcpu left_min gpu_min ids
  # P0: Argo CD runs the gated commit, waited for here, before the watchdog's remaining minutes are read below.
  deploy_cluster_wait "$DEPLOY_SYNC_WAIT" || return 1
  # The GPU case is bought on Spot only, so its price gate reads the Spot price in every zone instead of On-Demand.
  if [[ "$STUDY" == gpucase ]]; then
    why="$(train_spot_price_gate "$REGION" "$TRAIN_INSTANCE_TYPE" "$GPUCASE_MAX_SPOT")" || { bad "P1: $why"; return 1; }
  else
    why="$(train_price_gate "$REGION" "$TRAIN_INSTANCE_TYPE" "$PREFIX_MAX_PRICE")" || { bad "P1: $why"; return 1; }
  fi
  ok "P1: $why"
  mkdir -p "$EXDIR/prefix-route-study"
  printf '%s\n' "$why" >"$EXDIR/prefix-route-study/price.txt"
  vcpu="$(aws ec2 describe-instance-types --region "$REGION" --instance-types "$TRAIN_INSTANCE_TYPE" \
    --query 'InstanceTypes[0].VCpuInfo.DefaultVCpus' --output text 2>&1)"
  [[ "$vcpu" =~ ^[1-9][0-9]*$ ]] || { bad "P2: could not read $TRAIN_INSTANCE_TYPE's default vCPU: ${vcpu:0:200}"; return 1; }
  if [[ "$STUDY" == gpucase ]]; then
    why="$(train_spot_quota_gate "$REGION" $((vcpu * PREFIX_NODES)))" || { bad "P2: $why"; return 1; }
  else
    why="$(train_quota_gate "$REGION" $((vcpu * PREFIX_NODES)))" || { bad "P2: $why"; return 1; }
  fi
  ok "P2: $why"
  # P4: the collector runs on a CPU node and was the first thing run 1 of 2026-10-28 could not start, after two GPUs had
  # been bought; whether a CPU node has room for it is known before any GPU is, so it is asked here.
  # shellcheck source=hack/eks-serve/prefix-route-study/collector.env
  . hack/eks-serve/prefix-route-study/collector.env
  why="$( (kc get nodes -o json && echo '---' && kc get pods -A -o json) 2>&1 | python3 -c '
import json, sys
text = sys.stdin.read()
if "\n---\n" not in text:
    sys.exit("could not read the nodes and Pods: " + text[:300])
nodes, pods = (json.loads(part) for part in text.split("\n---\n", 1))
def milli(q):
    q = str(q)
    return int(q[:-1]) if q.endswith("m") else int(float(q) * 1000)
used = {}
for p in pods["items"]:
    if p["status"].get("phase") in ("Succeeded", "Failed") or not p["spec"].get("nodeName"):
        continue
    req = sum(milli(c.get("resources", {}).get("requests", {}).get("cpu", "0")) for c in p["spec"]["containers"])
    init = max([milli(c.get("resources", {}).get("requests", {}).get("cpu", "0")) for c in p["spec"].get("initContainers", [])] or [0])
    used[p["spec"]["nodeName"]] = used.get(p["spec"]["nodeName"], 0) + max(req, init)
need = int(sys.argv[1])
free = {}
for n in nodes["items"]:
    # The collector tolerates nothing, so a node it cannot schedule onto offers it no CPU, the GPU nodes included.
    ready = any(c.get("type") == "Ready" and c.get("status") == "True" for c in n["status"].get("conditions") or [])
    blocked = any(t.get("effect") in ("NoSchedule", "NoExecute") for t in n["spec"].get("taints") or [])
    if n["spec"].get("unschedulable") or not ready or blocked:
        continue
    name = n["metadata"]["name"]
    free[name] = milli(n["status"]["allocatable"]["cpu"]) - used.get(name, 0)
report = ", ".join(f"{k} {v}m unrequested" for k, v in sorted(free.items())) or "no CPU node"
if not any(v >= need for v in free.values()):
    sys.exit(f"the collector requests {need}m and no CPU node has it: {report}")
print(f"the collector requests {need}m: {report}")
' "$COLLECTOR_CPU_M" 2>&1)" || { bad "P4: $why"; return 1; }
  ok "P4: $why"
  printf '%s\n' "$why" >"$EXDIR/prefix-route-study/cpu-capacity.txt"
  # The AWS deadline fires before the laptop watchdog, so the nodes are the first thing to go whichever clock wins,
  # and it must leave the study its whole budget.
  left_min=$(((KILL_AT - $(date +%s)) / 60))
  gpu_min=$((left_min - 10))
  if ((gpu_min * 60 < PREFIX_GPU_BUDGET)); then
    bad "the watchdog fires in ${left_min} min, leaving the nodes ${gpu_min} min against the ${PREFIX_GPU_BUDGET}s the study may take; raise TTL_MINUTES"
    return 1
  fi
  # The GPU case has a cost cap, so its cards stop at their budget plus five minutes rather than at the watchdog.
  # The minutes are the ones the cost check before purchase priced, so the bound it refused against is the one armed.
  if [[ "$STUDY" == gpucase ]]; then
    gpu_min="$GPUCASE_GPU_MIN"
  fi
  TTL_ROLE_ARN="${TTL_ROLE_ARN:-$(ttl_role_from_state)}"
  export TTL_ROLE_ARN
  # shellcheck source=hack/lib/gpu-ttl.sh
  . hack/lib/gpu-ttl.sh
  # The last read of the deploy branch before the deadline is armed and the cards are bought.
  deploy_recheck || return 1
  if ! ttl_arm "$CLUSTER" "$TRAIN_GROUP" "$gpu_min" 2>>"$EXDIR/session.log"; then
    bad "could not register the GPU deadline; no node is bought without one"
    return 1
  fi
  # Marked and recorded here, before the lease is asked: the schedule exists from this line on, whatever fails next.
  # The lease write used to stand between the two, and its failure left a schedule that the teardown did not remove
  # and that no file named as this session's, so a clean teardown counted it as something still charging.
  GPU_ARMED=1
  if ! printf '%s\n' "$TTL_SCHEDULE_NAME" >"$GPU_TTL_FILE"; then
    bad "could not record the GPU deadline's name; the watchdog could not remove it later"
    return 1
  fi
  # The cloud-side copy of the same deadline, which holds the group at zero until no instance is left; the schedule
  # above asks once.
  if ! lease_set_gpu "$LEASE_KEY" "$REGION" $(($(date +%s) + gpu_min * 60)) "$TRAIN_GROUP" 2>>"$EXDIR/session.log"; then
    bad "could not add the GPU deadline to the session lease; no node is bought without it"
    return 1
  fi
  GPU_DEADLINE=$(($(date +%s) + gpu_min * 60))
  ok "GPU deadline armed for ${gpu_min} min: $TTL_SCHEDULE_NAME"
  log "scaling $TRAIN_GROUP to $PREFIX_NODES -- the nodes start billing here"
  : >>"$GPU_INSTANCES_FILE"
  SCALED_UP=1
  aws eks update-nodegroup-config --cluster-name "$CLUSTER" --nodegroup-name "$TRAIN_GROUP" \
    --scaling-config "minSize=0,maxSize=$PREFIX_NODES,desiredSize=$PREFIX_NODES" >>"$EXDIR/session.log" 2>&1 || {
    bad "could not scale $TRAIN_GROUP up"
    return 1
  }
  # One card per node, on either type the case allows; the gate requires the count, so a node advertising none is refused rather than qualified.
  ids="$(train_qualify_nodes "$CLUSTER" "$TRAIN_GROUP" "$PREFIX_NODES" $((WAIT_GPU_NODE + WAIT_GPU_PLUGIN)) 1)" || {
    bad "P3: $ids"
    return 1
  }
  awk '{print $2}' <<<"$ids" >>"$GPU_INSTANCES_FILE"
  ok "P3: $(paste -sd';' <<<"$ids")"
  log "study: $STUDY, until $(date -u -d "@$GPU_DEADLINE" +%H:%M:%SZ) less a 10 min margin"
  # The GPU case buys exactly what the prefix study buys and differs only in what runs on the two nodes.
  if [[ "$STUDY" == gpucase ]]; then
    # The case ends a scale-down before GPU_DEADLINE, so train_down releases the cards before the watchdog removes them.
    # PREFIX_GPU_BUDGET counted WAIT_GPU_GONE and the scale-down's requests once, and this is where they are kept.
    GPUCASE_DEADLINE=$((GPU_DEADLINE - WAIT_GPU_GONE - SESSION_SCALE_DOWN_EXTRA))
    if CONTEXT="$CLUSTER" EXDIR="$EXDIR" STUDY_DEADLINE="$GPUCASE_DEADLINE" TEARDOWN_RESERVE="$GPUCASE_RESERVE" \
      bash hack/eks-serve/gpu-case/run.sh >>"$EXDIR/session.log" 2>&1; then
      ok "gpu case: $(head -1 "$EXDIR/gpu-case/verdict.txt" 2>/dev/null || echo 'no verdict file')"
    else
      bad "gpu case stopped: $(cat "$EXDIR/gpu-case/STOPPED" 2>/dev/null || echo 'no reason recorded'); what was written is kept"
    fi
    # A reclaimed Spot card is reported as such, whatever the case's own verdict said, and is never replaced on-demand.
    local reclaimed
    # The file contains one instance ID per line, so intentional splitting passes each ID separately.
    # shellcheck disable=SC2046
    reclaimed="$(aws ec2 describe-instances --region "$REGION" --instance-ids $(sort -u "$GPU_INSTANCES_FILE") \
      --query 'Reservations[].Instances[?StateReason.Code==`Server.SpotInstanceTermination`].InstanceId' --output text 2>&1)"
    printf '%s\n' "$reclaimed" >"$EXDIR/gpu-case/spot-interruptions.txt"
    if [[ -n "${reclaimed//[[:space:]]/}" ]]; then
      bad "gpu case: Spot reclaimed $reclaimed during the run; the case is not complete and was not retried"
    fi
    return 0
  fi
  if CONTEXT="$CLUSTER" EXDIR="$EXDIR" STUDY_DEADLINE="$GPU_DEADLINE" TEARDOWN_RESERVE=600 \
    hack/eks-serve/prefix-route-study/run.sh >>"$EXDIR/session.log" 2>&1; then
    ok "study: all twelve cells ran; $(head -1 "$EXDIR/prefix-route-study/verdict.txt" 2>/dev/null || echo 'no verdict file')"
  else
    bad "study stopped: $(cat "$EXDIR/prefix-route-study/STOPPED" 2>/dev/null || echo 'no reason recorded'); the cells written are kept"
  fi
}

if [[ "$STUDY" == prefixroute || "$STUDY" == gpucase ]]; then
  # train_down iterates the training collectors, which this mode never starts.
  DDP_COLLECTORS=()
  trap 'train_down' EXIT
  trap 'exit 130' INT
  trap 'exit 143' TERM
  trap 'exit 129' HUP
  if ((failures > 0)); then
    bad "the GitOps baseline failed ($failures check(s)), so no GPU is bought and nothing is measured"
  else
    prefix_run || true
  fi
  train_down
fi

# --- STUDY=sched: the scheduling policy study on two GPU nodes (hack/lib/sched-session.sh) ---------------------
if [[ "$STUDY" == sched ]]; then
  # train_down iterates the training collectors, which this mode never starts.
  DDP_COLLECTORS=()
  AR_COLLECTORS=()
  trap 'train_down' EXIT
  trap 'exit 130' INT
  trap 'exit 143' TERM
  trap 'exit 129' HUP
  if ((failures > 0)); then
    bad "the GitOps baseline failed ($failures check(s)), so no GPU is bought and nothing is measured"
  else
    sched_run || true
  fi
  train_down
fi

# --- STUDY=late: when a second engine comes too late for a burst, on two GPU nodes (hack/lib/late-session.sh) ---
if [[ "$STUDY" == late ]]; then
  # train_down iterates the training collectors, which this mode never starts.
  DDP_COLLECTORS=()
  AR_COLLECTORS=()
  trap 'train_down' EXIT
  trap 'exit 130' INT
  trap 'exit 143' TERM
  trap 'exit 129' HUP
  if ((failures > 0)); then
    bad "the GitOps baseline failed ($failures check(s)), so no GPU is bought and nothing is measured"
  elif ! deploy_cluster_wait "$DEPLOY_SYNC_WAIT"; then
    # It says itself what the cluster runs, which must be the build with the study's two fixes.
    :
  elif ! serve_step serve-sync || ! serve_step serve-rehearse; then
    # The baseline never syncs gpu-platform-serving, whose namespace and quota this study works on.
    bad "the serving bundle failed what this cluster can show without a GPU, so no GPU is bought"
  else
    late_run || true
  fi
  train_down
fi

# --- STUDY=wronganswers: what clients receive from a rollout that serves the wrong model (hack/lib/wrong-session.sh) ---
if [[ "$STUDY" == wronganswers ]]; then
  # train_down iterates the training collectors, which this mode never starts.
  DDP_COLLECTORS=()
  AR_COLLECTORS=()
  trap 'train_down' EXIT
  trap 'exit 130' INT
  trap 'exit 143' TERM
  trap 'exit 129' HUP
  if ((failures > 0)); then
    bad "the GitOps baseline failed ($failures check(s)), so no GPU is bought and nothing is measured"
  elif ! deploy_cluster_wait "$DEPLOY_SYNC_WAIT"; then
    # It says itself what the cluster runs, which must be a gateway with the served-revision route.
    :
  elif ! serve_step serve-sync || ! serve_step serve-rehearse; then
    # The baseline never syncs gpu-platform-serving, whose namespace and quota this study works on.
    bad "the serving bundle failed what this cluster can show without a GPU, so no GPU is bought"
  else
    wrong_run || true
  fi
  train_down
fi

# --- INTEGRATION=yes: hack/eks-integration/run.sh on the hold-cap study's card, after its cells -------------------
#
# The images are built and pushed before the card is bought, so no paid minute waits on Gradle; a failure there drops
# the phases and leaves the study as it was.
# The phases write only under $EXDIR/integration and act only on objects they label, apart from scaling the GitOps
# engine to zero once the study has finished with it; the study's directory is never opened.
INTEGRATION_READY=""
INTEGRATION_DIR="$EXDIR/integration"
# shellcheck source=hack/eks-integration/release-study.sh
. hack/eks-integration/release-study.sh || die "could not source hack/eks-integration/release-study.sh"
# A failure here is logged, not counted, because a counted failure would stop the registered study from buying its card.
integration_prepare() {
  local registry
  mkdir -p "$INTEGRATION_DIR"
  registry="$LAB_ACCOUNT.dkr.ecr.$REGION.amazonaws.com"
  # The password goes from the CLI to docker on a pipe and is written nowhere in the record.
  aws ecr get-login-password --region "$REGION" 2>>"$INTEGRATION_DIR/login.log" |
    docker login --username AWS --password-stdin "$registry" >>"$INTEGRATION_DIR/login.log" 2>&1 ||
    { log "integration: docker could not log in to the registry; the phases are dropped"; return 1; }
  log "integration: building and pushing the phases' images"
  if TARGET=eks IMAGE_PREFIX="$registry/gpu-platform-e2e" bash hack/eks-integration/images.sh "$INTEGRATION_DIR/images.env" \
    >"$INTEGRATION_DIR/images.log" 2>&1; then
    INTEGRATION_READY=1
    ok "integration: images pushed for $(git rev-parse --short HEAD)"
  else
    log "integration: the images were not built or pushed ($(tail -1 "$INTEGRATION_DIR/images.log")); the phases are dropped"
    return 1
  fi
}
integration_prepare_gate() {
  if ((failures == 0)) && [[ "$INTEGRATION" == yes ]]; then
    # A study session keeps its cells when the phases cannot be prepared, but an integration-only session would buy a card for nothing.
    if ! integration_prepare && [[ "$INTEGRATION_ONLY" == yes ]]; then
      bad "integration: the phases could not be prepared, and INTEGRATION_ONLY=yes has nothing else to run"
    fi
  fi
}
integration_run() {
  local mode allow rc=0 run_id after_budget after_rc last_line run_deadline run_budget
  local keep_env=()
  # The VPC CNI in strict mode denies every Pod no policy selects, so the phases bring their own allow-all policies.
  mode="$(kubectl --context "$CLUSTER" -n kube-system get daemonset aws-node \
    -o jsonpath='{.spec.template.spec.containers[?(@.name=="aws-node")].env[?(@.name=="NETWORK_POLICY_ENFORCING_MODE")].value}' \
    2>>"$INTEGRATION_DIR/clear.log")" || mode=unread
  allow=yes
  [[ "$mode" == standard ]] && allow=no
  run_deadline=$GPU_DEADLINE
  run_budget=$INTEGRATION_BUDGET
  # The after-command needs its reservation intact even when the phases consume their full timeout.
  if [[ -n "$INTEGRATION_AFTER" ]]; then
    run_deadline=$((GPU_DEADLINE - INTEGRATION_AFTER_BUDGET))
    run_budget=$((INTEGRATION_BUDGET - INTEGRATION_AFTER_BUDGET))
  fi
  log "integration: phases until $(date -u -d "@$run_deadline" +%H:%M:%SZ) less a 10 min margin (VPC CNI mode '${mode:-unset}')"
  # Only phases that passed the kind rehearsal are run on the paid card; gitops and canary are added once theirs pass.
  [[ -n "$INTEGRATION_AFTER" ]] && keep_env=(KEEP=1)
  env -u KEEP -u N -u C -u MAX_TOKENS -u HA_RATE -u GITOPS_DRILL -u CLIENT_CPU -u CLIENT_CPU_LIMIT -u CLIENT_WAIT_S \
    "${keep_env[@]}" PHASES="$INTEGRATION_PHASES" TARGET=eks CONTEXT="$CLUSTER" CONFIRM_CONTEXT="$CLUSTER" \
    IMAGES_ENV="$INTEGRATION_DIR/images.env" \
    DEADLINE="$run_deadline" TEARDOWN_RESERVE=600 NETPOL_ALLOW_ALL="$allow" \
    timeout --signal=TERM --kill-after=120 "$run_budget" bash hack/eks-integration/run.sh "$INTEGRATION_DIR/run" \
    >"$INTEGRATION_DIR/console.log" 2>&1 || rc=$?
  if ((rc == 0)); then
    ok "integration: every phase run passed; $(tr '\n' ';' <"$INTEGRATION_DIR/run/phases.tsv" 2>/dev/null)"
  else
    bad "integration: run.sh exited $rc; $(tr '\n' ';' <"$INTEGRATION_DIR/run/phases.tsv" 2>/dev/null || echo 'no phases record')"
  fi
  # A bare return would carry the failed test out, and the session runs under set -e.
  [[ -n "$INTEGRATION_AFTER" ]] || return 0
  if [[ ! -s "$INTEGRATION_DIR/run/run-id.txt" ]]; then
    bad "integration: run-id.txt is missing or empty, so INTEGRATION_AFTER is not run"
    return 0
  fi
  run_id="$(<"$INTEGRATION_DIR/run/run-id.txt")"
  if [[ -z "$run_id" ]]; then
    bad "integration: run-id.txt is missing or empty, so INTEGRATION_AFTER is not run"
    return 0
  fi
  after_budget=$((GPU_DEADLINE - 600 - $(date +%s)))
  ((after_budget > INTEGRATION_AFTER_BUDGET)) && after_budget=$INTEGRATION_AFTER_BUDGET
  if ((after_budget <= 0)); then
    bad "integration: no time remains before the teardown reserve, so INTEGRATION_AFTER is not run"
    return 0
  fi
  log "integration: running INTEGRATION_AFTER for at most ${after_budget}s against $run_id"
  after_rc=0
  TARGET=eks KCTX="$CLUSTER" EKSINT_RUN="$run_id" \
    timeout --signal=TERM --kill-after=120 "$after_budget" bash -c "$INTEGRATION_AFTER" \
    >"$INTEGRATION_DIR/after.log" 2>&1 || after_rc=$?
  if ((after_rc == 0)); then
    ok "integration: INTEGRATION_AFTER passed"
  else
    last_line="$(tail -n 1 "$INTEGRATION_DIR/after.log" 2>/dev/null)"
    bad "integration: INTEGRATION_AFTER exited $after_rc; ${last_line:-no output}"
  fi
}

if [[ "$STUDY" == failover ]]; then
  # train_down expects the collector lists even though this study starts no training collector.
  DDP_COLLECTORS=()
  AR_COLLECTORS=()
  trap 'train_down' EXIT
  trap 'exit 130' INT
  trap 'exit 143' TERM
  trap 'exit 129' HUP
  if ((failures > 0)); then
    bad "the GitOps baseline failed ($failures check(s)), so no GPU is bought and failover is not measured"
  elif ! serve_step serve-sync || ! serve_step serve-rehearse; then
    bad "the serving bundle failed what this cluster can show without a GPU, so no card is bought"
  elif ! failover_preflight; then
    # The preflight records its own failure before this branch falls through to teardown.
    :
  elif ! : >>"$GPU_INSTANCES_FILE"; then
    bad "the GPU instance record could not be created, so no card is bought"
  elif gpu_up; then
    failover_step || true
  fi
  train_down
fi

if [[ "$SERVE" == yes && "$STUDY" != failover ]]; then
  # From the deadline's arming on, an error or a signal ends the run through gpu_down; a handler that only
  # cleans up would return to the interrupted step and carry on.
  trap 'gpu_down' EXIT
  trap 'exit 130' INT
  trap 'exit 143' TERM
  trap 'exit 129' HUP
  integration_prepare_gate
  if ((failures > 0)); then
    # The GitOps baseline is the ground the serving claim stands on; a failure there buys no card.
    bad "the GitOps baseline failed ($failures check(s)), so no GPU is bought and nothing is served"
  elif ! serve_step serve-sync || ! serve_step serve-rehearse; then
    # What a cluster with no GPU node can show -- the engine Pod admitted and charged, status Off -- is checked
    # here, before the card, because the pins the deploy branch carries can differ from what the kind rehearsal ran.
    bad "the serving bundle failed what this cluster can show without a GPU, so no card is bought"
  elif [[ "$STUDY" == observe ]] && ! observe_step prepare; then
    # The GitOps engine would take the card the moment the node joined, so it is replaced before anything is bought.
    bad "the observe study could not prepare the cluster, so no card is bought"
  elif [[ "$STUDY" == release ]] && ! release_step prepare; then
    # The GitOps engine would take the card and download its weights the moment the node joined, so it is removed,
    # and the client made, before anything is bought.
    bad "the release gate could not prepare the cluster, so no card is bought"
  elif gpu_up; then
    if [[ "$STUDY" == holdcap ]]; then
      # The cells must end before the card's own deadline, with ten minutes for the last one's export; the
      # whole-cluster teardown after gpu_down is covered by the watchdog's later deadline, not by this margin.
      if serve_step serve-ready; then
        if [[ "$INTEGRATION_ONLY" == yes ]]; then
          log "study: skipped, INTEGRATION_ONLY=yes"
        else
          # The study's deadline is the card's less the phases' budget, which is the deadline it had without them, so
          # INTEGRATION=yes neither lengthens nor shortens a cell; it stays so when the phases were dropped.
          study_deadline=$((GPU_DEADLINE - INTEGRATION_BUDGET))
          log "study: holdcap, until $(date -u -d "@$study_deadline" +%H:%M:%SZ) less a 10 min margin"
          if CONTEXT="$CLUSTER" EXDIR="$EXDIR" STUDY_DEADLINE="$study_deadline" TEARDOWN_RESERVE=600 STUDY_ID="$HOLDCAP_STUDY_ID" \
            hack/eks-serve/holdcap-study/run.sh >>"$EXDIR/session.log" 2>&1; then
            ok "study: all $((HOLDCAP_CELLS * HOLDCAP_REPEATS)) cells ran; $(tr '\n' ';' <"$EXDIR/holdcap-study/verdicts.txt" 2>/dev/null || echo 'no verdicts file')"
          else
            bad "study stopped: $(cat "$EXDIR/holdcap-study/STOPPED" 2>/dev/null || echo 'no reason recorded'); the cells written are kept"
          fi
        fi
        # Releasing the namespace before the phases also proves that an integration-only session has no study workload.
        # A collector that will not go leaves the phases unrun because its CPU reservation could prevent their Pods from
        # being placed.
        if [[ -n "$INTEGRATION_READY" ]]; then
          export RELEASE_BUDGET_S
          if why="$(release_study "$CLUSTER" holdcap-study "$INTEGRATION_DIR/study-release")"; then
            ok "integration: $why"
            integration_run
          else
            bad "integration: the study's Pods were not released ($why), so the phases are not run"
          fi
        fi
      fi
    elif [[ "$STUDY" == observe ]]; then
      # The runner's cells stop on their own before the fault cell's share of the card; the fault cell then clears
      # Argo CD's applications, so it is last.
      log "study: observe, until $(date -u -d "@$GPU_DEADLINE" +%H:%M:%SZ) less the fault cell's share"
      observe_step run || true
      # The fault cell clears Argo CD's applications with the STUDY=e2e functions defined below, so it runs after
      # them, still on this card; gpu_down stays armed on EXIT the whole time.
      OBSERVE_FAULT_DUE=1
    elif [[ "$STUDY" == release ]]; then
      log "study: release, until $(date -u -d "@$GPU_DEADLINE" +%H:%M:%SZ) less a 10 min margin"
      release_step run || true
    else
      serve_step serve-ready && serve_step serve-request && serve_step serve-recover || true
    fi
  fi
  [[ "${OBSERVE_FAULT_DUE:-0}" == 1 ]] || gpu_down
fi

# --- STUDY=e2e: the control-plane end-to-end harness on this cluster ----------------------------------------
#
# The harness (hack/e2e-kind/run.sh) installs Kueue v0.18.3, the CRDs, the operator and the gateway itself.
# It refuses a cluster holding its namespaces or the gateway's key Secret.
# What Argo CD deployed would fight it: the operator-webhook Deployment has the harness's operator's name and self-heal
# would revert its image and the gateway's args, the GitOps Kueue carries a patched ConfigMap a server-side apply
# conflicts on, and seed-key made the key Secret.
# So the root Application goes first with its children (all but crds and kueue carry the cascade finalizer), then the
# GitOps Kueue and the operator namespace.
# The platform CRDs stay under Argo CD's field manager, and they are the deploy branch's, which can be older than the
# commit a harness runs.
# So each harness applies its own with --force-conflicts; a study on 2026-12-29 ended as no result at that apply without it.
E2E_DIR="$EXDIR/e2e"
E2E_SC=e2e-gp3
E2E_VOLUMES="$E2E_DIR/volumes.txt"

# e2e_wait SECONDS CMD...: true once CMD succeeds and prints nothing, false otherwise after SECONDS.
# A failed CMD is never read as an empty answer: an apiserver that cannot be reached says nothing about what is gone.
e2e_wait() {
  local limit="$1" end out
  shift
  end=$(($(date +%s) + limit))
  while :; do
    if out="$("$@" 2>/dev/null)"; then
      [[ -z "$out" ]] && return 0
    fi
    (($(date +%s) >= end)) && return 1
    sleep 10
  done
}

# e2e_clear_diagnostics: what a cascade that never finished leaves to explain it, read before the cluster is destroyed.
# The status table alone cannot tell a root whose finalizer never ran from children stuck deleting their resources.
# Argo CD records a refused deletion in the Application's conditions, and a stuck child shows as a deletionTimestamp
# with its finalizer still set, so the Applications are kept whole along with the controller's own account.
e2e_clear_diagnostics() {
  kc -n argocd get applications -o yaml >"$E2E_DIR/clear-applications.yaml" 2>&1 || true
  kc get namespaces -o wide >"$E2E_DIR/clear-namespaces.txt" 2>&1 || true
  kc -n argocd get events --sort-by=.lastTimestamp >"$E2E_DIR/clear-argocd-events.txt" 2>&1 || true
  # By label, because the controller's name carries the Helm release's prefix (argo-cd- on EKS).
  kc -n argocd logs -l app.kubernetes.io/component=application-controller --since=15m --tail=-1 \
    >"$E2E_DIR/clear-controller.log" 2>&1 || true
}

e2e_clear_gitops() {
  mkdir -p "$E2E_DIR"
  # The children are deleted from this list, so an error read into it would be deleted as a name.
  kc -n argocd get applications -o name >"$E2E_DIR/applications-before.txt" 2>>"$E2E_DIR/clear.log" || return 1
  kc -n argocd delete application gpu-platform-root --ignore-not-found --wait=false >>"$E2E_DIR/clear.log" 2>&1 ||
    return 1
  # The root lists its own manifest, so its cascade finalizer never deletes a child.
  # Argo CD's finalizeApplicationDeletion waits while any managed object carries a deletionTimestamp, and checks that
  # before excluding the Application itself, so the deleting root waits on itself (v2.13.0 through master, read
  # 2026-12-10); the first EKS e2e session timed out here with all 14 Applications listed.
  # The finalizer is removed only once the deletion has begun, because self-heal skips a deleting Application but
  # would restore the finalizer from root.yaml on a live one; other finalizers are kept.
  local fins
  fins="$(kc -n argocd get application gpu-platform-root -o json 2>>"$E2E_DIR/clear.log" |
    jq -c '[.metadata.finalizers // [] | .[] | select(. != "resources-finalizer.argocd.argoproj.io")]')" || fins=""
  if [[ -n "$fins" ]]; then
    kc -n argocd patch application gpu-platform-root --type=merge \
      -p "{\"metadata\":{\"finalizers\":$fins}}" >>"$E2E_DIR/clear.log" 2>&1 || return 1
  fi
  e2e_wait 120 kc -n argocd get application gpu-platform-root --ignore-not-found -o name || {
    e2e_clear_diagnostics
    return 1
  }
  # Each child is deleted by name; its own finalizer deletes its resources, and crds and kueue carry none.
  local app
  while read -r app; do
    [[ -z "$app" || "$app" == */gpu-platform-root ]] && continue
    kc -n argocd delete "$app" --ignore-not-found --wait=false >>"$E2E_DIR/clear.log" 2>&1 || return 1
  done <"$E2E_DIR/applications-before.txt"
  e2e_wait 600 kc -n argocd get applications -o name || {
    kc -n argocd get applications -o wide >>"$E2E_DIR/clear.log" 2>&1
    e2e_clear_diagnostics
    return 1
  }
  clear_kueue_and_operator "$E2E_DIR/clear.log" || return 1
  kc get namespaces -o name >"$E2E_DIR/namespaces-after-clear.txt" 2>&1 || true
}

# clear_kueue_and_operator LOG: Kueue, its CRDs, webhooks and roles, and the operator's namespace and webhooks, whoever
# installed them; e2e_clear_gitops clears Argo CD's copy with it, and the boundary suite the harness's copy.
clear_kueue_and_operator() {
  local log="$1" o list
  # Kueue's webhooks and its visibility APIService first: a namespace whose APIService has no backend cannot finish
  # deleting, and a webhook with no backend refuses every Deployment the harness applies.
  # Each inventory must be read: a failed read is not an empty one, and would leave a stale object behind.
  list="$(kc get validatingwebhookconfigurations,mutatingwebhookconfigurations,apiservices -o name 2>>"$log")" ||
    return 1
  for o in $(grep -E 'kueue' <<<"$list" || true); do
    kc delete "$o" --ignore-not-found >>"$log" 2>&1 || return 1
  done
  kc delete namespace kueue-system gpu-platform-control-plane-system --ignore-not-found --wait=false \
    >>"$log" 2>&1 || return 1
  e2e_wait 300 kc get namespace kueue-system gpu-platform-control-plane-system --ignore-not-found -o name || return 1
  list="$(kc get crd -o name 2>>"$log")" || return 1
  local crds kind objs ns name
  crds="$(grep -E '\.kueue\.x-k8s\.io$' <<<"$list" || true)"
  # Kueue is gone by now, so nothing will release its finalizers, such as resource-in-use on a ResourceFlavor.
  # A CRD deletion waits for every object of its kind, and kubectl delete waits on that with no bound of its own.
  # A run on 2026-12-10 sat at that wait for 4 h 16 min until the TTL kill switch destroyed the cluster.
  # So the finalizers are stripped here, and the CRDs are deleted without waiting and then waited on with a bound.
  for o in $crds; do
    kind="${o#customresourcedefinition.apiextensions.k8s.io/}"
    objs="$(kc get "$kind" -A --no-headers -o custom-columns=NS:.metadata.namespace,NAME:.metadata.name \
      2>>"$log")" || return 1
    while read -r ns name; do
      [[ -n "$name" ]] || continue
      # custom-columns prints <none> for a cluster-scoped object's namespace.
      [[ "$ns" == "<none>" ]] && ns=""
      kc patch "$kind" "$name" ${ns:+-n "$ns"} --type=merge -p '{"metadata":{"finalizers":null}}' \
        >>"$log" 2>&1 || return 1
    done <<<"$objs"
    kc delete "$o" --ignore-not-found --wait=false >>"$log" 2>&1 || return 1
  done
  # A cluster already cleared has no Kueue CRDs, and kubectl get with no resource fails, so the wait is skipped.
  # shellcheck disable=SC2086 # one argument per CRD name is intended.
  [[ -z "$crds" ]] || e2e_wait 300 kc get --ignore-not-found -o name $crds || {
    log "clear: Kueue CRDs were still present 300 s after their deletion"
    return 1
  }
  # Kueue's roles and bindings are in no namespace that goes above, and the GitOps Application has no finalizer to
  # delete them, so they would stay under Argo CD's field manager.
  # The next install applies its own server-side and would end in a conflict as soon as its Kueue differs from the
  # main branch's, so they go with the rest of Kueue.
  # The label is the one every object of Kueue's own manifests carries, and kube-system holds its one RoleBinding.
  list="$(kc get clusterroles,clusterrolebindings -l app.kubernetes.io/name=kueue -o name 2>>"$log")" || return 1
  for o in $list; do
    kc delete "$o" --ignore-not-found >>"$log" 2>&1 || return 1
  done
  list="$(kc -n kube-system get rolebindings -l app.kubernetes.io/name=kueue -o name 2>>"$log")" || return 1
  for o in $list; do
    kc -n kube-system delete "$o" --ignore-not-found >>"$log" 2>&1 || return 1
  done
  # Whatever the operator-webhook Application left behind would still call a Service that is gone.
  list="$(kc get validatingwebhookconfigurations,mutatingwebhookconfigurations -o name 2>>"$log")" ||
    return 1
  for o in $(grep -E 'gpu-platform' <<<"$list" || true); do
    kc delete "$o" --ignore-not-found >>"$log" 2>&1 || return 1
  done
}

# The harness's Postgres claim names no class, and the GitOps gp3 class is not default and left with its Application.
e2e_storage_class() {
  cat <<EOF | kc apply -f - >>"$E2E_DIR/clear.log" 2>&1
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: $E2E_SC
  annotations: {storageclass.kubernetes.io/is-default-class: "true"}
provisioner: ebs.csi.aws.com
volumeBindingMode: WaitForFirstConsumer
reclaimPolicy: Delete
parameters: {type: gp3, encrypted: "true"}
EOF
}

e2e_record_volumes() { record_claim_volumes "$E2E_VOLUMES.raw" $((E2E_BUDGET + 300)) control-api; }

e2e_release_volumes() {
  kc delete namespace control-api e2e-ns probe-ns --ignore-not-found --wait=false >>"$E2E_DIR/clear.log" 2>&1 || true
  e2e_wait 300 kc get namespace control-api e2e-ns probe-ns --ignore-not-found -o name || log "e2e: the harness's namespaces are still deleting"
  release_claim_volumes e2e "$E2E_DIR" "$E2E_STARTED" expected control-api || return 1
  kc delete storageclass "$E2E_SC" --ignore-not-found >>"$E2E_DIR/clear.log" 2>&1 || true
}

e2e_run() {
  local registry rc watcher before after
  mkdir -p "$E2E_DIR"
  # A reused EXDIR holds an earlier run's volume IDs, whose deletion would pass for this run's.
  : >"$E2E_VOLUMES.raw" && : >"$E2E_VOLUMES" && : >"$E2E_DIR/volumes-deleted.tsv" ||
    { bad "e2e: could not empty the volume records in $E2E_DIR"; return 1; }
  log "e2e: clearing what Argo CD deployed"
  e2e_clear_gitops || { bad "e2e: Argo CD's applications or the GitOps Kueue did not clear (see $E2E_DIR/clear.log)"; return 1; }
  ok "e2e: Argo CD's applications, the GitOps Kueue and the operator namespace removed"
  e2e_storage_class || { bad "e2e: the default StorageClass $E2E_SC was not created"; return 1; }
  registry="$LAB_ACCOUNT.dkr.ecr.$REGION.amazonaws.com"
  # The password goes from the CLI to docker on a pipe and is written nowhere in the record.
  aws ecr get-login-password --region "$REGION" 2>>"$E2E_DIR/clear.log" |
    docker login --username AWS --password-stdin "$registry" >>"$E2E_DIR/clear.log" 2>&1 ||
    { bad "e2e: docker could not log in to $registry"; return 1; }
  e2e_record_volumes &
  watcher=$!
  before="$(ls hack/e2e-kind/runs 2>/dev/null | sort)"
  E2E_STARTED="$(date -u +%Y-%m-%dT%H:%M:%S)"
  log "e2e: harness, at most ${E2E_BUDGET}s"
  rc=0
  E2E_CONTEXT="$CLUSTER" E2E_CONFIRM_CONTEXT="$CLUSTER" E2E_IMAGE_PREFIX="$registry/gpu-platform-e2e" \
    timeout --signal=TERM --kill-after=120 "$E2E_BUDGET" bash hack/e2e-kind/run.sh >"$E2E_DIR/harness.log" 2>&1 || rc=$?
  after="$(ls hack/e2e-kind/runs 2>/dev/null | sort)"
  comm -13 <(printf '%s\n' "$before") <(printf '%s\n' "$after") >"$E2E_DIR/record.txt"
  if ((rc == 0)); then
    ok "e2e: the harness scored PASS ($(tr '\n' ' ' <"$E2E_DIR/record.txt"))"
  else
    bad "e2e: the harness exited $rc ($(tr '\n' ' ' <"$E2E_DIR/record.txt")); see $E2E_DIR/harness.log"
  fi
  e2e_release_volumes || true
  kill "$watcher" 2>/dev/null || true
  wait "$watcher" 2>/dev/null || true
  return 0
}

# --- GATEWAY_HA=yes: the gateway HA study on this cluster's CPU workers ---------------------------------------
#
# docs/superpowers/specs/2026-12-12-gateway-ha-registration.md registers what it may claim and when it is void.
# The runner creates its own two namespaces and labelled policies and removes them; it refuses namespaces that exist.
# gateway_ha_clear RUN_ID_FILE deletes the namespaces and cluster-scoped objects that carry the recorded run's label.
# It deletes nothing when the file is missing or does not hold an id the runner writes.
gateway_ha_clear() {
  local id sel
  id="$(cat "$1" 2>/dev/null)" || return 1
  [[ "$id" =~ ^[0-9]{8}T[0-9]{6}Z-[0-9]+$ ]] || return 1
  sel="gwha.lkhun9311.github.io/run=$id"
  kc delete namespace -l "$sel" --ignore-not-found --wait=false || true
  kc delete gpuquotapolicies,clusterrole,clusterrolebinding -l "$sel" --ignore-not-found || true
  e2e_wait 300 kc get namespace -l "$sel" -o name || log "gateway-ha: its namespaces are still deleting"
}

gateway_ha_run() {
  local registry rc=0 status
  mkdir -p "$GATEWAY_HA_DIR"
  registry="$LAB_ACCOUNT.dkr.ecr.$REGION.amazonaws.com"
  # The password goes from the CLI to docker on a pipe and is written nowhere in the record.
  aws ecr get-login-password --region "$REGION" 2>>"$EXDIR/gateway-ha-login.log" |
    docker login --username AWS --password-stdin "$registry" >>"$EXDIR/gateway-ha-login.log" 2>&1 ||
    { bad "gateway-ha: docker could not log in to $registry"; return 1; }
  log "gateway-ha: study, at most ${GATEWAY_HA_BUDGET}s"
  # KEEP is the runner's rehearsal switch, so it does not reach a scored session from the caller's environment.
  env -u KEEP -u REPS TARGET=existing KUBE_CONTEXT="$CLUSTER" GWHA_CONFIRM_CONTEXT="$CLUSTER" \
    IMAGE_PREFIX="$registry/gpu-platform-e2e" \
    timeout --signal=TERM --kill-after=120 "$GATEWAY_HA_BUDGET" bash hack/gateway-ha/rehearse-kind.sh "$GATEWAY_HA_DIR" \
    >"$EXDIR/gateway-ha.console" 2>&1 || rc=$?
  # The scorer exits 0 only when every registered number was computed; a FAIL among them is still a 0.
  # Each length is parenthesised, because a pipe binds looser than the comma and would read .inconclusive off a number.
  status="$(jq -r '[(.refusals | length), (.inconclusive | length)] | @tsv' "$GATEWAY_HA_DIR/score.json" 2>/dev/null)"
  if ((rc == 0)); then
    ok "gateway-ha: every registered number computed; see $GATEWAY_HA_DIR/score.txt"
  else
    bad "gateway-ha: the runner exited $rc (refusals and inconclusive: ${status:-no score.json}); see $GATEWAY_HA_DIR/log.txt"
  fi
  # A runner cut at its budget may not have reached its own cleanup, so what it created is deleted here too.
  # Only by the run id it recorded before creating anything: a namespace or policy it did not make carries no such label.
  gateway_ha_clear "$GATEWAY_HA_DIR/run-id.txt" >>"$EXDIR/gateway-ha-login.log" 2>&1 || log "gateway-ha: nothing of its own to delete"
  return "$rc"
}

# --- TENANT_BOUNDARY=yes: the tenant boundary suite on this cluster, in strict mode --------------------------
#
# hack/tenant-boundary/2026-12-09-eks/README.md registers what this run may claim and when it is void.
# The harness leaves Kueue, the operator and the gateway installed; the suite installs its own copies from config/,
# so those go first, as e2e_clear_gitops clears Argo CD's for the harness.
BOUNDARY_DIR="$EXDIR/boundary"
BOUNDARY_SC=boundary-gp3
# The label selectors of the runs that created namespaces (created-namespaces.txt in each script's output, one line per
# namespace its own create request made, labelled with its run), which are the only namespaces the session waits on or
# deletes: a namespace another invocation made under the same name carries no such label and is never touched.
boundary_selectors() { cut -d' ' -f2 "$@" 2>/dev/null | grep -E '^tenant-boundary\.lkhun9311\.github\.io/run=[0-9TZ-]+$' | sort -u; }
# kc cuts every request at 20 s, which would also cut the watches a rollout status or a delete --wait keeps open.
kb() { kubectl --context "$CLUSTER" "$@"; }

boundary_clear() { clear_installed_platform boundary "$BOUNDARY_DIR/clear.log"; }

# clear_installed_platform LABEL LOG: the policies, Kueue's queues and flavor, Kueue and the operator, as the harness or
# the boundary suite left them, so the next step can install its own copies; OTEL_LOAD=yes clears with it too.
clear_installed_platform() {
  local label="$1" clog="$2" apps
  # Argo CD must own nothing here, or it would reconcile back what this clears; e2e_clear_gitops removed its
  # applications, and a read that fails is not an empty list.
  apps="$(kc -n argocd get applications -o name 2>>"$clog")" || return 1
  [[ -z "$apps" ]] || { log "$label: Argo CD still holds $(paste -sd' ' <<<"$apps")"; return 1; }
  # The operator still runs here, so it releases its own finalizers on the policies instead of their being stripped.
  kb delete gpuquotapolicies --all --wait=true --timeout=120s >>"$clog" 2>&1 || return 1
  # The harness applies ResourceFlavor gpu and never deletes it, and Kueue holds it with a resource-in-use finalizer.
  # Only a running Kueue releases that, so the flavor and any ClusterQueue left go now, before Kueue is stopped and its
  # CRDs are deleted around them.
  local crds r
  crds="$(kc get crd -o name 2>>"$clog")" || return 1
  for r in clusterqueues resourceflavors; do
    grep -qx "customresourcedefinition.apiextensions.k8s.io/$r.kueue.x-k8s.io" <<<"$crds" || continue
    kb delete "$r" --all --wait=true --timeout=120s >>"$clog" 2>&1 || return 1
  done
  clear_kueue_and_operator "$clog"
}

# boundary_strict: the second apply of the cluster root, which may change only the vpc-cni add-on, and what strict
# mode then needs before any boundary Pod starts.
# The plan is read before it is applied, because a cluster-root apply that drifted anything else would change the
# cluster the e2e harness has just passed on, in the middle of a session.
boundary_strict() {
  local plandir changed mode d rc=0
  # The plan holds the prior state and the operator's API CIDR, so it lives outside the record and goes when this ends.
  plandir="$(mktemp -d)" || return 1
  boundary_strict_in "$plandir/strict.tfplan" || rc=$?
  rm -rf "$plandir"
  return "$rc"
}
boundary_strict_in() {
  local plan="$1" changed mode d deadline=$((SECONDS + BW_PLAN - 120))
  # Terraform stops cleanly on SIGINT, releasing its lock and saving what it changed, so each step is bounded that way.
  # The plan and its inspection share one deadline inside BW_PLAN, so a stalled schema load stops this phase too.
  # shellcheck disable=SC2086 # TF_TRAIN_VARS is a list of -var arguments, as at the first apply
  timeout --signal=INT --kill-after=60 $((deadline - SECONDS)) terraform -chdir="$CLUSTER_DIR" plan -input=false -lock-timeout=5m -out="$plan" \
    -var="region=$REGION" -var="cluster_name=$CLUSTER" -var="api_public_access_cidrs=[\"$EGRESS_CIDR\"]" \
    ${TF_TRAIN_VARS/-var=network_policy_strict=false/-var=network_policy_strict=true} >>"$EXDIR/terraform.log" 2>&1 || return 1
  ((deadline - SECONDS > 0)) || return 1
  changed="$(timeout --signal=INT --kill-after=30 $((deadline - SECONDS)) terraform -chdir="$CLUSTER_DIR" show -json "$plan" 2>>"$EXDIR/terraform.log" |
    jq -r '.resource_changes[] | select(.change.actions != ["no-op"] and .change.actions != ["read"]) | "\(.address) \(.change.actions | join(","))"')" ||
    return 1
  printf '%s\n' "$changed" >"$BOUNDARY_DIR/strict-plan-changes.txt"
  if [[ "$changed" != 'module.eks.aws_eks_addon.this["vpc-cni"] update' ]]; then
    log "boundary: the strict-mode plan changes more than the vpc-cni add-on, so it is not applied: $(paste -sd';' "$BOUNDARY_DIR/strict-plan-changes.txt")"
    return 1
  fi
  timeout --signal=INT --kill-after=60 $((BW_APPLY - 60)) terraform -chdir="$CLUSTER_DIR" apply -input=false -lock-timeout=5m "$plan" \
    >>"$EXDIR/terraform.log" 2>&1 || return 1
  kb -n kube-system rollout status ds/aws-node --timeout="${BW_ROLLOUT}s" >>"$BOUNDARY_DIR/strict.log" 2>&1 || return 1
  mode="$(kc -n kube-system get ds aws-node \
    -o jsonpath='{.spec.template.spec.containers[?(@.name=="aws-node")].env[?(@.name=="NETWORK_POLICY_ENFORCING_MODE")].value}' 2>>"$BOUNDARY_DIR/strict.log")" ||
    return 1
  if [[ "$mode" != strict ]]; then
    log "boundary: after the apply aws-node runs NETWORK_POLICY_ENFORCING_MODE='$mode', not strict"
    return 1
  fi
  # Strict mode denies CoreDNS too, so kube-system gets the allow-all policy the kind run's Calico implies, and the
  # Pods that started in standard mode are restarted, so every one of them starts under strict mode with it in place.
  (. hack/tenant-boundary/platform.sh && tb_enrol_yaml kube-system) | kc apply -f - >>"$BOUNDARY_DIR/strict.log" 2>&1 || return 1
  for d in coredns ebs-csi-controller; do
    kc -n kube-system rollout restart "deploy/$d" >>"$BOUNDARY_DIR/strict.log" 2>&1 || return 1
  done
  for d in coredns ebs-csi-controller; do
    kb -n kube-system rollout status "deploy/$d" --timeout="${BW_RESTART}s" >>"$BOUNDARY_DIR/strict.log" 2>&1 || return 1
  done
  # The scripts read the add-on and the cluster from these files; they hold no AWS credential themselves.
  # The cluster's answer is what they check their kubectl context against, so a stale alias cannot point them elsewhere.
  aws eks describe-addon --region "$REGION" --cluster-name "$CLUSTER" --addon-name vpc-cni --output json \
    >"$BOUNDARY_DIR/vpc-cni-addon.json" 2>>"$BOUNDARY_DIR/strict.log" || return 1
  # Only the name, ARN and endpoint are kept: the full answer carries publicAccessCidrs, the operator's own address.
  aws eks describe-cluster --region "$REGION" --name "$CLUSTER" --output json \
    --query '{cluster: {name: cluster.name, endpoint: cluster.endpoint, arn: cluster.arn}}' \
    >"$BOUNDARY_DIR/eks-cluster.json" 2>>"$BOUNDARY_DIR/strict.log"
}

# The suite's claims name no class; the GitOps gp3 class left with its Application and the harness's with its run.
boundary_storage_class() {
  cat <<EOF | kc apply -f - >>"$BOUNDARY_DIR/clear.log" 2>&1
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: $BOUNDARY_SC
  annotations: {storageclass.kubernetes.io/is-default-class: "true"}
provisioner: ebs.csi.aws.com
volumeBindingMode: WaitForFirstConsumer
reclaimPolicy: Delete
parameters: {type: gp3, encrypted: "true"}
EOF
}

# boundary_suite NAME SECONDS SCRIPT [VAR=value...]: one script of the suite on this cluster, cut at SECONDS.
boundary_suite() {
  local name="$1" budget="$2" script="$3" rc=0
  shift 3
  log "boundary: $name, at most ${budget}s"
  # STOP_AFTER and KEEP are the scripts' rehearsal switches: one exits 0 before any check, the other leaves the run's
  # namespaces behind, so neither reaches a scored session from the caller's environment.
  env -u STOP_AFTER -u KEEP TB_PLATFORM=eks TB_CONTEXT="$CLUSTER" TB_CONFIRM_CONTEXT="$CLUSTER" \
    TB_ADDON_JSON="$BOUNDARY_DIR/vpc-cni-addon.json" TB_CLUSTER_JSON="$BOUNDARY_DIR/eks-cluster.json" \
    KUSTOMIZE="$(command -v kustomize)" "$@" \
    timeout --signal=TERM --kill-after="$BW_KILL" "$budget" bash "$script" "$BOUNDARY_DIR/$name" >"$BOUNDARY_DIR/$name.console" 2>&1 || rc=$?
  # A PASS is the scorer's verdict file saying so, not only a zero exit.
  local verdict
  verdict="$(jq -r '.verdict // empty' "$BOUNDARY_DIR/$name/verdict.json" 2>/dev/null)"
  if ((rc == 0)) && [[ "$verdict" == PASS ]]; then
    ok "boundary: $name scored PASS ($(tail -1 "$BOUNDARY_DIR/$name.console"))"
  elif ((rc == 0)); then
    bad "boundary: $name exited 0 without a PASS verdict ('${verdict:-no verdict.json}'); see $BOUNDARY_DIR/$name"
    rc=1
  else
    bad "boundary: $name exited $rc ($(tail -1 "$BOUNDARY_DIR/$name.console")); see $BOUNDARY_DIR/$name"
  fi
  # Each script deletes only what it made, with --wait=false, and the next one refuses while any of it is still there.
  # A script cut at its budget may not have reached its own cleanup, so what it recorded is deleted here too.
  local sel
  sel="$(boundary_selectors "$BOUNDARY_DIR/$name/created-namespaces.txt" | head -1)"
  if [[ -n "$sel" ]]; then
    kc delete namespace -l "$sel" --wait=false >>"$BOUNDARY_DIR/clear.log" 2>&1 || true
    e2e_wait "$BW_NS" kc get namespace -l "$sel" -o name || log "boundary: the namespaces $name made are still deleting"
  fi
  return "$rc"
}

# boundary_gpu_contract REGISTRY: the contract with B's real vLLM engine on one card bought for it.
# The device plugin goes to kube-system, because the contract refuses a cluster that already holds its platform
# namespace; the end-to-end handoff deleted the GitOps copy with the rest of Argo CD's applications.
# The card is scaled down whatever the contract scored, and the EXIT trap covers a signal in between.
boundary_gpu_contract() {
  local registry=$1 rc=0
  "$(command -v kustomize)" build config/nvidia-device-plugin 2>>"$BOUNDARY_DIR/clear.log" |
    python3 -c '
import sys, yaml
for d in yaml.safe_load_all(sys.stdin):
    if d:
        d["metadata"]["namespace"] = "kube-system"
        print("---\n" + yaml.safe_dump(d))' >"$BOUNDARY_DIR/device-plugin.yaml" ||
    { bad "boundary: could not render the device plugin for kube-system; no card is bought"; return 1; }
  kc apply -f "$BOUNDARY_DIR/device-plugin.yaml" >>"$BOUNDARY_DIR/clear.log" 2>&1 ||
    { bad "boundary: the device plugin was not applied; no card is bought"; return 1; }
  trap 'gpu_down' EXIT
  trap 'exit 130' INT
  trap 'exit 143' TERM
  trap 'exit 129' HUP
  if SERVE_BUDGET=$BOUNDARY_GPU_BUDGET gpu_up; then
    boundary_suite contract "$BOUNDARY_CONTRACT_BUDGET" hack/tenant-boundary/attacks.sh \
      TB_SUITE=contract TB_REAL=vllm TB_IMAGE_PREFIX="$registry/gpu-platform-e2e" TB_STORAGE_CLASS="$BOUNDARY_SC" || rc=1
  else
    bad "boundary: no card, so the contract, which needs the real engine on EKS, is not run"
    rc=1
  fi
  gpu_down
  trap - EXIT INT TERM HUP
  kc delete -f "$BOUNDARY_DIR/device-plugin.yaml" --ignore-not-found >>"$BOUNDARY_DIR/clear.log" 2>&1 || true
  return "$rc"
}

boundary_run() {
  local registry watcher started claim_expectation=not-expected
  mkdir -p "$BOUNDARY_DIR"
  if ! { : >"$BOUNDARY_DIR/volumes.txt.raw" && : >"$BOUNDARY_DIR/volumes.txt" && : >"$BOUNDARY_DIR/volumes-deleted.tsv"; }; then
    bad "boundary: could not empty the volume records in $BOUNDARY_DIR"
    return 1
  fi
  log "boundary: clearing what the end-to-end harness installed"
  boundary_clear || { bad "boundary: the harness's Kueue, operator or policies did not clear (see $BOUNDARY_DIR/clear.log)"; return 1; }
  log "boundary: switching the VPC CNI to strict mode"
  boundary_strict || { bad "boundary: strict mode was not applied and verified (see $BOUNDARY_DIR/strict.log and terraform.log)"; return 1; }
  ok "boundary: the VPC CNI enforces NetworkPolicy in strict mode, and kube-system is enrolled"
  boundary_storage_class || { bad "boundary: the default StorageClass $BOUNDARY_SC was not created"; return 1; }
  registry="$LAB_ACCOUNT.dkr.ecr.$REGION.amazonaws.com"
  # The password goes from the CLI to docker on a pipe and is written nowhere in the record.
  aws ecr get-login-password --region "$REGION" 2>>"$BOUNDARY_DIR/clear.log" |
    docker login --username AWS --password-stdin "$registry" >>"$BOUNDARY_DIR/clear.log" 2>&1 ||
    { bad "boundary: docker could not log in to $registry"; return 1; }
  record_claim_volumes "$BOUNDARY_DIR/volumes.txt.raw" $((BOUNDARY_LAB_BUDGET + BOUNDARY_ATTACK_BUDGET + BOUNDARY_CONTRACT_BUDGET + 900)) serve-a train-a &
  watcher=$!
  started="$(date -u +%Y-%m-%dT%H:%M:%S)"
  # The lab first: it needs no image, and a strict mode that cuts off DNS shows there in minutes, not after the builds.
  [[ " $BOUNDARY_SUITES " != *" lab "* ]] || boundary_suite lab "$BOUNDARY_LAB_BUDGET" hack/tenant-boundary/run.sh || true
  [[ " $BOUNDARY_SUITES " != *" attacks "* ]] ||
    boundary_suite attacks "$BOUNDARY_ATTACK_BUDGET" hack/tenant-boundary/attacks.sh \
      TB_SUITE=attacks TB_IMAGE_PREFIX="$registry/gpu-platform-e2e" TB_STORAGE_CLASS="$BOUNDARY_SC" || true
  # The contract is the attacks' setup followed by its own records, so it builds and pushes its own images too.
  if [[ " $BOUNDARY_SUITES " == *" contract "* && "$BOUNDARY_GPU" == yes ]]; then
    boundary_gpu_contract "$registry" || true
  elif [[ " $BOUNDARY_SUITES " == *" contract "* ]]; then
    boundary_suite contract "$BOUNDARY_CONTRACT_BUDGET" hack/tenant-boundary/attacks.sh \
      TB_SUITE=contract TB_IMAGE_PREFIX="$registry/gpu-platform-e2e" TB_STORAGE_CLASS="$BOUNDARY_SC" || true
  fi
  local sel
  for sel in $(boundary_selectors "$BOUNDARY_DIR"/*/created-namespaces.txt); do
    e2e_wait "$BW_NS" kc get namespace -l "$sel" -o name || log "boundary: the namespaces of $sel are still deleting"
  done
  [[ " $BOUNDARY_SUITES " != *" lab "* && " $BOUNDARY_SUITES " != *" attacks "* ]] || claim_expectation=expected
  release_claim_volumes boundary "$BOUNDARY_DIR" "$started" "$claim_expectation" serve-a train-a || true
  kc delete storageclass "$BOUNDARY_SC" --ignore-not-found >>"$BOUNDARY_DIR/clear.log" 2>&1 || true
  kill "$watcher" 2>/dev/null || true
  wait "$watcher" 2>/dev/null || true
  # The record is meant to be committed, so a public address anywhere in it stops it from passing as clean.
  local found
  if found="$(boundary_public_ips "$BOUNDARY_DIR")" && rm -f "$BOUNDARY_DIR/DO-NOT-ARCHIVE"; then
    ok "boundary: no public IPv4 address in $BOUNDARY_DIR"
  else
    echo "a public IPv4 address, or a file the scan could not read: $found" >"$BOUNDARY_DIR/DO-NOT-ARCHIVE"
    bad "boundary: $BOUNDARY_DIR holds a public IPv4 address or an unreadable file, so it must not be archived as is: $found"
  fi
  return 0
}

# --- OTEL_LOAD=yes: the OTel export check under load on this cluster ------------------------------------------
#
# hack/otel-load-kind.sh with TARGET=existing: 300 traced requests from a client Pod through the gateway, every trace
# read back from Jaeger, and the ledger, the client and the exported usage counters compared.
# It installs Kueue, the CRDs, the operator and the gateway itself and refuses a cluster that holds them, so what the
# harness or the boundary suite left goes first, as boundary_clear clears the harness's.
# It builds nothing: it pulls the controller, gateway and benchharness images the harness pushed for this commit.
otel_run() {
  local rec steps commit tag mode allow registry left rc=0 verdict found
  mkdir -p "$OTEL_DIR"
  # The harness names its record, and its images' tag, by the UTC time it started; record.txt is that one name.
  rec="$(cat "$E2E_DIR/record.txt" 2>/dev/null || true)"
  if [[ ! "$rec" =~ ^[0-9]{8}T[0-9]{6}Z$ ]]; then
    bad "otel: the harness left no single run record (record.txt holds '${rec:0:80}'), so no image of this commit can be named"
    return 1
  fi
  # The cluster step is where the harness pushes its images, and steps.tsv says 0 only when it reached its end.
  steps="hack/e2e-kind/runs/$rec/steps.tsv"
  if ! grep -qxF $'cluster\t0' "$steps" 2>/dev/null; then
    bad "otel: the harness did not finish pushing its images ($steps has no 'cluster 0'), so the run has none to pull"
    return 1
  fi
  commit="$(jq -r '.commit // empty' "hack/e2e-kind/runs/$rec/run.json" 2>/dev/null ||
    jq -r '.commit // empty' "hack/e2e-kind/runs/$rec/run.partial.json" 2>/dev/null || true)"
  if [[ -z "$commit" || "$commit" != "$(git rev-parse HEAD)" ]]; then
    bad "otel: the harness's images are of commit '${commit:-unread}', not HEAD $(git rev-parse HEAD)"
    return 1
  fi
  tag="e2e-$rec"
  # The kill switch destroys the cluster at KILL_AT whatever is running, so a run that cannot finish before it is not
  # started.
  left=$((KILL_AT - $(date +%s)))
  if ((left < OTEL_TOTAL)); then
    bad "otel: ${left}s are left before the kill switch, short of the ${OTEL_TOTAL}s the run and its waits may take"
    return 1
  fi
  log "otel: clearing what the earlier steps installed"
  clear_installed_platform otel "$OTEL_DIR/clear.log" ||
    { bad "otel: the installed Kueue, operator or policies did not clear (see $OTEL_DIR/clear.log)"; return 1; }
  # Strict mode denies every Pod no policy selects, so the run brings its own allow-all policies only when it is on.
  if ! mode="$(kc -n kube-system get ds aws-node \
    -o jsonpath='{.spec.template.spec.containers[?(@.name=="aws-node")].env[?(@.name=="NETWORK_POLICY_ENFORCING_MODE")].value}' \
    2>>"$OTEL_DIR/clear.log")"; then
    bad "otel: the VPC CNI's enforcing mode could not be read, so the run cannot tell whether it needs allow-all policies"
    return 1
  fi
  allow=no
  [[ "$mode" == strict ]] && allow=yes
  registry="$LAB_ACCOUNT.dkr.ecr.$REGION.amazonaws.com"
  printf 'harness_record=%s\nimage_tag=%s\nimage_commit=%s\nvpc_cni_mode=%s\nnetpol_allow_all=%s\n' \
    "$rec" "$tag" "$commit" "${mode:-unset}" "$allow" >"$OTEL_DIR/inputs.txt"
  log "otel: the run, at most ${OTEL_BUDGET}s (images $tag, VPC CNI mode '${mode:-unset}')"
  # Every setting the script reads from the environment is pinned or removed, so the session runs its defaults:
  # N=300 at C=16, and KEEP, which would leave the run's namespaces behind, never reaches it.
  env -u KEEP -u N -u C -u STUB_URI -u EXPORT_INTERVAL_MS -u LOAD_TIMEOUT -u JAEGER_WAIT -u CLUSTER \
    TARGET=existing KUBE_CONTEXT="$CLUSTER" CONFIRM_CONTEXT="$CLUSTER" IMAGE_PREFIX="$registry/gpu-platform-e2e" \
    IMAGE_TAG="$tag" IMAGE_COMMIT="$commit" NETPOL_ALLOW_ALL="$allow" OUT="$OTEL_DIR/run" \
    KUSTOMIZE="$(command -v kustomize)" \
    timeout --signal=TERM --kill-after="$OW_KILL" "$OTEL_BUDGET" bash hack/otel-load-kind.sh >"$OTEL_DIR/console.log" 2>&1 ||
    rc=$?
  # A PASS is the scorer's verdict file saying so, not only a zero exit.
  verdict="$(jq -r '.verdict // empty' "$OTEL_DIR/run/verdict.json" 2>/dev/null || true)"
  if ((rc == 0)) && [[ "$verdict" == PASS ]]; then
    ok "otel: scored PASS ($(grep -m1 '^client:' "$OTEL_DIR/console.log" || true))"
  elif ((rc == 0)); then
    bad "otel: exited 0 without a PASS verdict ('${verdict:-no verdict.json}'); see $OTEL_DIR/run"
  else
    bad "otel: exited $rc with verdict '${verdict:-none}' ($(tail -1 "$OTEL_DIR/console.log")); see $OTEL_DIR/run"
  fi
  # The script deletes what it labelled in its own exit trap, which a KILL after its grace never reaches.
  kb delete gpuquotapolicies -l "$OTEL_OWN_LABEL" --ignore-not-found --wait=true --timeout=120s \
    >>"$OTEL_DIR/clear.log" 2>&1 || true
  kc delete namespace -l "$OTEL_OWN_LABEL" --wait=false >>"$OTEL_DIR/clear.log" 2>&1 || true
  e2e_wait "$OW_NS" kc get namespace -l "$OTEL_OWN_LABEL" -o name || log "otel: the run's namespaces are still deleting"
  # The record is meant to be committed, so a public address anywhere in it stops it from passing as clean.
  if found="$(boundary_public_ips "$OTEL_DIR")" && rm -f "$OTEL_DIR/DO-NOT-ARCHIVE"; then
    ok "otel: no public IPv4 address in $OTEL_DIR"
  else
    echo "a public IPv4 address, or a file the scan could not read: $found" >"$OTEL_DIR/DO-NOT-ARCHIVE"
    bad "otel: $OTEL_DIR holds a public IPv4 address or an unreadable file, so it must not be archived as is: $found"
  fi
  return 0
}

if [[ "$STUDY" == e2e ]]; then
  if ((failures > 0)); then
    bad "the GitOps baseline failed ($failures check(s)), so the end-to-end harness is not run"
  else
    # The boundary suite follows whatever the harness scored: it installs its own copies, so a harness failure does
    # not void it, while a baseline failure means the cluster itself is in doubt and neither runs.
    # e2e_run returns 1 only when it stopped before the harness, with Argo CD's applications or the GitOps Kueue
    # possibly still in place, and the suite would then clear what Argo reconciles back; a harness that ran and failed
    # returns 0.
    e2e_handoff=0
    e2e_run || e2e_handoff=1
    if [[ "$TENANT_BOUNDARY" == yes ]] && ((e2e_handoff == 0)); then
      boundary_run || true
    elif [[ "$TENANT_BOUNDARY" == yes ]]; then
      bad "boundary: not run, because the handoff from the GitOps install to the harness did not complete"
    fi
    # The study installs nothing cluster-wide that the harness left, so it needs only that the handoff completed.
    if [[ "$GATEWAY_HA" == yes ]] && ((e2e_handoff == 0)); then
      gateway_ha_run || true
    elif [[ "$GATEWAY_HA" == yes ]]; then
      bad "gateway-ha: not run, because the handoff from the GitOps install to the harness did not complete"
    fi
    # The OTel run comes last, whatever the harness and the suite scored, because it clears and installs its own copies.
    # It needs the same handoff, since Argo CD would otherwise reconcile back what it clears.
    if [[ "$OTEL_LOAD" == yes ]] && ((e2e_handoff == 0)); then
      otel_run || true
    elif [[ "$OTEL_LOAD" == yes ]]; then
      bad "otel: not run, because the handoff from the GitOps install to the harness did not complete"
    fi
  fi
fi

# --- STUDY=kindstudies: the studies that have run only on kind (hack/lib/studies-session.sh) --------------------
if [[ "$STUDY" == kindstudies ]]; then
  # The driver deletes the claims' volumes only while the cluster stands, so an error or a signal releases them first.
  trap 'studies_release' EXIT
  trap 'exit 130' INT
  trap 'exit 143' TERM
  trap 'exit 129' HUP
  if ((failures > 0)); then
    bad "the GitOps baseline failed ($failures check(s)), so no study runs"
  else
    studies_run || true
  fi
  studies_release || true
  trap - EXIT INT TERM HUP
fi

# STUDY=observe: the collector fault cell on the card the GPU block left up, then the card's release.
if [[ "${OBSERVE_FAULT_DUE:-0}" == 1 ]]; then
  observe_fault_cell || true
  gpu_down
fi

# stderr to its own file, and a baseline nobody could read is marked as such rather than left to pass as one.
#
# `>file 2>&1 || true` wrote the ERROR TEXT into the baseline when the query failed, so the comparison after
# the destroy read that text as the set of resources that existed beforehand -- and reported every surviving
# ARN as one that had newly appeared. The after-side already guards this with its UNKNOWN sentinel; the
# before-side had no guard at all, which is the same unreadable-is-not-empty confusion in the other half.
if ! aws resourcegroupstaggingapi get-resources --region "$REGION" \
  --tag-filters "Key=project,Values=gpu-platform-control-plane" \
  --query 'ResourceTagMappingList[].ResourceARN' --output text \
  >"$EXDIR/tagged-before-destroy.txt" 2>"$EXDIR/tagged-before-destroy.err"; then
  printf 'UNKNOWN\n' >"$EXDIR/tagged-before-destroy.txt"
  log "warning: could not read the pre-destroy tag baseline ($(tr '\n' ' ' <"$EXDIR/tagged-before-destroy.err" | cut -c1-110)); the appeared-since comparison will be skipped rather than computed against nothing"
fi

# --- Teardown ------------------------------------------------------------------------------------------

if [[ "${KEEP_UP:-}" == "yes" ]]; then
  log "KEEP_UP=yes: leaving the cluster running. The kill switch still fires at TTL."
  exit $((failures > 0 ? 1 : 0))
fi

log "destroy: argo-bootstrap, then cluster"
terraform -chdir="$ARGO_DIR" destroy -auto-approve -input=false \
  -var="cluster_endpoint=$endpoint" -var="cluster_ca=$ca" -var="cluster_name=$CLUSTER" -var="region=$REGION" \
  >>"$EXDIR/terraform.log" 2>&1 ||
  log "warning: argo destroy returned non-zero; the cluster destroy below removes it anyway"
destroy_cluster() {
  terraform -chdir="$CLUSTER_DIR" destroy -auto-approve -input=false -lock-timeout=10m \
    -var="region=$REGION" -var="cluster_name=$CLUSTER" $TF_TRAIN_VARS \
    >>"$EXDIR/terraform.log" 2>&1
}
# sweep_leaked_cni_enis deletes the network interfaces the VPC CNI left detached in this cluster's VPC.
#
# The CNI's interfaces outlive their node when it is terminated before the CNI releases them, and one detached
# interface holds its subnet and security group: four-GPU run 3's destroy failed on exactly that (DependencyViolation,
# 2026-10-29) with nothing left billing, and finished once the interface was deleted by hand.
# They appear only after the node group is gone, which is inside the destroy, so the sweep runs after a failed
# destroy and before its one retry. It returns non-zero when it deleted nothing, so a retry is made only when
# something changed; an interface it cannot delete is named and stops the sweep.
# It sweeps only SESSION_VPC, the VPC this session read from its own cluster: the only project-tagged VPC left is not
# necessarily this session's, and deleting another cluster's interfaces breaks that cluster (gpt-6-astra's review of
# 116092ef, r5 finding 7).
sweep_leaked_cni_enis() {
  local vpc enis eni err
  if [[ ! "${SESSION_VPC:-}" =~ ^vpc-[0-9a-f]+$ ]]; then
    log "the CNI sweep has no VPC recorded for this session, and deletes nothing it cannot attribute"
    return 1
  fi
  if ! vpc=$(aws ec2 describe-vpcs --region "$REGION" \
    --filters "Name=vpc-id,Values=$SESSION_VPC" "Name=tag:project,Values=gpu-platform-control-plane" \
    --query 'Vpcs[].VpcId' --output text 2>&1); then
    log "the CNI sweep could not list the cluster's VPC: $vpc"
    return 1
  fi
  if [[ -z "$vpc" || "$vpc" == None ]]; then
    log "the CNI sweep found no VPC left, so no interface can be holding it"
    return 1
  fi
  if [[ "$vpc" != "$SESSION_VPC" ]]; then
    log "the CNI sweep asked for $SESSION_VPC and was answered '$vpc'; it deletes nothing it cannot attribute"
    return 1
  fi
  if ! enis=$(aws ec2 describe-network-interfaces --region "$REGION" --filters "Name=vpc-id,Values=$vpc" \
    "Name=status,Values=available" "Name=description,Values=aws-K8S-*" \
    --query 'NetworkInterfaces[].NetworkInterfaceId' --output text 2>&1); then
    log "the CNI sweep could not list $vpc's interfaces: $enis"
    return 1
  fi
  if [[ -z "$enis" || "$enis" == None ]]; then
    log "the CNI sweep found no detached aws-K8S interface in $vpc"
    return 1
  fi
  for eni in $enis; do
    if ! err=$(aws ec2 delete-network-interface --region "$REGION" --network-interface-id "$eni" 2>&1); then
      log "the CNI sweep could not delete $eni: $err"
      return 1
    fi
    log "deleted $eni, a detached interface the VPC CNI left in $vpc"
  done
}
if ! destroy_cluster; then
  log "cluster destroy failed; looking for interfaces the VPC CNI left detached, which hold subnets and security groups"
  sweep_leaked_cni_enis && log "retrying the cluster destroy" && destroy_cluster
fi || {
  if kill -0 "$KILL_PID" 2>/dev/null; then
    bad "CLUSTER DESTROY FAILED -- the kill switch at PID $KILL_PID will retry at TTL. Do not walk away."
  else
    bad "CLUSTER DESTROY FAILED and the kill switch has already fired or died (see $KILL_LOG) -- nothing will retry; destroy by hand now."
  fi
  exit 1
}

# Before the census below, which names a volume that is left and deletes none.
if [[ "$STUDY" == kindstudies ]]; then
  studies_sweep || true
fi

# Destroy reporting success is not the same fact as nothing being left -- and the tag API answers a
# different question from "what is still billing".
#
# Two corrections from this script's first run, where it failed a teardown that was in fact complete. The tag
# query returns resources the session deliberately keeps (the state bucket, both ECR repositories, three KMS
# keys), so comparing its output against "empty" can never pass. It is also eventually consistent: minutes
# after a destroy that really had removed them, it still listed the NAT gateway, the instance, the volume and
# an ENI that the EC2 API already reported gone. So the tag list is kept as context and compared against the
# pre-destroy set, while the verdict comes from asking each service that charges.
tag_now="$(aws resourcegroupstaggingapi get-resources --region "$REGION" \
  --tag-filters "Key=project,Values=gpu-platform-control-plane" \
  --query 'ResourceTagMappingList[].ResourceARN' --output text 2>/dev/null || echo UNKNOWN)"
printf '%s\n' "$tag_now" | tr '\t' '\n' >"$EXDIR/tagged-after-destroy.txt"
if [[ "$tag_now" != "UNKNOWN" ]] && ! grep -qx UNKNOWN "$EXDIR/tagged-before-destroy.txt"; then
  appeared="$(comm -13 \
    <(tr '\t' '\n' <"$EXDIR/tagged-before-destroy.txt" | sed '/^$/d' | sort -u) \
    <(printf '%s\n' "$tag_now" | tr '\t' '\n' | sed '/^$/d' | sort -u) | sed '/^$/d' || true)"
  if [[ -n "$appeared" ]]; then
    bad "resources tagged for this project exist that were not there before the run: $(printf '%s ' $appeared)"
  fi
fi

teardown_residue "$REGION" "$CLUSTER" "$EXDIR"
# The session's own GPU deadline is set aside, and removed only once nothing else is left or unasked.
# A failed removal counts it again, so the teardown is not called verified over a schedule that is still there.
residue_own_gpu_ttl "$GPU_TTL_FILE"
if [[ -n "$own_gpu_ttl" && -z "${unasked// /}" && -z "${billing_left// /}" ]]; then
  if aws scheduler delete-schedule --region "$REGION" --name "$own_gpu_ttl" >>"$EXDIR/session.log" 2>&1; then
    log "removed this session's own GPU deadline $own_gpu_ttl, which the cluster's destroy left with nothing to act on"
    rm -f "$GPU_TTL_FILE"
    TTL_SCHEDULE_NAME=""
    GPU_ARMED=""
  else
    billing_left="${billing_left}schedule=$own_gpu_ttl; "
  fi
elif [[ -n "$own_gpu_ttl" ]]; then
  billing_left="${billing_left}schedule=$own_gpu_ttl; "
fi
printf '%s\n' "${billing_left:-none}" >"$EXDIR/billing-after-destroy.txt"
printf '%s\n' "${unasked:-none}" >"$EXDIR/billing-unasked.txt"
printf '%s\n' "${billing_other:-none}" >"$EXDIR/billing-other-sessions.txt"
if [[ -n "${billing_other// /}" ]]; then
  log "charging but another session's gpu-kit run, not this session's: $billing_other"
fi
if [[ -n "${unasked// /}" ]]; then
  bad "could not ask whether these still charge: $unasked -- the teardown is unverified, not confirmed"
fi
if [[ -n "${billing_left// /}" ]]; then
  bad "something that charges is still alive: $billing_left"
fi
if [[ -z "${unasked// /}" && -z "${billing_left// /}" ]]; then
  # The census is region-wide, so this claims only this session's resources; another session's gpu-kit run is logged above.
  ok "nothing of this session's that charges remains: no EKS cluster, instance, NAT gateway, EIP, volume, ASG, load balancer, cluster log group, GPU deadline schedule or EFS file system"
fi

# Disarmed only on a VERIFIED teardown, never on an attempted one -- and "verified" is a fact about the
# teardown, not about the session.
#
# Leaving the watchdog armed after an unverified teardown costs one more destroy attempt at TTL. Disarming it
# after one costs an instance running until somebody notices. Gating on the session-wide failure count
# conflated the two: a runbook bar that went red while the destroy returned zero and every residue query came
# back empty left a destroy timer armed over an account with nothing left to destroy, and whatever the next
# session built into this same state before the TTL would have been torn down under it.
#
# The cluster destroy is already fatal above, so reaching this line means it returned zero. What is left to
# decide is whether the residue check could ask, and what it found.
if [[ -z "${unasked// /}" && -z "${billing_left// /}" ]]; then
  # Logged only when it held: the line once said disarmed right after disarm had recorded a survivor (codex census).
  # The lease goes with the watchdog and on the same verified teardown; left behind, it would have the reaper look for
  # resources that are gone, and the next session refuse to start until someone removes it.
  if lease_disarm "$LEASE_KEY" "$REGION" 2>>"$EXDIR/session.log"; then
    log "session lease removed"
  else
    bad "could not remove the session lease $(lease_name "$LEASE_KEY"); the next session refuses until it is gone"
  fi
  if disarm; then
    log "kill switch disarmed: destroy returned zero, every residue query was answered, and none found this session's resources"
  else
    log "kill switch NOT disarmed: a watchdog process survived; see the failure above"
  fi
else
  log "kill switch LEFT ARMED (pid $KILL_PID, fires at TTL): the teardown could not be verified"
fi
# Last, because ECR's events and the gateway's metrics arrive minutes late.
# Recorded, never judged: the session's result does not depend on where its images came from.
while read -r line; do
  log "$line"
done < <(mirror_record "$REGION" "$started" "$MIRROR_DIR" 2>&1)
log "evidence in $EXDIR"
[[ -z "$MOUNT_TAG_WARNING" ]] || log "$MOUNT_TAG_WARNING" >&2
((failures == 0)) || { log "$failures check(s) failed"; exit 1; }
exit 0
