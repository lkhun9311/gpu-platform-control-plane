# shellcheck shell=bash
# Variables shared with the session that sources this look unused to single-file analysis.
# shellcheck disable=SC2034
# STUDY=sched of hack/eks-gitops-session.sh: the GPU half of the scheduling policy study, on two nodes it buys (issue 1011).
# Registration: docs/superpowers/specs/2026-12-26-scheduling-policies-gpu-design.md
#
# The session holds only the calls; what they do is here, so that hack/test/check-sched-session.sh can run it against stubs.
# It uses the session's die, log, ok and bad, its lease and deadlines, and the training session's gates and scale-down.
#
#   SCHED_CONFIRM     the shape again, 2x1 or 2x4: SESSION_CONFIRM says that money may be spent, and this says on what
#   SCHED_SHAPE       2x1 (default) for two g4dn.xlarge on Spot, or 2x4 for two g4dn.12xlarge On-Demand, which the Spot quota does not hold
#   SCHED_MAX_PRICE   lowers the registered ceiling of a node's hour, and never raises it
#   SCHED_COST_CAP    lowers the registered ceiling of the session's bounded cost, and never raises it

# Two GPU nodes' image pulls (3.34 GB each, read from the registry for the two-GPU session) and 3 GB of small images, at the $0.059 a GB of NAT.
SCHED_NAT_GB=9.7
# The control plane, two t3.large and the NAT gateway: 0.10 + 2 x 0.104 + 0.059 dollars an hour.
SCHED_CLUSTER_HOUR=0.367

# sched_below VALUE CEILING: a plain positive number no greater than CEILING.
sched_below() { awk -v p="$1" -v c="$2" 'BEGIN { exit !(p ~ /^[0-9]+(\.[0-9]+)?$/ && p + 0 > 0 && p + 0 <= c + 0) }'; }

# sched_settings: the shape, its budgets and its ceilings, from cells.py's own bounds.
sched_settings() {
  local plan setup=2100 score=300
  SCHED_SHAPE="${SCHED_SHAPE:-2x1}"
  case "$SCHED_SHAPE" in
    2x1) SCHED_TYPE=g4dn.xlarge SCHED_CAPACITY=SPOT SCHED_GPUS=1 SCHED_PRICE_CEILING=0.45 SCHED_CAP=10 ;;
    2x4) SCHED_TYPE=g4dn.12xlarge SCHED_CAPACITY=ON_DEMAND SCHED_GPUS=4 SCHED_PRICE_CEILING=4.82 SCHED_CAP=75 ;;
    *) echo "SCHED_SHAPE must be 2x1 or 2x4, not '$SCHED_SHAPE'"; return 1 ;;
  esac
  plan="$(python3 -B hack/sched-policy/gpu/cells.py plan "$SCHED_SHAPE" 2>&1)" && [[ "$plan" =~ ^[0-9]+\ [0-9]+$ ]] || {
    echo "could not read the cells' bounds: ${plan:0:200}"
    return 1
  }
  SCHED_EXPECTED_CELLS_S="${plan% *}"
  # The exporter's 300 s and the calibration's 1,800, which hold the image pull, then every cell and its repeats, and the score.
  SCHED_RUN_BUDGET=$((setup + ${plan#* } + score))
  SCHED_GPU_BUDGET=$((WAIT_GPU_NODE + WAIT_GPU_PLUGIN + SCHED_RUN_BUDGET + WAIT_GPU_GONE + SESSION_SCALE_DOWN_EXTRA))
  # Five minutes more for the calls between the bounded phases.
  SCHED_GPU_MIN=$(((SCHED_GPU_BUDGET + 59) / 60 + 5))
  # An hour for the build, the baseline and the destroy, as the other studies allow, and ten minutes between the two clocks.
  SCHED_MIN_TTL=$((SCHED_GPU_MIN + 70))
}

# sched_cost NODE_PRICE GPU_MINUTES CLUSTER_MINUTES: the session's dollars.
sched_cost() {
  awk -v p="$1" -v g="$2" -v c="$3" -v h="$SCHED_CLUSTER_HOUR" -v gb="$SCHED_NAT_GB" 'BEGIN { printf "%.2f\n", 2 * p * g / 60 + h * c / 60 + gb * 0.059 }'
}

# sched_expected_minutes: the GPU minutes when every wait is as long as earlier sessions took and no cell is repeated.
# Six minutes to join, eight for the image, the exporter and the calibration, and six to scale down.
sched_expected_minutes() { echo $(((SCHED_EXPECTED_CELLS_S + 59) / 60 + 20)); }

# sched_money WHEN: the price now and the quota's room now, each refusing what it cannot read.
sched_money() {
  local price quota vcpu
  if [[ "$SCHED_CAPACITY" == SPOT ]]; then
    price="$(train_spot_price_gate "$REGION" "$SCHED_TYPE" "$SCHED_MAX_PRICE")" || { echo "$price"; return 1; }
  else
    price="$(train_price_gate "$REGION" "$SCHED_TYPE" "$SCHED_MAX_PRICE")" || { echo "$price"; return 1; }
  fi
  vcpu="$(aws ec2 describe-instance-types --region "$REGION" --instance-types "$SCHED_TYPE" \
    --query 'InstanceTypes[0].VCpuInfo.DefaultVCpus' --output text 2>&1)"
  [[ "$vcpu" =~ ^[1-9][0-9]*$ ]] || { echo "could not read $SCHED_TYPE's default vCPU: ${vcpu:0:200}"; return 1; }
  if [[ "$SCHED_CAPACITY" == SPOT ]]; then
    quota="$(train_spot_quota_gate "$REGION" $((vcpu * 2)))" || { echo "$quota"; return 1; }
  else
    quota="$(train_quota_gate "$REGION" $((vcpu * 2)))" || { echo "$quota"; return 1; }
  fi
  printf '%s: %s; %s\n' "$1" "$price" "$quota" | tee -a "$EXDIR/sched-price.txt"
}

# sched_gates: everything that can refuse before the cluster is built; it ends the session through die.
sched_gates() {
  local why v head src="$EXDIR/sched-source" t total
  # Asked here as well as in the session, so that no other script can reach a purchase by sourcing this file.
  [[ "${SESSION_CONFIRM:-}" == "yes" ]] || die "SESSION_CONFIRM=yes is required; this spends money"
  why="$(sched_settings)" || die "STUDY=sched: $why"
  # Called again in this shell, because the substitution above kept what it set.
  sched_settings
  [[ "${SCHED_CONFIRM:-}" == "$SCHED_SHAPE" ]] ||
    die "STUDY=sched needs SCHED_CONFIRM=$SCHED_SHAPE, which names the two $SCHED_TYPE ($SCHED_CAPACITY) it buys; it is '${SCHED_CONFIRM:-}'"
  [[ -z "${SERVE:-}${TRAIN:-}" ]] || die "STUDY=sched with SERVE or TRAIN would buy GPUs twice under one deadline; run one"
  [[ "${KEEP_UP:-}" != yes ]] || die "STUDY=sched refuses KEEP_UP=yes: a cluster left up is one a later session would find"
  # Settings of the kind rehearsal shorten the jobs, skip arms or make up GPU readings, and a paid run with one would be no result.
  for v in SCHED_REHEARSAL SCHED_IMAGE SCHED_HUB_IMAGE SCHED_MODEL SCHED_WORK_S SCHED_ARMS TRAIN_CPU_IMAGE FAKE_CARDS CALIBRATE_S HUB_LOCAL; do
    [[ -z "${!v:-}" ]] || die "STUDY=sched refuses $v: it belongs to the kind rehearsal, not to a paid run"
  done
  # Read by other modes, so one set here would look obeyed and would not be.
  for v in MAX_SPOT_PRICE_SET GPUCASE_INSTANCE_TYPE TRAIN_MAX_PRICE_SET; do
    [[ -z "${!v:-}" ]] || die "STUDY=sched does not read ${v%_SET}; its price ceiling is SCHED_MAX_PRICE and its type follows SCHED_SHAPE"
  done
  SCHED_MAX_PRICE="${SCHED_MAX_PRICE:-$SCHED_PRICE_CEILING}"
  sched_below "$SCHED_MAX_PRICE" "$SCHED_PRICE_CEILING" ||
    die "STUDY=sched registered at most \$$SCHED_PRICE_CEILING an hour for a $SCHED_TYPE; SCHED_MAX_PRICE='$SCHED_MAX_PRICE' is not a lower price"
  SCHED_COST_CAP="${SCHED_COST_CAP:-$SCHED_CAP}"
  sched_below "$SCHED_COST_CAP" "$SCHED_CAP" || die "STUDY=sched registered a cap of \$$SCHED_CAP; SCHED_COST_CAP='$SCHED_COST_CAP' is not a lower one"
  ((TTL_MINUTES >= SCHED_MIN_TTL)) || die "STUDY=sched needs TTL_MINUTES of at least $SCHED_MIN_TTL for its waits; it is $TTL_MINUTES"
  total="$(sched_cost "$SCHED_MAX_PRICE" "$SCHED_GPU_MIN" $((TTL_MINUTES + KILL_DESTROY_MINUTES)))"
  sched_below "$total" "$SCHED_COST_CAP" ||
    die "STUDY=sched: every deadline at the ceiling costs \$$total, above the cap of \$$SCHED_COST_CAP; lower TTL_MINUTES or SCHED_MAX_PRICE"
  log "STUDY=sched: 2 x $SCHED_TYPE $SCHED_CAPACITY for at most $SCHED_GPU_MIN min; bounded cost \$$total, cap \$$SCHED_COST_CAP; about $(sched_expected_minutes) min of GPUs are expected"
  for t in python3 git timeout pkill gh; do
    command -v "$t" >/dev/null 2>&1 || die "STUDY=sched needs $t"
  done
  for v in sched sched-source gpu-instances.txt; do
    [[ ! -e "$EXDIR/$v" ]] || die "STUDY=sched needs an EXDIR without an earlier attempt: $EXDIR/$v exists"
  done
  why="$(git status --porcelain -- . 2>&1)" || die "STUDY=sched could not read the tree: ${why:0:200}"
  [[ -z "$why" ]] || die "STUDY=sched: the working tree has uncommitted changes, and the study runs only a commit"
  # shellcheck source=hack/lib/train-session.sh
  . hack/lib/train-session.sh || die "could not source hack/lib/train-session.sh"
  # shellcheck source=hack/lib/restart-session.sh
  . hack/lib/restart-session.sh || die "could not source hack/lib/restart-session.sh"
  why="$(restart_credential_refusal $((TTL_MINUTES + KILL_DESTROY_MINUTES)))" || die "STUDY=sched: $why"
  log "$why"
  CREDENTIAL_PIN=yes
  why="$(train_require_new_cluster "$CLUSTER" "$REGION" "${KEEP_UP:-}")" || die "$why"
  why="$(sched_money before-build)" || die "STUDY=sched: $why; nothing is bought"
  log "STUDY=sched: $why"
  # The GPUs are held for hours, and a checkout changed meanwhile would run other files under the recorded commit's name.
  head="$(git rev-parse HEAD)" || die "STUDY=sched could not read HEAD"
  mkdir -p "$src"
  git archive "$head" hack/sched-policy hack/lib config/dcgm-exporter config/kueue-controller | tar -x -C "$src" || die "STUDY=sched could not stage its source from $head"
  SCHED_COMMIT="$head"
  # Passed to every apply and destroy of the cluster root, the watchdog's included, so each plans the same groups.
  TF_TRAIN_VARS="-var=cpu_node_count=2 -var=gpu_node_instance_type=$SCHED_TYPE -var=gpu_max_nodes=2 -var=gpu_capacity_type=$SCHED_CAPACITY"
  # train_down releases the group these name.
  TRAIN_GROUP=gpu
  TRAIN_INSTANCE_TYPE="$SCHED_TYPE"
  log "terraform variables for every apply and destroy: $TF_TRAIN_VARS"
}

# sched_runner STEP DEADLINE SECONDS: the pinned runner's step, ended after SECONDS.
sched_runner() {
  timeout -k 10 "$3" env CONTEXT="$CLUSTER" OUT="$EXDIR/sched" SCHED_SHAPE="$SCHED_SHAPE" SCHED_COMMIT="$SCHED_COMMIT" DEADLINE="$2" \
    bash "$EXDIR/sched-source/hack/sched-policy/gpu/run.sh" "$1"
}

# sched_run: buys the two nodes and runs the study on them; the caller releases them through train_down whatever this returns.
# It runs as a condition, which switches errexit off inside it, so every step's status is read by hand.
sched_run() {
  local why ids left_min run_dl
  [[ "${SESSION_CONFIRM:-}" == "yes" ]] || { bad "sched: SESSION_CONFIRM=yes is required; nothing is bought"; return 1; }
  # What needs no GPU is shown first, because each of these found after the purchase would be paid for.
  # Its waits are Kueue's 300 s and the hub's 180, and the rest are single calls.
  sched_runner prepare 0 900 >>"$EXDIR/session.log" 2>&1 || {
    bad "sched: the cluster could not be prepared, so no GPU is bought: $(cat "$EXDIR/sched/STOPPED" 2>/dev/null || echo 'no reason recorded')"
    return 1
  }
  ok "sched: the hub, the exporter and the cells' objects were accepted without a GPU"
  why="$(sched_money purchase)" || { bad "sched: $why; nothing is bought"; return 1; }
  ok "sched: $why"
  why="$(phase_supervisor_ready)" || { bad "K1: $why; no node is bought without it"; return 1; }
  # The AWS deadline fires before the laptop's watchdog, and it is the one the cost check priced.
  left_min=$(((KILL_AT - $(date +%s)) / 60))
  if ((left_min - 10 < SCHED_GPU_MIN)); then
    bad "sched: the watchdog fires in ${left_min} min and the GPUs need $SCHED_GPU_MIN and ten to spare; raise TTL_MINUTES"
    return 1
  fi
  if [[ "$SCHED_CAPACITY" == SPOT ]]; then
    # A recommendation to move would replace a node in the middle of a cell (hack/lib/capacity-rebalance.sh).
    # shellcheck source=hack/lib/capacity-rebalance.sh
    . hack/lib/capacity-rebalance.sh
    why="$(rebalance_off "$CLUSTER" "$TRAIN_GROUP" "$EXDIR/capacity-rebalance.txt")" || { bad "sched: $why; nothing is bought"; return 1; }
    ok "$why"
  fi
  TTL_ROLE_ARN="${TTL_ROLE_ARN:-$(ttl_role_from_state)}"
  export TTL_ROLE_ARN
  # shellcheck source=hack/lib/gpu-ttl.sh
  . hack/lib/gpu-ttl.sh
  if ! ttl_arm "$CLUSTER" "$TRAIN_GROUP" "$SCHED_GPU_MIN" 2>>"$EXDIR/session.log"; then
    bad "could not register the GPU deadline; no node is bought without one"
    return 1
  fi
  # Marked before the lease is asked: the schedule exists from this line on, whatever fails next.
  GPU_ARMED=1
  printf '%s\n' "$TTL_SCHEDULE_NAME" >"$GPU_TTL_FILE" || { bad "could not record the GPU deadline's name"; return 1; }
  GPU_DEADLINE=$(($(date +%s) + SCHED_GPU_MIN * 60))
  if ! lease_set_gpu "$LEASE_KEY" "$REGION" "$GPU_DEADLINE" "$TRAIN_GROUP" 2>>"$EXDIR/session.log"; then
    bad "could not add the GPU deadline to the session lease; no node is bought without it"
    return 1
  fi
  ok "GPU deadline armed for $SCHED_GPU_MIN min: $TTL_SCHEDULE_NAME"
  : >>"$GPU_INSTANCES_FILE" || { bad "could not make the instance record; no node is bought without it"; return 1; }
  log "scaling $TRAIN_GROUP to 2 -- the nodes start billing here"
  # Marked before the call: an answer lost after AWS accepted it would otherwise leave nothing to scale back down.
  SCALED_UP=1
  paid_phase scale-up $(($(phase_mono) + SESSION_CALL)) aws eks update-nodegroup-config --cluster-name "$CLUSTER" --nodegroup-name "$TRAIN_GROUP" \
    --scaling-config "minSize=0,maxSize=2,desiredSize=2" >>"$EXDIR/session.log" 2>&1 || { bad "could not scale $TRAIN_GROUP up"; return 1; }
  # S0: both nodes Ready with exactly their GPUs and a Ready plugin, or the nodes are released at once.
  run_dl=$(($(phase_mono) + WAIT_GPU_NODE + WAIT_GPU_PLUGIN))
  ids="$(paid_phase s0 "$run_dl" with_kubectl_by "$run_dl" train_qualify_nodes "$CLUSTER" "$TRAIN_GROUP" 2 $((WAIT_GPU_NODE + WAIT_GPU_PLUGIN)) "$SCHED_GPUS")" || {
    bad "S0: $ids; nothing is measured and the nodes are released now"
    return 1
  }
  awk '{print $2}' <<<"$ids" >>"$GPU_INSTANCES_FILE"
  ok "S0: two nodes, each with $SCHED_GPUS GPU(s) and a Ready plugin"
  # The run ends a scale-down before GPU_DEADLINE, so this session releases the nodes and the deadline does not have to.
  run_dl=$(($(phase_mono) + SCHED_RUN_BUDGET))
  if paid_phase sched "$run_dl" sched_runner run $(($(date +%s) + SCHED_RUN_BUDGET - 300)) "$SCHED_RUN_BUDGET" >>"$EXDIR/session.log" 2>&1; then
    ok "sched: $(grep -c ': holds:' "$EXDIR/sched/verdict.txt") predictions held and $(grep -c ': REFUTED:' "$EXDIR/sched/verdict.txt") were refuted"
  else
    bad "sched stopped: $(cat "$EXDIR/sched/STOPPED" 2>/dev/null || echo 'at its deadline'); the cells written are kept"
  fi
  # A reclaimed Spot node is named as such whatever the study said, and is never replaced On-Demand.
  # Bounded like every call while the nodes bill, because a CLI that hangs here would hold them until their deadline.
  # shellcheck disable=SC2046 # one argument per instance ID
  why="$(paid_phase spot-check $(($(phase_mono) + SESSION_CALL)) aws ec2 describe-instances --region "$REGION" --instance-ids $(sort -u "$GPU_INSTANCES_FILE") \
    --query 'Reservations[].Instances[?StateReason.Code==`Server.SpotInstanceTermination`].InstanceId' --output text 2>&1)"
  [[ -z "${why//[[:space:]]/}" || "$why" == None ]] || bad "sched: a Spot node was taken back during the run, or could not be asked about: ${why:0:200}"
}
