# shellcheck shell=bash
# The ECR mirror of the large public images: what it must hold, whether it holds it, and what a session got from it.
#
# Sourced by hack/mirror-public-images.sh, which fills the mirror, and by hack/eks-gitops-session.sh, which refuses a
# paid start without it and records what each node pulled.
# infra/aws/cluster/node-mirror.sh is what makes a node use it.
#
# No digest is typed here: every one is read from the file that pins it.

# Where the large images are pinned: every manifest, and the runners that name an image themselves.
# internal/bench's TestTheMirrorCoversEveryPin refuses a pin elsewhere in hack/ that these files do not hold.
# shellcheck disable=SC2034  # read by hack/mirror-public-images.sh
MIRROR_PIN_FILES=(config hack/eks-gitops-session.sh hack/eks-serve/gpu-case/triton.sh)

# mirror_upstreams: the mirrored images as registry/path, from the one list that also makes their repositories.
mirror_upstreams() {
  sed -n '/^variable "mirrored_images"/,/^}/p' infra/aws/bootstrap/variables.tf | grep -oE '"(docker\.io|nvcr\.io)/[^"]+"' | tr -d '"'
}

# mirror_pins PATH...: `registry/path sha256:...` for each mirrored image those files pin by digest, comments aside.
# Docker Hub's host is optional in an image's name, so it is optional here too.
mirror_pins() {
  local up lines
  lines="$(grep -rhE '@sha256:[0-9a-f]{64}' "$@" | grep -vE '^[[:space:]]*#')"
  while read -r up; do
    grep -oE "(^|:-|[^a-z0-9./-])(docker\.io/)?${up#docker.io/}(:[A-Za-z0-9._-]+)?@sha256:[0-9a-f]{64}" <<<"$lines" |
      sed -E "s|.*@|$up |"
  done < <(mirror_upstreams) | sort -u
}

# mirror_tag DIGEST: the tag the mirror keeps an image under.
# The pinned digest often names an index of several platforms and the mirror keeps the amd64 image alone, so the pin is
# kept as the tag.
mirror_tag() { echo "${1/:/-}"; }

# mirror_session_files: the files that pin the large images this session's GPU nodes will pull, one a line.
# Nothing is printed for a session that buys no GPU, and a mode this does not know is an error rather than an empty list.
mirror_session_files() {
  local phase
  case "${TRAIN:-}" in
    "") ;;
    ddp | allreduce) echo hack/eks-gitops-session.sh ;;
    restart) echo hack/lib/restart-session.sh ;;
    *) echo "TRAIN=$TRAIN" >&2; return 1 ;;
  esac
  [[ "${SERVE:-}" != yes && "${BOUNDARY_GPU:-}" != yes ]] || echo config/serving/inferencedeployment.yaml
  case "${STUDY:-}" in
    "" | e2e | kindstudies | holdcap | failover) ;;
    observe) echo hack/eks-serve/observe-study/engine.yaml ;;
    release) echo hack/eks-serve/release-study/releases ;;
    sched) echo hack/sched-policy/gpu/run.sh ;;
    late) echo hack/autoscale-late/engine.yaml ;;
    wronganswers) echo hack/wrong-answers/run.sh ;;
    prefixroute) echo hack/eks-serve/prefix-route-study/engine.yaml.tmpl ;;
    gpucase)
      for phase in ${GPUCASE_PHASES:-}; do
        case "$phase" in
          triton) echo hack/eks-serve/gpu-case/triton.sh ;;
          pool) echo hack/eks-serve/pool-study/study.yaml ;;
          *) echo hack/eks-serve/prefix-route-study/engine.yaml.tmpl ;;
        esac
      done
      ;;
    *) echo "STUDY=$STUDY" >&2; return 1 ;;
  esac
}

# mirror_preflight REGION DIR: 0 when the mirror holds every large image this session will pull, and one line either way.
# Each image's manifest is kept in DIR, because its layer count is what the record afterwards compares with.
mirror_preflight() {
  local region="$1" dir="$2" files pins up digest out missing="" n=0
  files="$(mirror_session_files 2>&1)" || { echo "no one has said which large images $files pulls; add it to mirror_session_files"; return 1; }
  [[ -n "$files" ]] || { echo "this session buys no GPU node, so it pulls no large image"; return 0; }
  # shellcheck disable=SC2086  # one path a word
  pins="$(mirror_pins $files)"
  [[ -n "$(mirror_upstreams)" ]] || { echo "could not read the mirrored images from infra/aws/bootstrap/variables.tf"; return 1; }
  [[ -n "$pins" ]] || { echo "no mirrored image is pinned in $(tr '\n' ' ' <<<"$files"), so which images to ask for is unknown"; return 1; }
  # Every GPU node pulls these two beside the study's own image, whoever applied them.
  # shellcheck disable=SC2086  # one path a word
  pins="$(mirror_pins $files config/nvidia-device-plugin config/dcgm-exporter)"
  # The one large image a caller names itself, which has to be in ECR already.
  if [[ "${TRAIN:-}" == allreduce && ! "${NCCLTESTS_IMAGE:-}" =~ ^[0-9]{12}\.dkr\.ecr\.$region\.amazonaws\.com/ ]]; then
    missing=" NCCLTESTS_IMAGE(not in $region's ECR)"
  fi
  mkdir -p "$dir" || { echo "could not make $dir"; return 1; }
  while read -r up digest; do
    out="$(aws ecr batch-get-image --region "$region" --repository-name "mirror/$up" --image-ids "imageTag=$(mirror_tag "$digest")" \
      --query 'images[0].imageManifest' --output text 2>&1)"
    if grep -q '"layers"' <<<"$out"; then
      printf '%s\n' "$out" >"$dir/${up//\//_}@${digest#sha256:}.json"
      n=$((n + 1))
    else
      missing="$missing $up@${digest:0:19}"
      printf '%s %s: %s\n' "$up" "$digest" "${out:0:300}" >>"$dir/missing.txt"
    fi
  done <<<"$pins"
  [[ -z "$missing" ]] || { echo "not in the ECR mirror:$missing; every GPU node would pull it through the NAT gateway at \$0.059 a GB"; return 1; }
  echo "$n large image(s) of this session are in the ECR mirror"
}

# mirror_nodes CONTEXT FILE: appends each node's instance, zone, group and images to FILE, while the nodes still exist.
mirror_nodes() {
  kubectl --context "$1" --request-timeout=20s get nodes -o json 2>/dev/null | python3 -B hack/lib/node_mirror.py nodes >>"$2"
}

# mirror_nat REGION VPC FILE: records the VPC's NAT gateway and its zone, which are gone once the cluster is.
mirror_nat() {
  local out nat zone
  out="$(aws ec2 describe-nat-gateways --region "$1" --filter "Name=vpc-id,Values=$2" "Name=state,Values=available" \
    --query 'NatGateways[0].[NatGatewayId,SubnetId]' --output text 2>&1)"
  [[ "$out" =~ ^(nat-[0-9a-f]+)[[:space:]]+(subnet-[0-9a-f]+)$ ]] || { echo "could not read the NAT gateway: ${out:0:200}"; return 1; }
  nat="${BASH_REMATCH[1]}"
  zone="$(aws ec2 describe-subnets --region "$1" --subnet-ids "${BASH_REMATCH[2]}" --query 'Subnets[0].AvailabilityZone' --output text 2>/dev/null)" || zone=unknown
  printf '%s %s\n' "$nat" "$zone" >"$3"
}

# mirror_record REGION START DIR: what each node took from the mirror and what crossed the NAT gateway, in DIR.
#
# ECR's own log is the evidence that a layer came from the mirror: containerd says nothing when it does, and a pull that
# fell back looks the same from the cluster.
# CloudTrail keeps those calls without a trail and delivers them in about five minutes, sometimes in fifteen, and CloudWatch keeps the gateway's
# metrics after it is deleted, so this runs last.
# Both can still be partial when the session ends, and a partial answer reads like a whole one.
# So it waits MIRROR_SETTLE_S first, which costs nothing because all that bills is gone by then.
# A call that fails leaves a file that is not JSON, which the reader reports as NO RESULT.
# Its status is dropped, because the session runs under set -e and the other sources would go unread with it.
# START is in seconds.
mirror_record() {
  local region="$1" start end dir="$3" nat="" zone="" m
  end="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
  start="$(date -u -d "@$2" +%Y-%m-%dT%H:%M:%SZ)"
  # Asked before the wait, because EC2 forgets a deleted gateway after about an hour.
  if [[ -s "$dir/nat.txt" ]] && read -r nat zone <"$dir/nat.txt"; then
    timeout 60 aws ec2 describe-nat-gateways --region "$region" --nat-gateway-ids "$nat" \
      --query 'NatGateways[0].[CreateTime,DeleteTime]' --output json >"$dir/nat-life.json" 2>"$dir/nat-life.err" || true
  fi
  if [[ -s "$dir/nodes.jsonl" || -s "$dir/nat.txt" ]]; then
    echo "waiting ${MIRROR_SETTLE_S:-900} s for the last ECR events and NAT gateway readings"
    sleep "${MIRROR_SETTLE_S:-900}"
  fi
  timeout 600 aws cloudtrail lookup-events --region "$region" --start-time "$start" --end-time "$end" \
    --lookup-attributes AttributeKey=EventName,AttributeValue=GetDownloadUrlForLayer --output json \
    >"$dir/ecr-layer-events.json" 2>"$dir/ecr-layer-events.err" || true
  if [[ -n "$nat" ]]; then
    for m in BytesInFromDestination BytesInFromSource; do
      timeout 60 aws cloudwatch get-metric-statistics --region "$region" --namespace AWS/NATGateway --metric-name "$m" \
        --dimensions "Name=NatGatewayId,Value=$nat" --start-time "$start" --end-time "$end" --period 300 --statistics Sum \
        --output json >"$dir/$m.json" 2>"$dir/$m.err" || true
    done
  fi
  python3 -B hack/lib/node_mirror.py record "$dir" "${zone:-unknown}"
}
