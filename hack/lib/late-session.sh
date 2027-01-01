# shellcheck shell=bash
# Variables shared with the session that sources this look unused to single-file analysis.
# shellcheck disable=SC2034
# STUDY=late of hack/eks-gitops-session.sh: when a second engine comes too late for a burst, on two g5.xlarge on Spot (issue 1125).
# Registration: docs/superpowers/specs/2026-12-26-late-autoscaling-design.md
#
# The session holds only the calls; what they do is here, so that hack/test/check-late-session.sh can run it against stubs.
# It uses the session's die, log, ok and bad, its lease and deadlines, and the training session's gates and scale-down.
#
#   LATE_CONFIRM     2xg5.xlarge: SESSION_CONFIRM says that money may be spent, and this says on what
#   LATE_MAX_PRICE   lowers the registered ceiling of a node's hour, and never raises it
#   LATE_COST_CAP    lowers the registered ceiling of the session's bounded cost, and never raises it

# Through the NAT gateway at $0.059 a GB: the 9.11 GB image on two first nodes and three new ones, the 6.17 GB of weights on those five
# and for three starts without them, and 3 GB of small images.
LATE_NAT_GB=98
# The control plane, two t3.large and the NAT gateway: 0.10 + 2 x 0.104 + 0.059 dollars an hour.
LATE_CLUSTER_HOUR=0.367
# The runner's own bound on the objects it works on, OBJECT_WAIT_S in run.sh.
LATE_OBJECT_BOUND=300
# What the runner needs from the commit: itself, the workload it shares with the observe study, and the source of its sender.
# deploy_launch_gate holds the operator and the gateway to the same commit's source, so the two fixes the study rests on are in both.
LATE_SOURCE=(hack/autoscale-late hack/lib/argo-auto.sh experiments/a10g-capacity/kit experiments/gateway-sustained-capacity go.mod go.sum api cmd internal)

# late_below VALUE CEILING: a plain positive number no greater than CEILING.
late_below() { awk -v p="$1" -v c="$2" 'BEGIN { exit !(p ~ /^[0-9]+(\.[0-9]+)?$/ && p + 0 > 0 && p + 0 <= c + 0) }'; }

# late_settings: the budgets and the ceilings, from cells.py's own times.
late_settings() {
  local plan
  LATE_TYPE=g5.xlarge LATE_PRICE_CEILING=0.68 LATE_CAP=25
  # The pool study's engines took 136 and 140 s on EKS from their first log line until they served, 39 s of it a download.
  # So about 125 s is expected from a burst with the model on the disk, and the budget holds the cells of 150.
  plan="$(python3 -B hack/autoscale-late/cells.py time 150 2>&1)" && [[ "$plan" =~ ^[0-9]+\ [0-9]+$ ]] || {
    echo "could not read the cells' times: ${plan:0:200}"
    return 1
  }
  # The first two engines' image and weights, the calibration, the drain check and the score come beside the starts and the cells.
  LATE_RUN_BUDGET=$((1800 + 600 + ${plan% *} + ${plan#* } + 900 + 300))
  LATE_GPU_BUDGET=$((WAIT_GPU_NODE + WAIT_GPU_PLUGIN + LATE_RUN_BUDGET + WAIT_GPU_GONE + SESSION_SCALE_DOWN_EXTRA))
  # Five minutes more for the calls between the bounded phases.
  LATE_GPU_MIN=$(((LATE_GPU_BUDGET + 59) / 60 + 5))
  # What Argo CD and the operator may still owe after the baseline, each with its own bound and before a GPU is bought:
  # the pinned build, serve-sync, serve-rehearse and its request, then in prepare the objects, the client Pod and the gateway's route.
  LATE_WAIT_BUDGET=$((DEPLOY_SYNC_WAIT + 2 * ${WAIT_SERVE_SYNC:-300} + ${WAIT_SERVE_CHARGED:-330} + 120 + LATE_OBJECT_BOUND + 60 + 120))
  # An hour for the build, the baseline and the destroy, as the other studies allow, and ten minutes between the two clocks.
  LATE_MIN_TTL=$((LATE_GPU_MIN + 70 + (LATE_WAIT_BUDGET + 59) / 60))
}

# late_cost NODE_PRICE GPU_MINUTES CLUSTER_MINUTES: the session's dollars.
late_cost() {
  awk -v p="$1" -v g="$2" -v c="$3" -v h="$LATE_CLUSTER_HOUR" -v gb="$LATE_NAT_GB" 'BEGIN { printf "%.2f\n", 2 * p * g / 60 + h * c / 60 + gb * 0.059 }'
}

# late_expected_minutes: the GPU minutes when an engine starts in 125 s and every wait is as long as earlier sessions took.
# Six minutes to join, ten for the first image and weights, five for the calibration, six for the drain check and six to scale down.
late_expected_minutes() { python3 -B hack/autoscale-late/cells.py time 125 | awk '{ print int(($1 + $2 + 59) / 60) + 33 }'; }

# late_money WHEN: the price now and the quota's room now, each refusing what it cannot read.
late_money() {
  local price quota vcpu
  price="$(train_spot_price_gate "$REGION" "$LATE_TYPE" "$LATE_MAX_PRICE")" || { echo "$price"; return 1; }
  vcpu="$(aws ec2 describe-instance-types --region "$REGION" --instance-types "$LATE_TYPE" \
    --query 'InstanceTypes[0].VCpuInfo.DefaultVCpus' --output text 2>&1)"
  [[ "$vcpu" =~ ^[1-9][0-9]*$ ]] || { echo "could not read $LATE_TYPE's default vCPU: ${vcpu:0:200}"; return 1; }
  quota="$(train_spot_quota_gate "$REGION" $((vcpu * 2)))" || { echo "$quota"; return 1; }
  printf '%s: %s; %s\n' "$1" "$price" "$quota" | tee -a "$EXDIR/late-price.txt"
}

# late_gates: everything that can refuse before the cluster is built; it ends the session through die.
late_gates() {
  local why v head src="$EXDIR/late-source" t total
  # Asked here as well as in the session, so that no other script can reach a purchase by sourcing this file.
  [[ "${SESSION_CONFIRM:-}" == "yes" ]] || die "SESSION_CONFIRM=yes is required; this spends money"
  why="$(late_settings)" || die "STUDY=late: $why"
  # Called again in this shell, because the substitution above kept what it set.
  late_settings
  [[ "${LATE_CONFIRM:-}" == 2xg5.xlarge ]] ||
    die "STUDY=late needs LATE_CONFIRM=2xg5.xlarge, which names the two Spot nodes it buys; it is '${LATE_CONFIRM:-}'"
  [[ -z "${SERVE:-}${TRAIN:-}" ]] || die "STUDY=late with SERVE or TRAIN would buy GPUs twice under one deadline; run one"
  [[ "${KEEP_UP:-}" != yes ]] || die "STUDY=late refuses KEEP_UP=yes: a cluster left up is one a later session would find"
  # Settings of the kind rehearsal replace the engine, shorten the study or skip its checks, and a paid run with one would be no result.
  for v in LATE_REHEARSAL LATE_REHEARSAL_REPS LATE_ENGINE LATE_CLIENT_IMAGE LATE_ENGINE_WAIT_S LATE_OBJECT_WAIT_S LATE_SIGNAL_WAIT_S LATE_NODES; do
    [[ -z "${!v:-}" ]] || die "STUDY=late refuses $v: it belongs to the kind rehearsal, not to a paid run"
  done
  # Read by other modes, so one set here would look obeyed and would not be.
  for v in MAX_SPOT_PRICE_SET GPUCASE_INSTANCE_TYPE TRAIN_MAX_PRICE_SET; do
    [[ -z "${!v:-}" ]] || die "STUDY=late does not read ${v%_SET}; its price ceiling is LATE_MAX_PRICE and its type is g5.xlarge"
  done
  LATE_MAX_PRICE="${LATE_MAX_PRICE:-$LATE_PRICE_CEILING}"
  late_below "$LATE_MAX_PRICE" "$LATE_PRICE_CEILING" ||
    die "STUDY=late registered at most \$$LATE_PRICE_CEILING an hour for a $LATE_TYPE; LATE_MAX_PRICE='$LATE_MAX_PRICE' is not a lower price"
  LATE_COST_CAP="${LATE_COST_CAP:-$LATE_CAP}"
  late_below "$LATE_COST_CAP" "$LATE_CAP" || die "STUDY=late registered a cap of \$$LATE_CAP; LATE_COST_CAP='$LATE_COST_CAP' is not a lower one"
  ((TTL_MINUTES >= LATE_MIN_TTL)) || die "STUDY=late needs TTL_MINUTES of at least $LATE_MIN_TTL for its waits; it is $TTL_MINUTES"
  total="$(late_cost "$LATE_MAX_PRICE" "$LATE_GPU_MIN" $((TTL_MINUTES + KILL_DESTROY_MINUTES)))"
  late_below "$total" "$LATE_COST_CAP" ||
    die "STUDY=late: every deadline at the ceiling costs \$$total, above the cap of \$$LATE_COST_CAP; lower TTL_MINUTES or LATE_MAX_PRICE"
  log "STUDY=late: 2 x $LATE_TYPE on Spot for at most $LATE_GPU_MIN min; bounded cost \$$total, cap \$$LATE_COST_CAP; about $(late_expected_minutes) min of GPUs are expected"
  for t in python3 git timeout pkill gh go tar; do
    command -v "$t" >/dev/null 2>&1 || die "STUDY=late needs $t"
  done
  for v in late late-source gpu-instances.txt; do
    [[ ! -e "$EXDIR/$v" ]] || die "STUDY=late needs an EXDIR without an earlier attempt: $EXDIR/$v exists"
  done
  why="$(git status --porcelain -- . 2>&1)" || die "STUDY=late could not read the tree: ${why:0:200}"
  [[ -z "$why" ]] || die "STUDY=late: the working tree has uncommitted changes, and the study runs only a commit"
  # Argo CD runs the operator, the gateway and the CRDs from origin's deploy branch, not from this checkout.
  # An operator or a gateway without this commit's fixes would cut streams and feed one engine, and the study would measure that.
  # shellcheck source=hack/lib/deploy-pin.sh
  . hack/lib/deploy-pin.sh || die "could not source hack/lib/deploy-pin.sh"
  why="$(deploy_launch_gate HEAD)" || die "STUDY=late: $why; nothing is bought"
  log "STUDY=late: $why"
  # Kept, so that the session waits for the cluster to run this commit and prepare refuses any other image.
  DEPLOY_GATED_SHA="$(sed -nE 's/^the deploy branch at ([0-9a-f]{40}) deploys .*/\1/p' <<<"$why")"
  [[ -n "$DEPLOY_GATED_SHA" ]] || die "STUDY=late: the launch gate passed but named no deploy commit: $why"
  LATE_OPERATOR_IMAGE="$(git show "$DEPLOY_GATED_SHA:$DEPLOY_PIN_OPERATOR_FILE" | deploy_pin_read)" || die "STUDY=late could not read the operator's image at $DEPLOY_GATED_SHA"
  LATE_GATEWAY_IMAGE="$(git show "$DEPLOY_GATED_SHA:$DEPLOY_PIN_GATEWAY_FILE" | deploy_pin_read)" || die "STUDY=late could not read the gateway's image at $DEPLOY_GATED_SHA"
  # shellcheck source=hack/lib/train-session.sh
  . hack/lib/train-session.sh || die "could not source hack/lib/train-session.sh"
  # shellcheck source=hack/lib/restart-session.sh
  . hack/lib/restart-session.sh || die "could not source hack/lib/restart-session.sh"
  why="$(restart_credential_refusal $((TTL_MINUTES + KILL_DESTROY_MINUTES)))" || die "STUDY=late: $why"
  log "$why"
  CREDENTIAL_PIN=yes
  why="$(train_require_new_cluster "$CLUSTER" "$REGION" "${KEEP_UP:-}")" || die "$why"
  why="$(late_money before-build)" || die "STUDY=late: $why; nothing is bought"
  log "STUDY=late: $why"
  # The GPUs are held for hours, and a checkout changed meanwhile would run other files under the recorded commit's name.
  head="$(git rev-parse HEAD)" || die "STUDY=late could not read HEAD"
  mkdir -p "$src"
  git archive "$head" "${LATE_SOURCE[@]}" | tar -x -C "$src" || die "STUDY=late could not stage its source from $head"
  LATE_COMMIT="$head"
  # Passed to every apply and destroy of the cluster root, the watchdog's included, so each plans the same groups.
  TF_TRAIN_VARS="-var=cpu_node_count=2 -var=gpu_node_instance_type=$LATE_TYPE -var=gpu_max_nodes=2 -var=gpu_capacity_type=SPOT"
  # train_down releases the group these name.
  TRAIN_GROUP=gpu
  TRAIN_INSTANCE_TYPE="$LATE_TYPE"
  log "terraform variables for every apply and destroy: $TF_TRAIN_VARS"
}

# late_runner STEP DEADLINE SECONDS: the pinned runner's step, ended after SECONDS.
late_runner() {
  timeout -k 10 "$3" env CONTEXT="$CLUSTER" OUT="$EXDIR/late" LATE_COMMIT="$LATE_COMMIT" DEADLINE="$2" REGION="$REGION" NODE_GROUP="$TRAIN_GROUP" \
    OPERATOR_IMAGE="$LATE_OPERATOR_IMAGE" GATEWAY_IMAGE="$LATE_GATEWAY_IMAGE" GPU_INSTANCES_FILE="$GPU_INSTANCES_FILE" LATE_NODES="$EXDIR/late-source/hack/autoscale-late/eks-nodes.sh" bash "$EXDIR/late-source/hack/autoscale-late/run.sh" "$1"
}

# late_run: buys the two nodes and runs the study on them; the caller releases them through train_down whatever this returns.
# It runs as a condition, which switches errexit off inside it, so every step's status is read by hand.
late_run() {
  local why ids left_min run_dl
  [[ "${SESSION_CONFIRM:-}" == "yes" ]] || { bad "late: SESSION_CONFIRM=yes is required; nothing is bought"; return 1; }
  # What needs no GPU is shown first, because each of these found after the purchase would be paid for.
  # Its waits are the objects, the engine's removal, the operator, the quota and the client, 300 s each, the rendered engine and the client Pod, 60 s each,
  # the gateway's route, 120 s, and five minutes for the build of the sender and the single calls.
  late_runner prepare 0 2040 >>"$EXDIR/session.log" 2>&1 || {
    bad "late: the cluster could not be prepared, so no GPU is bought: $(cat "$EXDIR/late/STOPPED" 2>/dev/null || echo 'no reason recorded')"
    return 1
  }
  ok "late: the cluster holds what the study works on, the operator renders the engine the study needs, and the server took every arm, without a GPU"
  why="$(late_money purchase)" || { bad "late: $why; nothing is bought"; return 1; }
  ok "late: $why"
  why="$(phase_supervisor_ready)" || { bad "K1: $why; no node is bought without it"; return 1; }
  # The AWS deadline fires before the laptop's watchdog, and it is the one the cost check priced.
  left_min=$(((KILL_AT - $(date +%s)) / 60))
  if ((left_min - 10 < LATE_GPU_MIN)); then
    bad "late: the watchdog fires in ${left_min} min and the GPUs need $LATE_GPU_MIN and ten to spare; raise TTL_MINUTES"
    return 1
  fi
  # A recommendation to move would replace a node in the middle of a cell (hack/lib/capacity-rebalance.sh).
  # shellcheck source=hack/lib/capacity-rebalance.sh
  . hack/lib/capacity-rebalance.sh
  why="$(rebalance_off "$CLUSTER" "$TRAIN_GROUP" "$EXDIR/capacity-rebalance.txt")" || { bad "late: $why; nothing is bought"; return 1; }
  ok "$why"
  TTL_ROLE_ARN="${TTL_ROLE_ARN:-$(ttl_role_from_state)}"
  export TTL_ROLE_ARN
  # shellcheck source=hack/lib/gpu-ttl.sh
  . hack/lib/gpu-ttl.sh
  if ! ttl_arm "$CLUSTER" "$TRAIN_GROUP" "$LATE_GPU_MIN" 2>>"$EXDIR/session.log"; then
    bad "could not register the GPU deadline; no node is bought without one"
    return 1
  fi
  # Marked before the lease is asked: the schedule exists from this line on, whatever fails next.
  GPU_ARMED=1
  printf '%s\n' "$TTL_SCHEDULE_NAME" >"$GPU_TTL_FILE" || { bad "could not record the GPU deadline's name"; return 1; }
  GPU_DEADLINE=$(($(date +%s) + LATE_GPU_MIN * 60))
  if ! lease_set_gpu "$LEASE_KEY" "$REGION" "$GPU_DEADLINE" "$TRAIN_GROUP" 2>>"$EXDIR/session.log"; then
    bad "could not add the GPU deadline to the session lease; no node is bought without it"
    return 1
  fi
  ok "GPU deadline armed for $LATE_GPU_MIN min: $TTL_SCHEDULE_NAME"
  : >>"$GPU_INSTANCES_FILE" || { bad "could not make the instance record; no node is bought without it"; return 1; }
  log "scaling $TRAIN_GROUP to 2 -- the nodes start billing here"
  # Marked before the call: an answer lost after AWS accepted it would otherwise leave nothing to scale back down.
  SCALED_UP=1
  paid_phase scale-up $(($(phase_mono) + SESSION_CALL)) aws eks update-nodegroup-config --cluster-name "$CLUSTER" --nodegroup-name "$TRAIN_GROUP" \
    --scaling-config "minSize=0,maxSize=2,desiredSize=2" >>"$EXDIR/session.log" 2>&1 || { bad "could not scale $TRAIN_GROUP up"; return 1; }
  # S0: both nodes Ready with exactly their GPUs and a Ready plugin, or the nodes are released at once.
  run_dl=$(($(phase_mono) + WAIT_GPU_NODE + WAIT_GPU_PLUGIN))
  ids="$(paid_phase s0 "$run_dl" with_kubectl_by "$run_dl" train_qualify_nodes "$CLUSTER" "$TRAIN_GROUP" 2 $((WAIT_GPU_NODE + WAIT_GPU_PLUGIN)) 1)" || {
    bad "S0: $ids; nothing is measured and the nodes are released now"
    return 1
  }
  awk '{print $2}' <<<"$ids" >>"$GPU_INSTANCES_FILE"
  ok "S0: two nodes, each with one GPU and a Ready plugin"
  # The run ends a scale-down before GPU_DEADLINE, so this session releases the nodes and the deadline does not have to.
  run_dl=$(($(phase_mono) + LATE_RUN_BUDGET))
  if paid_phase late "$run_dl" late_runner run $(($(date +%s) + LATE_RUN_BUDGET - 300)) "$LATE_RUN_BUDGET" >>"$EXDIR/session.log" 2>&1; then
    ok "late: $(grep -c ': holds:' "$EXDIR/late/verdict.txt") predictions held and $(grep -c ': REFUTED:' "$EXDIR/late/verdict.txt") were refuted"
  else
    bad "late stopped: $(cat "$EXDIR/late/STOPPED" 2>/dev/null || echo 'at its deadline'); the cells written are kept"
  fi
  # The study asks before each measurement and refuses its own verdict, so this names the cause for the session's record.
  # A reclaimed Spot node is named as such whatever the study said, and is never replaced On-Demand.
  # Bounded like every call while the nodes bill, because a CLI that hangs here would hold them until their deadline.
  why="$(paid_phase spot-check $(($(phase_mono) + SESSION_CALL)) aws ec2 describe-instances --region "$REGION" --filters "Name=instance-id,Values=$(sort -u "$GPU_INSTANCES_FILE" | paste -sd,)" \
    --query 'Reservations[].Instances[?StateReason.Code==`Server.SpotInstanceTermination`].InstanceId' --output text 2>&1)" || { bad "late: whether a Spot node was taken back could not be asked: ${why:0:200}"; return 1; }
  [[ -z "${why//[[:space:]]/}" || "$why" == None ]] || bad "late: a Spot node was taken back during the run: ${why:0:200}"
}
