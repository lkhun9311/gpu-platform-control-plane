#!/usr/bin/env bash
# Capacity Rebalance off on a Spot GPU node group, before its cards are bought.
#
# An EKS managed node group on Spot turns Capacity Rebalance on in the Auto Scaling group it owns.
# The group then acts on a rebalance recommendation, which says only that the instance is at elevated risk: it launches
# a replacement and terminates the original once the replacement runs, whether or not an interruption ever comes.
# On 2026-12-10 the release gate's engine node was terminated "User initiated" three minutes after such a replacement
# launched, which cost 461 failed probes and left the verdict incomplete.
# A study measures one engine on the card it was given, so a replacement mid-cell is a fault the study injected on
# itself, and the opt-out trades it for running to a real interruption.
# A real Spot interruption still terminates the node with its two-minute notice; this stops only the proactive
# replacement.
#
# The opt-out has a cost, and that cost is why only the release gate on Spot makes it.
# AWS's page on managed node groups says: "In order to run the drain process correctly after receiving a Spot
# interruption notification or a capacity rebalance notification, CapacityRebalance must be set to true".
# The same page does not document editing the Auto Scaling group EKS owns, so a group changed here is in a state AWS
# does not describe, and its drain on a real interruption may not be the one AWS says it runs.
# The release gate accepts that only because its claim needs both cards to stay through every release, and attempt 2
# lost both to replacement.
# Every other Spot purchase keeps the setting EKS gave it, and a release gate that should not take the trade buys
# On-Demand instead (RELEASE_CAPACITY=ON_DEMAND), where there is nothing to rebalance.

# rebalance_off CLUSTER NODEGROUP OUT: turns Capacity Rebalance off on every Auto Scaling group of the node group, reads
# each back, appends what was read to OUT, and prints one line saying what holds.
# It returns non-zero, and the caller must buy nothing, when a group cannot be found, changed or shown to be off.
rebalance_off() {
  local cluster="$1" ng="$2" out="$3" asgs asg res got done_asgs=""
  asgs="$(aws eks describe-nodegroup --cluster-name "$cluster" --nodegroup-name "$ng" \
    --query 'nodegroup.resources.autoScalingGroups[].name' --output text 2>&1)" || {
    echo "could not read $ng's Auto Scaling group: ${asgs:0:200}"
    return 1
  }
  asgs="$(tr -s ' \t\n' ' ' <<<"$asgs" | sed 's/^ //; s/ $//; s/^None$//')"
  if [[ -z "$asgs" ]]; then
    echo "$ng names no Auto Scaling group, so Capacity Rebalance cannot be shown to be off"
    return 1
  fi
  for asg in $asgs; do
    res="$(aws autoscaling update-auto-scaling-group --auto-scaling-group-name "$asg" --no-capacity-rebalance 2>&1)" || {
      printf '%s update-failed\n' "$asg" >>"$out"
      echo "could not turn Capacity Rebalance off on $asg: ${res:0:200}"
      return 1
    }
    # The value read back is the evidence, not the update's success: an update accepted and then reverted, or a group
    # the call did not reach, is told apart only by reading it.
    got="$(aws autoscaling describe-auto-scaling-groups --auto-scaling-group-names "$asg" \
      --query 'AutoScalingGroups[0].CapacityRebalance' --output text 2>&1)" || {
      printf '%s unreadable\n' "$asg" >>"$out"
      echo "could not read Capacity Rebalance back from $asg: ${got:0:200}"
      return 1
    }
    printf '%s CapacityRebalance=%s\n' "$asg" "$got" >>"$out"
    # The CLI's text output prints a JSON false as False; None, an empty answer or True all mean it is not shown off.
    if [[ "$got" != False && "$got" != false ]]; then
      echo "$asg reads back CapacityRebalance=${got:-nothing} after it was turned off"
      return 1
    fi
    done_asgs="$done_asgs $asg"
  done
  echo "Capacity Rebalance read back off on $ng's Auto Scaling group(s):$done_asgs"
}

# rebalance_read CLUSTER NODEGROUP OUT: reads Capacity Rebalance on the node group's Auto Scaling groups again, appends
# each value to OUT marked as read after the scale-up, and prints them on one line; it changes nothing.
# EKS owns the group, and its own update of the scaling config is the one change made after the opt-out, so only a read
# after it shows whether the setting the cards ran under is the one rebalance_off left.
rebalance_read() {
  local cluster="$1" ng="$2" out="$3" asgs asg got line=""
  asgs="$(aws eks describe-nodegroup --cluster-name "$cluster" --nodegroup-name "$ng" \
    --query 'nodegroup.resources.autoScalingGroups[].name' --output text 2>&1)" || {
    printf 'after-scale-up unreadable\n' >>"$out"
    echo "could not read $ng's Auto Scaling group after the scale-up: ${asgs:0:200}"
    return 1
  }
  for asg in $asgs; do
    [[ "$asg" == None ]] && continue
    got="$(aws autoscaling describe-auto-scaling-groups --auto-scaling-group-names "$asg" \
      --query 'AutoScalingGroups[0].CapacityRebalance' --output text 2>&1)" || got="unreadable"
    printf 'after-scale-up %s CapacityRebalance=%s\n' "$asg" "$got" >>"$out"
    line="$line $asg=$got"
  done
  echo "Capacity Rebalance after the scale-up:${line:- no group}"
}
