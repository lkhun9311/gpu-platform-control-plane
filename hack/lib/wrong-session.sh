# shellcheck shell=bash
# Variables shared with the session that sources this look unused to single-file analysis.
# shellcheck disable=SC2034
# STUDY=wronganswers of hack/eks-gitops-session.sh: what clients receive from a rollout that serves the wrong model (issue 1128).
# Registration: docs/superpowers/specs/2026-12-27-wrong-answers-registration.md
#
# The session holds only the calls; what they do is here, so that hack/test/check-wrong-session.sh can run it against stubs.
# It uses the session's die, log, ok and bad, its lease and deadlines, and the training session's gates and scale-down.
#
#   WRONG_CONFIRM    2xg5.xlarge-spot or 2xg5.xlarge-ondemand: SESSION_CONFIRM says that money may be spent, and this says on what and how it is bought
#   WRONG_MAX_PRICE  lowers the registered ceiling of a node's hour, and never raises it
#   WRONG_COST_CAP   lowers the registered ceiling of the session's bounded cost, and never raises it

# Through the NAT gateway at $0.059 a GB: the 9.11 GB image on two nodes, 7 downloads of 3.09 GB and 7 of 0.99 GB, and 4 GB of small images.
WRONG_NAT_GB=51
# The control plane, two t3.large and the NAT gateway: 0.10 + 2 x 0.104 + 0.059 dollars an hour.
WRONG_CLUSTER_HOUR=0.367
# The preparation's own waits: the objects 300 s, the tenant's bundle 60, the engine's removal 330, the quota 300, the client's build 600, the control API 60,
# its two rollouts, the client Pod and the gateway 330 each, the release step's limit and right 240 and the question whether they hold 110, the engine and its rendering 180, the stream 120, the route 180, and five minutes for single calls.
WRONG_PREPARE_BOUND=4100
# The build of the control API's image and its push.
WRONG_IMAGE_BOUND=1200
# What the runner needs from the commit: itself, the two libraries it sources, the release step with its rights, the tenant's bundle and the control API with its client.
WRONG_SOURCE=(hack/wrong-answers hack/model-release/contain.py hack/model-release/install-containment.sh config/release-containment config/tenants/serve-a hack/lib/grpc-tls.sh hack/lib/kube-token-issuer.sh services/control-api)

# wrong_below VALUE CEILING: a plain positive number no greater than CEILING.
wrong_below() { awk -v p="$1" -v c="$2" 'BEGIN { exit !(p ~ /^[0-9]+(\.[0-9]+)?$/ && p + 0 > 0 && p + 0 <= c + 0) }'; }

# wrong_settings: the budgets and the ceilings, from cells.py's own bounds.
wrong_settings() {
  local plan
  # Each way of buying has its own ceiling and cap, so an approval of one never covers the price of the other.
  WRONG_TYPE=g5.xlarge
  case "${WRONG_CONFIRM:-}" in
    "2x$WRONG_TYPE-spot") WRONG_CAPACITY=SPOT WRONG_PRICE_CEILING=0.75 WRONG_CAP=14 ;;
    "2x$WRONG_TYPE-ondemand") WRONG_CAPACITY=ON_DEMAND WRONG_PRICE_CEILING=1.24 WRONG_CAP=19 ;;
    *)
      echo "needs WRONG_CONFIRM=2x$WRONG_TYPE-spot or 2x$WRONG_TYPE-ondemand, which names the two nodes and how they are bought; it is '${WRONG_CONFIRM:-}'"
      return 1
      ;;
  esac
  plan="$(python3 -B hack/wrong-answers/cells.py budget 2>&1)" && [[ "$plan" =~ ^[0-9]+\ [0-9]+$ ]] || {
    echo "could not read the cells' bounds: ${plan:0:200}"
    return 1
  }
  # The runner's own calls before its first wait come beside the cells.
  WRONG_RUN_BUDGET=$((${plan% *} + 420))
  WRONG_EXPECTED_S="${plan#* }"
  WRONG_GPU_BUDGET=$((WAIT_GPU_NODE + WAIT_GPU_PLUGIN + WRONG_RUN_BUDGET + WAIT_GPU_GONE + SESSION_SCALE_DOWN_EXTRA))
  # Five minutes more for the calls between the bounded phases.
  WRONG_GPU_MIN=$(((WRONG_GPU_BUDGET + 59) / 60 + 5))
  # What Argo CD and the operator may still owe after the baseline, each with its own bound and before a GPU is bought.
  WRONG_WAIT_BUDGET=$((DEPLOY_SYNC_WAIT + 2 * ${WAIT_SERVE_SYNC:-300} + ${WAIT_SERVE_CHARGED:-330} + 120 + WRONG_IMAGE_BOUND + WRONG_PREPARE_BOUND))
  # An hour for the build, the baseline and the destroy, as the other studies allow, and ten minutes between the two clocks.
  WRONG_MIN_TTL=$((WRONG_GPU_MIN + 70 + (WRONG_WAIT_BUDGET + 59) / 60))
}

# wrong_cost NODE_PRICE GPU_MINUTES CLUSTER_MINUTES: the session's dollars.
wrong_cost() {
  awk -v p="$1" -v g="$2" -v c="$3" -v h="$WRONG_CLUSTER_HOUR" -v gb="$WRONG_NAT_GB" 'BEGIN { printf "%.2f\n", 2 * p * g / 60 + h * c / 60 + gb * 0.059 }'
}
# Six minutes to join and six to scale down, as earlier sessions took.
wrong_expected_minutes() { echo $(((WRONG_EXPECTED_S + 59) / 60 + 12)); }

# wrong_money WHEN: the price now and the quota's room now, each refusing what it cannot read.
wrong_money() {
  local price quota vcpu
  if [[ "$WRONG_CAPACITY" == SPOT ]]; then
    price="$(train_spot_price_gate "$REGION" "$WRONG_TYPE" "$WRONG_MAX_PRICE")" || { echo "$price"; return 1; }
  else
    price="$(train_price_gate "$REGION" "$WRONG_TYPE" "$WRONG_MAX_PRICE")" || { echo "$price"; return 1; }
  fi
  vcpu="$(aws ec2 describe-instance-types --region "$REGION" --instance-types "$WRONG_TYPE" \
    --query 'InstanceTypes[0].VCpuInfo.DefaultVCpus' --output text 2>&1)"
  [[ "$vcpu" =~ ^[1-9][0-9]*$ ]] || { echo "could not read $WRONG_TYPE's default vCPU: ${vcpu:0:200}"; return 1; }
  if [[ "$WRONG_CAPACITY" == SPOT ]]; then
    quota="$(train_spot_quota_gate "$REGION" $((vcpu * 2)))" || { echo "$quota"; return 1; }
  else
    quota="$(train_quota_gate "$REGION" $((vcpu * 2)))" || { echo "$quota"; return 1; }
  fi
  printf '%s: %s; %s\n' "$1" "$price" "$quota" | tee -a "$EXDIR/wrong-price.txt"
}

# wrong_gates: everything that can refuse before the cluster is built; it ends the session through die.
wrong_gates() {
  local why v head src="$EXDIR/wrong-source" t total
  # Asked here as well as in the session, so that no other script can reach a purchase by sourcing this file.
  [[ "${SESSION_CONFIRM:-}" == "yes" ]] || die "SESSION_CONFIRM=yes is required; this spends money"
  why="$(wrong_settings)" || die "STUDY=wronganswers: $why"
  # Called again in this shell, because the substitution above kept what it set.
  wrong_settings
  [[ -z "${SERVE:-}${TRAIN:-}" ]] || die "STUDY=wronganswers with SERVE or TRAIN would buy GPUs twice under one deadline; run one"
  [[ "${KEEP_UP:-}" != yes ]] || die "STUDY=wronganswers refuses KEEP_UP=yes: a cluster left up is one a later session would find"
  for v in WRONG_REHEARSAL WRONG_REHEARSAL_REPS WRONG_STUB_IMAGE WRONG_CLIENT_IMAGE; do
    [[ -z "${!v:-}" ]] || die "STUDY=wronganswers refuses $v: it belongs to the kind rehearsal, not to a paid run"
  done
  # Read by other modes, so one set here would look obeyed and would not be.
  for v in MAX_SPOT_PRICE_SET GPUCASE_INSTANCE_TYPE TRAIN_MAX_PRICE_SET; do
    [[ -z "${!v:-}" ]] || die "STUDY=wronganswers does not read ${v%_SET}; its price ceiling is WRONG_MAX_PRICE and its type is g5.xlarge"
  done
  WRONG_MAX_PRICE="${WRONG_MAX_PRICE:-$WRONG_PRICE_CEILING}"
  wrong_below "$WRONG_MAX_PRICE" "$WRONG_PRICE_CEILING" ||
    die "STUDY=wronganswers registered at most \$$WRONG_PRICE_CEILING an hour for a $WRONG_TYPE; WRONG_MAX_PRICE='$WRONG_MAX_PRICE' is not a lower price"
  WRONG_COST_CAP="${WRONG_COST_CAP:-$WRONG_CAP}"
  wrong_below "$WRONG_COST_CAP" "$WRONG_CAP" || die "STUDY=wronganswers registered a cap of \$$WRONG_CAP; WRONG_COST_CAP='$WRONG_COST_CAP' is not a lower one"
  ((TTL_MINUTES >= WRONG_MIN_TTL)) || die "STUDY=wronganswers needs TTL_MINUTES of at least $WRONG_MIN_TTL for its waits; it is $TTL_MINUTES"
  total="$(wrong_cost "$WRONG_MAX_PRICE" "$WRONG_GPU_MIN" $((TTL_MINUTES + KILL_DESTROY_MINUTES)))"
  wrong_below "$total" "$WRONG_COST_CAP" ||
    die "STUDY=wronganswers: every deadline at the ceiling costs \$$total, above the cap of \$$WRONG_COST_CAP; lower TTL_MINUTES or WRONG_MAX_PRICE"
  log "STUDY=wronganswers: 2 x $WRONG_TYPE as $WRONG_CAPACITY for at most $WRONG_GPU_MIN min; bounded cost \$$total, cap \$$WRONG_COST_CAP; about $(wrong_expected_minutes) min of GPUs are expected"
  for t in python3 git timeout gh java docker jq openssl tar; do
    command -v "$t" >/dev/null 2>&1 || die "STUDY=wronganswers needs $t"
  done
  for v in wrong wrong-source gpu-instances.txt; do
    [[ ! -e "$EXDIR/$v" ]] || die "STUDY=wronganswers needs an EXDIR without an earlier attempt: $EXDIR/$v exists"
  done
  why="$(git status --porcelain -- . 2>&1)" || die "STUDY=wronganswers could not read the tree: ${why:0:200}"
  [[ -z "$why" ]] || die "STUDY=wronganswers: the working tree has uncommitted changes, and the study runs only a commit"
  # Argo CD runs the gateway from origin's deploy branch, and one without the served-revision route would leave the check unverified.
  # shellcheck source=hack/lib/deploy-pin.sh
  . hack/lib/deploy-pin.sh || die "could not source hack/lib/deploy-pin.sh"
  why="$(deploy_launch_gate HEAD)" || die "STUDY=wronganswers: $why; nothing is bought"
  log "STUDY=wronganswers: $why"
  # Kept, so that the session waits for the cluster to run this commit.
  DEPLOY_GATED_SHA="$(sed -nE 's/^the deploy branch at ([0-9a-f]{40}) deploys .*/\1/p' <<<"$why")"
  [[ -n "$DEPLOY_GATED_SHA" ]] || die "STUDY=wronganswers: the launch gate passed but named no deploy commit: $why"
  # shellcheck source=hack/lib/train-session.sh
  . hack/lib/train-session.sh || die "could not source hack/lib/train-session.sh"
  # shellcheck source=hack/lib/restart-session.sh
  . hack/lib/restart-session.sh || die "could not source hack/lib/restart-session.sh"
  why="$(restart_credential_refusal $((TTL_MINUTES + KILL_DESTROY_MINUTES)))" || die "STUDY=wronganswers: $why"
  log "$why"
  CREDENTIAL_PIN=yes
  why="$(train_require_new_cluster "$CLUSTER" "$REGION" "${KEEP_UP:-}")" || die "$why"
  why="$(wrong_money before-build)" || die "STUDY=wronganswers: $why; nothing is bought"
  log "STUDY=wronganswers: $why"
  # The GPUs are held for hours, and a checkout changed meanwhile would run other files under the recorded commit's name.
  head="$(git rev-parse HEAD)" || die "STUDY=wronganswers could not read HEAD"
  mkdir -p "$src"
  git archive "$head" "${WRONG_SOURCE[@]}" | tar -x -C "$src" || die "STUDY=wronganswers could not stage its source from $head"
  WRONG_COMMIT="$head"
  # Passed to every apply and destroy of the cluster root, the watchdog's included, so each plans the same groups.
  TF_TRAIN_VARS="-var=cpu_node_count=2 -var=gpu_node_instance_type=$WRONG_TYPE -var=gpu_max_nodes=2 -var=gpu_capacity_type=$WRONG_CAPACITY"
  # train_down releases the group these name.
  TRAIN_GROUP=gpu
  TRAIN_INSTANCE_TYPE="$WRONG_TYPE"
  log "terraform variables for every apply and destroy: $TF_TRAIN_VARS"
}

# wrong_image: builds the control API from the pinned source and prints its reference by digest; it is the one image GitOps does not deploy.
wrong_image() {
  local registry="$LAB_ACCOUNT.dkr.ecr.$REGION.amazonaws.com" repository=gpu-platform-e2e/control-api tag digest src="$EXDIR/wrong-source/services/control-api"
  tag="wrong-${WRONG_COMMIT:0:12}-$(date +%s)"
  (cd "$src" && timeout 600 ./gradlew bootJar --max-workers=4 --console=plain) >&2 || { echo "the control API did not build"; return 1; }
  aws ecr get-login-password --region "$REGION" | docker login --username AWS --password-stdin "$registry" >&2 || { echo "docker could not log in to the registry"; return 1; }
  timeout 300 docker build --platform linux/amd64 -t "$registry/$repository:$tag" "$src" >&2 || { echo "the control API's image did not build"; return 1; }
  timeout 300 docker push "$registry/$repository:$tag" >&2 || { echo "the control API's image could not be pushed"; return 1; }
  digest="$(aws ecr describe-images --region "$REGION" --repository-name "$repository" --image-ids imageTag="$tag" --query 'imageDetails[0].imageDigest' --output text)"
  [[ "$digest" =~ ^sha256:[0-9a-f]{64}$ ]] || { echo "the registry gave no digest for the control API"; return 1; }
  echo "$registry/$repository@$digest"
}

# wrong_runner STEP DEADLINE SECONDS: the pinned runner's step, ended after SECONDS.
wrong_runner() {
  timeout -k 10 "$3" env TARGET=eks CONTEXT="$CLUSTER" OUT="$EXDIR/wrong" PINNED_COMMIT="$WRONG_COMMIT" DEADLINE="$2" \
    CONTROL_API_IMAGE="$WRONG_API_IMAGE" GPU_NODES="${WRONG_NODES:-}" bash "$EXDIR/wrong-source/hack/wrong-answers/run.sh" "$1"
}

# wrong_node_uids NODE NODE: their UIDs, sorted and joined by a comma, or a reason.
wrong_node_uids() {
  local got
  got="$(timeout -k 5 25 kubectl --context "$CLUSTER" --request-timeout=20s get nodes "$@" -o jsonpath='{range .items[*]}{.metadata.uid}{"\n"}{end}' 2>&1)" || { echo "the qualified nodes could not be read: ${got:0:200}"; return 1; }
  got="$(sort -u <<<"$got" | paste -sd,)"
  [[ "$got" =~ ^[0-9a-f-]+,[0-9a-f-]+$ ]] || { echo "the two qualified nodes gave '${got:0:200}' and not two UIDs"; return 1; }
  echo "$got"
}

# wrong_run: buys the two nodes and runs the study on them; the caller releases them through train_down whatever this returns.
# It runs as a condition, which switches errexit off inside it, so every step's status is read by hand.
wrong_run() {
  local why ids left_min run_dl
  [[ "${SESSION_CONFIRM:-}" == "yes" ]] || { bad "wronganswers: SESSION_CONFIRM=yes is required; nothing is bought"; return 1; }
  WRONG_API_IMAGE="$(wrong_image 2>>"$EXDIR/session.log")" || { bad "wronganswers: ${WRONG_API_IMAGE:-the image of the control API failed}, so no GPU is bought"; return 1; }
  # What needs no GPU is shown first, because each of these found after the purchase would be paid for.
  wrong_runner prepare 0 "$WRONG_PREPARE_BOUND" >>"$EXDIR/session.log" 2>&1 || {
    bad "wronganswers: the cluster could not be prepared, so no GPU is bought: $(cat "$EXDIR/wrong/STOPPED" 2>/dev/null || echo 'no reason recorded')"
    return 1
  }
  ok "wronganswers: the control API follows the deployment and the gateway routes to it, without a GPU"
  why="$(wrong_money purchase)" || { bad "wronganswers: $why; nothing is bought"; return 1; }
  ok "wronganswers: $why"
  why="$(phase_supervisor_ready)" || { bad "K1: $why; no node is bought without it"; return 1; }
  # The AWS deadline fires before the laptop's watchdog, and it is the one the cost check priced.
  left_min=$(((KILL_AT - $(date +%s)) / 60))
  if ((left_min - 10 < WRONG_GPU_MIN)); then
    bad "wronganswers: the watchdog fires in ${left_min} min and the GPUs need $WRONG_GPU_MIN and ten to spare; raise TTL_MINUTES"
    return 1
  fi
  # A recommendation to move would replace a Spot node in the middle of a cell (hack/lib/capacity-rebalance.sh).
  # On-Demand has nothing to rebalance.
  if [[ "$WRONG_CAPACITY" == SPOT ]]; then
    # shellcheck source=hack/lib/capacity-rebalance.sh
    . hack/lib/capacity-rebalance.sh
    why="$(rebalance_off "$CLUSTER" "$TRAIN_GROUP" "$EXDIR/capacity-rebalance.txt")" || { bad "wronganswers: $why; nothing is bought"; return 1; }
    ok "$why"
  fi
  TTL_ROLE_ARN="${TTL_ROLE_ARN:-$(ttl_role_from_state)}"
  export TTL_ROLE_ARN
  # shellcheck source=hack/lib/gpu-ttl.sh
  . hack/lib/gpu-ttl.sh
  if ! ttl_arm "$CLUSTER" "$TRAIN_GROUP" "$WRONG_GPU_MIN" 2>>"$EXDIR/session.log"; then
    bad "could not register the GPU deadline; no node is bought without one"
    return 1
  fi
  # Marked before the lease is asked: the schedule exists from this line on, whatever fails next.
  GPU_ARMED=1
  printf '%s\n' "$TTL_SCHEDULE_NAME" >"$GPU_TTL_FILE" || { bad "could not record the GPU deadline's name"; return 1; }
  GPU_DEADLINE=$(($(date +%s) + WRONG_GPU_MIN * 60))
  if ! lease_set_gpu "$LEASE_KEY" "$REGION" "$GPU_DEADLINE" "$TRAIN_GROUP" 2>>"$EXDIR/session.log"; then
    bad "could not add the GPU deadline to the session lease; no node is bought without it"
    return 1
  fi
  ok "GPU deadline armed for $WRONG_GPU_MIN min: $TTL_SCHEDULE_NAME"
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
  # A node can be taken back or fail and be replaced within minutes, so the runner holds every cell to these two machines.
  # shellcheck disable=SC2046 # one argument per node
  WRONG_NODES="$(paid_phase node-uids $(($(phase_mono) + SESSION_CALL)) wrong_node_uids $(awk '{print $1}' <<<"$ids"))" || {
    bad "S0: $WRONG_NODES; nothing is measured and the nodes are released now"
    return 1
  }
  ok "S0: two nodes, each with one GPU and a Ready plugin"
  # The run ends a scale-down before GPU_DEADLINE, so this session releases the nodes and the deadline does not have to.
  run_dl=$(($(phase_mono) + WRONG_RUN_BUDGET))
  if paid_phase wronganswers "$run_dl" wrong_runner run $(($(date +%s) + WRONG_RUN_BUDGET)) "$WRONG_RUN_BUDGET" >>"$EXDIR/session.log" 2>&1; then
    ok "wronganswers: $(grep -c '^prediction .: holds:' "$EXDIR/wrong/verdict.txt") predictions held and $(grep -c '^prediction .: refuted:' "$EXDIR/wrong/verdict.txt") were refuted"
  else
    bad "wronganswers stopped: $(cat "$EXDIR/wrong/STOPPED" 2>/dev/null || echo 'at its deadline'); the cells written are kept"
  fi
  # A reclaimed Spot node is named as such whatever the study said, and is never replaced On-Demand.
  # Bounded like every call while the nodes bill, because a CLI that hangs here would hold them until their deadline.
  # shellcheck disable=SC2046 # one argument per instance ID
  why="$(paid_phase spot-check $(($(phase_mono) + SESSION_CALL)) aws ec2 describe-instances --region "$REGION" --instance-ids $(sort -u "$GPU_INSTANCES_FILE") \
    --query 'Reservations[].Instances[?StateReason.Code==`Server.SpotInstanceTermination`].InstanceId' --output text 2>&1)"
  [[ -z "${why//[[:space:]]/}" || "$why" == None ]] || bad "wronganswers: a Spot node was taken back during the run, or could not be asked about: ${why:0:200}"
}
