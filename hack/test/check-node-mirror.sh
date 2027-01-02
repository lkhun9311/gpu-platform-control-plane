#!/usr/bin/env bash
# Checks the ECR mirror's three parts against stub tools: what a node writes for containerd (infra/aws/cluster/node-mirror.sh),
# what refuses a paid start, and what the record says afterwards (hack/lib/node-mirror.sh, node_mirror.py).
#
#   bash hack/test/check-node-mirror.sh
#
# A real containerd is asked in hack/test/rehearse-node-mirror.sh, which needs kind.
# The CloudTrail events below follow the shape in ECR's documentation and are not a reading of a real session.
set -uo pipefail
cd "$(dirname "$0")/../.." || exit 1
fails=0
ok() { echo "ok: $*"; }
bad() { echo "FAIL: $*"; fails=$((fails + 1)); }
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
mkdir -p "$work/bin"
export PATH="$work/bin:$PATH"
cat >"$work/bin/aws" <<'EOF'
#!/usr/bin/env bash
case "$*" in
  "ecr get-authorization-token"*) [[ -n "${STUB_TOKEN:-}" ]] || exit 255; printf '%s\n' "$STUB_TOKEN" ;;
  # The mirror holds every image whose repository STUB_HELD matches.
  "ecr batch-get-image"*)
    [[ "$*" =~ ${STUB_HELD:-^$} ]] || { echo None; exit 0; }
    echo '{"layers": [{"digest": "sha256:aa", "size": 3000000000}, {"digest": "sha256:bb", "size": 340000000}]}' ;;
  "cloudtrail lookup-events"*) [[ -s "${STUB_EVENTS:-}" ]] || { echo denied >&2; exit 255; }; cat "$STUB_EVENTS" ;;
  "cloudwatch get-metric-statistics"*) # One reading for each five minutes from STUB_FROM to STUB_UNTIL minutes ago, without the one STUB_HOLE minutes ago.
    [[ -z "${STUB_DENY:-}" || "$*" != *"${STUB_DENY:-}"* ]] || { echo denied >&2; exit 255; }
    [[ -z "${STUB_NO_POINTS:-}" ]] || { echo '{"Datapoints": []}'; exit 0; }
    python3 -c '
import json, os, time
env = lambda n, d: int(os.environ.get(n, d))
now = int(time.time()) // 300 * 300
back = [m for m in range(env("STUB_UNTIL", 0), env("STUB_FROM", 20) + 1, 5) if m != env("STUB_HOLE", -1)]
utc = lambda t: time.strftime("%Y-%m-%dT%H:%M:%S+00:00", time.gmtime(t))
print(json.dumps({"Datapoints": [{"Timestamp": utc(now - 60 * m), "Sum": 1e9 / len(back)} for m in back]}))' ;;
  # The gateway was made STUB_MADE minutes before the newest reading and is deleted one minute after that reading ends.
  "ec2 describe-nat-gateways"*CreateTime*)
    [[ -z "${STUB_NO_LIFE:-}" ]] || { echo '[null, null]'; exit 0; }
    python3 -c '
import json, os, time
now = int(time.time()) // 300 * 300
utc = lambda t: time.strftime("%Y-%m-%dT%H:%M:%S+00:00", time.gmtime(t))
print(json.dumps([utc(now - 60 * int(os.environ.get("STUB_MADE", 22))), utc(now + 360)]))' ;;
  "ec2 describe-nat-gateways"*) printf 'nat-0abc\tsubnet-0abc\n' ;;
  "ec2 describe-subnets"*) echo ap-northeast-2a ;;
  *) echo "stub aws refuses: $*" >&2; exit 1 ;;
esac
EOF
chmod +x "$work/bin/aws"

# --- the node's script ---
node() { MIRROR_RETRY_S=0 MIRROR_REGION=ap-northeast-2 MIRROR_CERTS_DIR="$1" bash infra/aws/cluster/node-mirror.sh; }
STUB_TOKEN="$(printf 'QVdTOnNlY3JldA==\thttps://111122223333.dkr.ecr.ap-northeast-2.amazonaws.com')" node "$work/certs" >"$work/node.log"
hosts="$work/certs/docker.io/hosts.toml"
if python3 - "$work/certs" <<'EOF'
import sys, tomllib
for reg, server in (("docker.io", "https://registry-1.docker.io"), ("nvcr.io", "https://nvcr.io")):
    with open(f"{sys.argv[1]}/{reg}/hosts.toml", "rb") as f:
        t = tomllib.load(f)
    host = t["host"][f"https://111122223333.dkr.ecr.ap-northeast-2.amazonaws.com/v2/mirror/{reg}"]
    assert t["server"] == server and host["capabilities"] == ["pull"] and host["override_path"] is True
    assert host["header"] == {"Authorization": "Basic QVdTOnNlY3JldA=="}
EOF
then ok "both registries are asked of ECR first and keep their own server"; else bad "the hosts files are not what containerd needs"; fi
[[ "$(stat -c %a "$hosts" 2>/dev/null)" == 600 ]] && ok "the file with the token is root's alone" || bad "the file with the token is readable: $(stat -c %a "$hosts")"
grep -q QVdT "$work/node.log" && bad "the token is in the boot log" || ok "the token is not in the boot log"
for t in "" "None	None" 'x"y	https://a.example'; do
  if STUB_TOKEN="$t" node "$work/none" >/dev/null 2>&1 && [[ ! -e "$work/none" ]]; then
    ok "the token answer '${t//$'\t'/ }' leaves the public registries as they were and the boot going"
  else
    bad "the token answer '${t//$'\t'/ }' wrote a hosts file or stopped the boot"
  fi
done

# --- the preflight ---
# shellcheck source=hack/lib/node-mirror.sh
. hack/lib/node-mirror.sh
# expect RC TEXT LABEL SETTING...: mirror_preflight's status and a part of its one line.
expect() {
  local want="$1" text="$2" label="$3" out rc
  shift 3
  out="$(env -u STUDY -u TRAIN -u SERVE "$@" bash -c '. hack/lib/node-mirror.sh; mirror_preflight ap-northeast-2 "$1"' _ "$work/pre")"
  rc=$?
  [[ "$rc" == "$want" && "$out" == *"$text"* ]] && ok "$label" || bad "$label: rc=$rc, $out"
}
expect 0 "buys no GPU node" "a session with no GPU asks for nothing"
expect 1 "docker.io/pytorch/pytorch@sha256" "the scheduling study is refused without pytorch" STUDY=sched
expect 1 "k8s-device-plugin@sha256" "and with pytorch alone, because its nodes run the device plugin too" STUDY=sched STUB_HELD='pytorch|dcgm-exporter'
expect 1 "dcgm-exporter@sha256" "and the GPU exporter" STUDY=sched STUB_HELD='pytorch|device-plugin'
expect 0 "3 large image(s)" "and passes with all three" STUDY=sched STUB_HELD='pytorch|nvidia/k8s'
expect 1 "tritonserver" "the Triton phase is refused with vLLM alone" STUDY=gpucase GPUCASE_PHASES="routing triton" STUB_HELD=vllm-openai
expect 0 "5 large image(s)" "and passes with all of them" STUDY=gpucase GPUCASE_PHASES="routing triton" STUB_HELD='vllm-openai|tritonserver|nvidia/k8s'
expect 1 "STUDY=brandnew" "a study nobody described is refused" STUDY=brandnew STUB_HELD=.
expect 1 "NCCLTESTS_IMAGE" "the nccl-tests image has to be in ECR" TRAIN=allreduce NCCLTESTS_IMAGE=docker.io/me/x@sha256:1 STUB_HELD=.
for s in "SERVE=yes" "TRAIN=ddp" "TRAIN=restart" "STUDY=late" "STUDY=wronganswers" "STUDY=prefixroute" "SERVE=yes STUDY=release" "SERVE=yes STUDY=observe" "STUDY=gpucase GPUCASE_PHASES=pool"; do
  # shellcheck disable=SC2086  # one setting a word
  expect 0 "3 large image(s)" "$s names its one image beside the two of every GPU node" $s STUB_HELD=.
done

# --- the session's own use of it, cut out of the script that runs ---
gate="$(sed -n '/^if why="$(mirror_preflight/,/^fi$/p' hack/eks-gitops-session.sh)"
session() { env -u TRAIN -u SERVE STUDY=sched REGION=r MIRROR_DIR="$work/pre" "$@" bash -c '. hack/lib/node-mirror.sh; log() { echo "log $*"; }; die() { echo "die $*"; exit 1; }; '"$gate"; }
[[ -n "$gate" ]] || bad "the session no longer asks mirror_preflight"
out="$(session)" && bad "the session went on without its image: $out" || ok "the session stops without its image"
out="$(session IMAGE_MIRROR_WAIVED="first run")" && [[ "$out" == *"allowed, because: first run"* ]] && ok "and goes on with a reason, which it logs" || bad "the waiver: $out"

# --- the record ---
rec="$work/rec"
export MIRROR_SETTLE_S=0
mkdir -p "$rec"
digest="$(mirror_pins hack/sched-policy/gpu/run.sh | cut -d' ' -f2)"
STUDY=sched STUB_HELD="pytorch|nvidia/k8s" mirror_preflight ap-northeast-2 "$rec" >/dev/null
mirror_nat ap-northeast-2 vpc-0abc "$rec/nat.txt" && [[ "$(cat "$rec/nat.txt")" == "nat-0abc ap-northeast-2a" ]] && ok "the NAT gateway and its zone are kept" || bad "nat.txt: $(cat "$rec/nat.txt")"
python3 - "$digest" "$work" <<'EOF'
import json, sys
digest, work = sys.argv[1:]
node = lambda i, z: {"metadata": {"labels": {"topology.kubernetes.io/zone": z, "eks.amazonaws.com/nodegroup": "gpu"}},
                     "spec": {"providerID": f"aws:///{z}/{i}"},
                     "status": {"images": [{"names": [f"docker.io/pytorch/pytorch@{digest}"]}, {"names": ["docker.io/library/small:1"]}]}}
json.dump({"items": [node("i-0a", "ap-northeast-2a"), node("i-0b", "ap-northeast-2c")]}, open(work + "/nodes.json", "w"))
def ev(who, repo, layer, **more):
    return {"CloudTrailEvent": json.dumps({"userIdentity": {"arn": f"arn:aws:sts::111122223333:assumed-role/gpu/{who}"},
            "requestParameters": {"repositoryName": repo, "layerDigest": layer}, **more})}
m = "mirror/docker.io/pytorch/pytorch"
# i-0a takes both layers; i-0b takes one, is refused the other, and takes a layer of another repository.
json.dump({"Events": [ev("i-0a", m, "sha256:aa"), ev("i-0a", m, "sha256:bb"), ev("i-0b", m, "sha256:bb"),
                      ev("i-0b", m, "sha256:aa", errorCode="AccessDenied"), ev("i-0b", "eks/pause", "sha256:aa")]}, open(work + "/events.json", "w"))
EOF
python3 -B hack/lib/node_mirror.py nodes <"$work/nodes.json" >"$rec/nodes.jsonl"
out="$(STUB_EVENTS="$work/events.json" mirror_record ap-northeast-2 1767225600 "$rec")"
[[ "$out" == *"node-1 gpu ap-northeast-2a (NAT gateway in ap-northeast-2a)"*"3.34 GB: mirror 2 of 2 layers"* ]] && ok "a node that took every layer from the mirror says so" || bad "node-1: $out"
[[ "$out" == *"node-2 gpu ap-northeast-2c"*"mirror 1 of 2 layers, 3.00 GB not shown to come from it"* ]] && ok "a node that fell back for one layer says how much" || bad "node-2: $out"
[[ "$out" == *"NAT gateway: 2.00 GB, about \$0.12"* ]] && ok "both directions through the gateway are counted" || bad "gateway: $out"
[[ "$out$(cat "$rec/node-images.tsv")" != *i-0* ]] && ok "no instance ID is in the table" || bad "an instance ID is in the table"
out="$(STUB_NO_POINTS=1 mirror_record ap-northeast-2 1767225600 "$rec")"
[[ "$out" == *"NO RESULT: ECR's events could not be read"*"NAT gateway: NO RESULT"* ]] && ok "unreadable sources are NO RESULT and not zero" || bad "unreadable: $out"

out="$(mirror_record ap-northeast-2 1767225600 "$rec")"
[[ "$out" == *"NAT gateway: 2.00 GB"*"no reading for its first 2 min and its last 1 min"* ]] && ok "readings for the whole life of the gateway are a total" || bad "whole life: $out"
for gap in STUB_HOLE=10 STUB_FROM=15 STUB_UNTIL=5; do
  out="$(export "${gap?}"; mirror_record ap-northeast-2 1767225600 "$rec")"
  [[ "$out" == *"NAT gateway: NO RESULT, no reading for "*"; the rest is 2.00 GB"* ]] && ok "readings with a gap ($gap) are not a total" || bad "$gap: $out"
done
out="$(STUB_NO_LIFE=1 mirror_record ap-northeast-2 1767225600 "$rec")"
[[ "$out" == *"NAT gateway: NO RESULT, when it was made and deleted is not known"*"they hold 2.00 GB"* ]] && ok "a gateway of unknown age has no total" || bad "unknown age: $out"

# The session runs under set -e, where a query that fails must not take the other sources with it.
strict() { env "$@" bash -c 'set -euo pipefail; . hack/lib/node-mirror.sh; while read -r line; do echo "$line"; done < <(mirror_record ap-northeast-2 1767225600 "$1" 2>&1)' _ "$rec"; }
out="$(strict STUB_EVENTS=)"
[[ "$out" == *"NO RESULT: ECR's events could not be read"*"NAT gateway: 2.00 GB"* ]] && ok "without ECR's events the traffic is still reported" || bad "events denied: $out"
for m in BytesInFromDestination BytesInFromSource; do
  out="$(strict STUB_EVENTS="$work/events.json" STUB_DENY="$m")"
  [[ "$out" == *"mirror 2 of 2 layers"*"NAT gateway: NO RESULT, $m could not be read"* ]] && ok "without $m the images are still reported" || bad "$m denied: $out"
done

# The stub's events appear only while the record waits, as CloudTrail's do.
rm -f "$work/late.json"
(sleep 1; cp "$work/events.json" "$work/late.json") &
out="$(MIRROR_SETTLE_S=3 STUB_EVENTS="$work/late.json" mirror_record ap-northeast-2 1767225600 "$rec")"
wait
[[ "$out" == *"node-1"*"mirror 2 of 2 layers"* ]] && ok "events that arrive after the session are still counted" || bad "late events: $out"
mkdir -p "$work/none-built"
SECONDS=0
MIRROR_SETTLE_S=5 mirror_record ap-northeast-2 1767225600 "$work/none-built" >/dev/null
((SECONDS < 5)) && ok "a session that built no cluster waits for nothing" || bad "it waited $SECONDS s for a cluster that was never there"

((fails == 0)) || { echo "$fails check(s) failed"; exit 1; }
echo "node mirror: all checks passed"
