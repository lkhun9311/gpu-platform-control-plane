#!/usr/bin/env bash
# Takes the second GPU node away and brings one back on EKS, for the starts that need a new node (issue 1125).
#
# Usage: CONTEXT=... REGION=... NODE_GROUP=... GPU_INSTANCES_FILE=... eks-nodes.sh check | kept | down NODE | up
# kept is asked while two nodes are there, changes nothing and fails when a node was taken back or replaced since the last one, or when nobody can say.
# check changes nothing and runs before the purchase: the group is one Auto Scaling group, can be read, and labels its nodes as the study looks for them.
# It moves the Auto Scaling group's own capacity between one and two, as a cluster autoscaler does, and never above two.
# Every instance it sees is written to GPU_INSTANCES_FILE before anything else, because the session releases what that file names.
set -euo pipefail
: "${CONTEXT:?}" "${REGION:?}" "${NODE_GROUP:?}" "${GPU_INSTANCES_FILE:?}"
POLL=${NODES_POLL:-5}
die() { echo "eks-nodes.sh: $*" >&2; exit 1; }
a() { aws "$@" --region "$REGION" --output text; }
group=$(a eks describe-nodegroup --cluster-name "$CONTEXT" --nodegroup-name "$NODE_GROUP" --query 'nodegroup.resources.autoScalingGroups[].name') || die "could not read the node group"
[[ "$group" =~ ^[^[:space:]]+$ && "$group" != None ]] || die "$NODE_GROUP is not one Auto Scaling group: $group"
members() { a autoscaling describe-auto-scaling-groups --auto-scaling-group-names "$group" --query 'AutoScalingGroups[].Instances[?LifecycleState==`InService`||LifecycleState==`Pending`||LifecycleState==`Pending:Wait`].InstanceId' | tr '\t' '\n' | grep -E '^i-[0-9a-f]+$' || true; }
case ${1:-} in
check)
  label=$(a eks describe-nodegroup --cluster-name "$CONTEXT" --nodegroup-name "$NODE_GROUP" --query 'nodegroup.labels."platform.lkhun9311.github.io/train"') || die "could not read the node group's labels"
  [[ "$label" == true ]] || die "$NODE_GROUP does not label its nodes platform.lkhun9311.github.io/train=true, and the study would find none: $label"
  size=$(a autoscaling describe-auto-scaling-groups --auto-scaling-group-names "$group" --query 'AutoScalingGroups[].MaxSize') || die "could not read $group"
  [[ "$size" =~ ^[0-9]+$ ]] || die "$group is not one Auto Scaling group: $size"
  ;;
kept)
  now=$(members)
  # One missing instance can be a reclaimed one whose replacement and whose reason AWS does not show yet.
  [[ "$(grep -c . <<<"$now")" == 2 ]] || die "want two instances of $group and there are: ${now:-none that could be read}"
  known=$(grep -E '^i-[0-9a-f]+$' "$GPU_INSTANCES_FILE" | sort -u) || die "$GPU_INSTANCES_FILE names no instance"
  # Written before it is judged, because the session releases a replacement only when that file names it.
  printf '%s\n' "$now" >>"$GPU_INSTANCES_FILE"
  new=$(grep -vxF "$known" <<<"$now") || true
  [[ -z "$new" ]] || die "$group put another instance in the place of one it held: $new"
  # Asked by filter, since naming an instance this study ended an hour ago would fail the whole call.
  rows=$(a ec2 describe-instances --filters "Name=instance-id,Values=$(paste -sd, <<<"$known")" --query 'Reservations[].Instances[].[InstanceId,StateReason.Code]') || die "AWS could not be asked whether a Spot node was taken back"
  while read -r id; do
    grep -q "^$id[[:space:]]" <<<"$rows" || die "AWS did not answer for $id"
  done <<<"$now"
  lost=$(awk '$2 == "Server.SpotInstanceTermination" {print $1}' <<<"$rows")
  [[ -z "$lost" ]] || die "Spot took back $lost"
  ;;
down)
  id=$(kubectl --context "$CONTEXT" --request-timeout=30s get node "${2:?a node}" -o jsonpath='{.spec.providerID}') || die "could not read $2"
  id=${id##*/}
  now=$(members)
  printf '%s\n' "$now" >>"$GPU_INSTANCES_FILE"
  # The other member holds the engine that goes on serving, so the one named is ended and the group is not asked to choose.
  [[ "$(grep -c . <<<"$now")" == 2 ]] && grep -qx "$id" <<<"$now" || die "$id is not one of two instances of $group: $now"
  a autoscaling terminate-instance-in-auto-scaling-group --instance-id "$id" --should-decrement-desired-capacity >/dev/null || die "could not end $id"
  echo "ended $id"
  ;;
up)
  before=$(members)
  [[ "$(grep -c . <<<"$before")" == 1 ]] || die "want one instance before a second is asked for, and there are: $before"
  a autoscaling set-desired-capacity --auto-scaling-group-name "$group" --desired-capacity 2 --no-honor-cooldown >/dev/null || die "could not ask for a second instance"
  for _ in $(seq 60); do
    now=$(members)
    if [[ "$(grep -c . <<<"$now")" == 2 ]]; then
      printf '%s\n' "$now" >>"$GPU_INSTANCES_FILE"
      echo "asked for a second instance and got $(grep -vxF "$before" <<<"$now")"
      exit 0
    fi
    sleep "$POLL"
  done
  die "no second instance was launched within $((60 * POLL)) s, so there may be no Spot capacity"
  ;;
*) die "usage: eks-nodes.sh check | kept | down NODE | up" ;;
esac
