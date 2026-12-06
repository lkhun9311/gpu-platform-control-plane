#!/usr/bin/env bash
# Run the node-level GPU fragmentation study.
#
# The pre-registration is docs/superpowers/specs/2026-09-24-node-level-gpu-fragmentation.md and it is fixed:
# this script implements those arms and bars, it does not choose them.
#
# Usage:
#   hack/fragmentation.sh fixture            # namespace, ResourceFlavor, ClusterQueue, LocalQueue
#   hack/fragmentation.sh trial <arm> <n>    # one trial of one arm
#   hack/fragmentation.sh study              # all five blocks, counterbalanced
#   hack/fragmentation.sh teardown
#
# Environment:
#   CLUSTER   kind cluster name, which names the workers  (default platform)
#   CONTEXT   kube context                        (default kind-$CLUSTER)
#   EXDIR     evidence directory                  (default ex/frag-<UTC timestamp>)
#   WINDOW    observation seconds after submit    (default 180)
#   REPACK_AT     seconds after submit at which R intervenes   (default 60)
#   REPACK_WATCH  seconds R watches after the intervention     (default 60)

set -euo pipefail
set -m

CLUSTER="${CLUSTER:-platform}"
CONTEXT="${CONTEXT:-kind-$CLUSTER}"
NS=frag
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# Listings are read through kube-list, so a failed kubectl is never read as an empty namespace.
# shellcheck source=hack/lib/kube-list.sh
. "$ROOT/hack/lib/kube-list.sh"
# Where the manifests live, which is not always where this script lives.
#
# Running an immutable copy out of a scratchpad -- so that editing the repository cannot disturb a run in
# flight -- made ROOT point at the scratchpad, where experiments/ does not exist. `sed` on a missing file
# writes an empty one, and an empty file has no placeholders left in it, so the substitution check passed and
# all 25 trials died at `kubectl apply` with "no objects passed to apply". Set REPO when running a copy.
REPO="${REPO:-$ROOT}"
if [[ ! -d "$REPO/experiments/fragmentation" ]]; then
  echo "REPO=$REPO does not contain experiments/fragmentation; set REPO to the repository root" >&2
  exit 1
fi
LOCKDIR="${LOCKDIR:-/tmp/fragmentation.lock}"
WINDOW="${WINDOW:-180}"
REPACK_AT="${REPACK_AT:-60}"
REPACK_WATCH="${REPACK_WATCH:-60}"
# The running trial's collector, for the exit trap; empty between trials.
COLLECTOR_PID=""
COLLECTOR_TAG=""

# The two workers. The control-plane node is excluded by its own NoSchedule taint, since the target Pod
# carries no toleration -- so the eligible set is these two and the advertised total of six GPUs is not six
# the target can reach.
# kind names them after the cluster, so a cluster built by hack/fragmentation-cluster.sh has its own.
NODE_A=$CLUSTER-worker
NODE_B=$CLUSTER-worker2

k() { kubectl --context "$CONTEXT" "$@"; }
now() { date -u +%s.%N; }
say() { printf '%s  %s\n' "$(date -u +%Y-%m-%dT%H:%M:%S.%3NZ)" "$*" | tee -a "$EXDIR/run.log"; }

acquire_lock() {
  if mkdir "$LOCKDIR" 2>/dev/null; then
    echo $$ >"$LOCKDIR/pid"
    LOCK_HELD=1
    return 0
  fi
  local owner
  owner="$(cat "$LOCKDIR/pid" 2>/dev/null || true)"
  if [[ -n "$owner" ]] && kill -0 "$owner" 2>/dev/null; then
    echo "another run (pid $owner) holds $LOCKDIR" >&2
    exit 1
  fi
  echo "removing a stale lock left by pid ${owner:-unknown}" >&2
  rm -rf "$LOCKDIR"
  mkdir "$LOCKDIR" && echo $$ >"$LOCKDIR/pid" && LOCK_HELD=1
}
release_lock() {
  [[ "${LOCK_HELD:-0}" == "1" ]] || return 0
  rm -rf "$LOCKDIR"
  LOCK_HELD=0
}

# Headroom, measured the way the pre-registration defines it: allocatable minus the GPU requests of
# non-terminal Pods bound to the node, across every namespace.
#
# Terminal Pods are excluded because they hold no device, and counting them would report fragmentation that
# does not exist. Every namespace is scanned because a Pod outside `frag` would distort the vector without
# appearing in any of this experiment's own objects.
headroom() {
  python3 - "$CONTEXT" "$NODE_A" "$NODE_B" <<'PY'
import json
import subprocess
import sys

# The context is passed as an argument, not re-derived by asking a subshell to echo $CONTEXT: that shell is
# not this script's shell, so it would have returned the empty string and silently queried whatever the
# default context happens to be -- which on this machine is a torn-down EKS cluster.
context, *nodes = sys.argv[1:]


def kubectl(args):
    out = subprocess.run(["kubectl", "--context", context] + args, capture_output=True, text=True)
    return json.loads(out.stdout) if out.stdout.strip() else {"items": []}


allocatable = {}
for node in kubectl(["get", "nodes", "-o", "json"])["items"]:
    name = node["metadata"]["name"]
    if name in nodes:
        allocatable[name] = int(node["status"]["allocatable"].get("nvidia.com/gpu", 0))

used = {n: 0 for n in nodes}
for pod in kubectl(["get", "pods", "-A", "-o", "json"])["items"]:
    if pod["status"].get("phase") in ("Succeeded", "Failed"):
        continue
    node = pod["spec"].get("nodeName")
    if node not in used:
        continue
    for container in pod["spec"]["containers"]:
        limits = (container.get("resources") or {}).get("limits") or {}
        used[node] += int(limits.get("nvidia.com/gpu", 0))

free = {n: allocatable.get(n, 0) - used[n] for n in nodes}
print(json.dumps({
    "allocatable": allocatable,
    "used": used,
    "free": free,
    "sum_free": sum(free.values()),
    "max_free": max(free.values()) if free else 0,
}))
PY
}

# Which of the three states the evidence says we are in, or "unknown".
#
# Returned as a word so the bars can be checked mechanically. The point of the study is that "Pending" is not
# one of the possible answers -- it is the ambiguity this function refuses to reproduce.
classify() {
  local target="$1"
  python3 - "$CONTEXT" "$NS" "$target" "$NODE_A" "$NODE_B" <<'PY'
import json
import subprocess
import sys

context, ns, target, *nodes = sys.argv[1:]


def kubectl(args, raw=False):
    out = subprocess.run(["kubectl", "--context", context] + args, capture_output=True, text=True)
    if raw:
        return out.stdout.strip()
    return json.loads(out.stdout) if out.stdout.strip() else None


workloads = kubectl(["-n", ns, "get", "workload", "-o", "json"]) or {"items": []}
admitted = False
quota_message = ""
for workload in workloads["items"]:
    owners = workload["metadata"].get("ownerReferences") or []
    if not any(target in (o.get("name") or "") for o in owners):
        continue
    for condition in workload.get("status", {}).get("conditions", []):
        if condition["type"] == "Admitted" and condition["status"] == "True":
            admitted = True
        if condition["type"] in ("QuotaReserved", "Admitted") and condition["status"] != "True":
            quota_message = condition.get("message", "")

job = kubectl(["-n", ns, "get", "job", target, "-o", "json"])
suspended = bool((job or {}).get("spec", {}).get("suspend"))

pods = kubectl(["-n", ns, "get", "pods", "-l", f"job-name={target}", "-o", "json"]) or {"items": []}
pod = pods["items"][0] if pods["items"] else None
unschedulable = False
scheduler_message = ""
if pod:
    for condition in pod.get("status", {}).get("conditions", []):
        if condition["type"] == "PodScheduled" and condition["status"] == "False":
            unschedulable = condition.get("reason") == "Unschedulable"
            scheduler_message = condition.get("message", "")

# Headroom is recomputed here rather than passed in, so the classification and the arithmetic it cites come
# from the same instant.
allocatable, used = {}, {n: 0 for n in nodes}
for node in (kubectl(["get", "nodes", "-o", "json"]) or {"items": []})["items"]:
    name = node["metadata"]["name"]
    if name in nodes:
        allocatable[name] = int(node["status"]["allocatable"].get("nvidia.com/gpu", 0))
for p in (kubectl(["get", "pods", "-A", "-o", "json"]) or {"items": []})["items"]:
    if p["status"].get("phase") in ("Succeeded", "Failed"):
        continue
    n = p["spec"].get("nodeName")
    if n not in used:
        continue
    for c in p["spec"]["containers"]:
        used[n] += int(((c.get("resources") or {}).get("limits") or {}).get("nvidia.com/gpu", 0))
free = {n: allocatable.get(n, 0) - used[n] for n in nodes}
sum_free, max_free = sum(free.values()), (max(free.values()) if free else 0)

R = 2
if not admitted and suspended and pod is None:
    state = "quota-shortage"
elif admitted and not suspended and pod is not None and unschedulable:
    if "nvidia.com/gpu" not in scheduler_message:
        state = "unknown"
    elif sum_free >= R and max_free < R:
        state = "fragmentation"
    elif sum_free < R:
        state = "aggregate-shortage"
    else:
        state = "unknown"
elif pod is not None and pod.get("spec", {}).get("nodeName"):
    state = "scheduled"
else:
    state = "unknown"

print(json.dumps({
    "state": state, "admitted": admitted, "suspended": suspended,
    "pod_exists": pod is not None, "unschedulable": unschedulable,
    "scheduler_message": scheduler_message[:200], "quota_message": quota_message[:200],
    "free": free, "sum_free": sum_free, "max_free": max_free,
    "node_name": (pod or {}).get("spec", {}).get("nodeName"),
    # The repack bar is that the SAME Pod is scheduled, not that a new one replaced it.
    "pod_uid": (pod or {}).get("metadata", {}).get("uid"),
    "cr_phase": kubectl(["-n", ns, "get", "mltrainingjob", target,
                         "-o", "jsonpath={.status.phase}"], raw=True),
}))
PY
}

# Refuse to start a trial whose fixture is not what the pre-registration says it is.
#
# A trial that begins from the wrong headroom measures nothing, and its failure would look like a result.
verify_fixture() {
  local snapshot
  snapshot="$(headroom)"
  local alloc_a alloc_b
  alloc_a="$(python3 -c "import json,sys; print(json.loads(sys.argv[1])['allocatable'].get('$NODE_A',0))" "$snapshot")"
  alloc_b="$(python3 -c "import json,sys; print(json.loads(sys.argv[1])['allocatable'].get('$NODE_B',0))" "$snapshot")"
  if [[ "$alloc_a" != "2" || "$alloc_b" != "2" ]]; then
    say "INVALID: allocatable is ($alloc_a,$alloc_b), expected (2,2)"
    return 1
  fi
  local used
  used="$(python3 -c "import json,sys; d=json.loads(sys.argv[1]); print(sum(d['used'].values()))" "$snapshot")"
  if [[ "$used" != "0" ]]; then
    say "INVALID: $used GPUs already in use before the trial"
    return 1
  fi
  return 0
}

set_quota() {
  k patch clusterqueue frag --type=json \
    -p "[{\"op\":\"replace\",\"path\":\"/spec/resourceGroups/0/flavors/0/resources/0/nominalQuota\",\"value\":$1}]" \
    >>"$EXDIR/run.log" 2>&1
}

submit_holder() {
  local name="$1" node="$2"
  sed -e "s|NAME_PLACEHOLDER|$name|g" -e "s|NODE_PLACEHOLDER|$node|g" \
    "$REPO/experiments/fragmentation/holder.yaml" >"$EXDIR/$name.yaml"
  # An empty render is the failure that hid behind the placeholder check: a file with no placeholders left
  # in it is indistinguishable from a correct substitution, and zero bytes has none.
  if [[ ! -s "$EXDIR/$name.yaml" ]]; then
    say "INVALID: $name.yaml rendered empty; is REPO=$REPO the repository root?"
    HOLDER_FAILURE=empty-render
    return 1
  fi
  if grep -q PLACEHOLDER "$EXDIR/$name.yaml"; then
    say "INVALID: a placeholder survived substitution in $name.yaml"
    HOLDER_FAILURE=substitution
    return 1
  fi
  # apply and substitution are separate failures, reported separately.
  #
  # The first rehearsal recorded "holder-substitution" for a name the API rejected as not RFC 1123 -- the
  # substitution had worked perfectly. A wrong invalidation reason sends the next reader to the wrong file.
  if ! k apply -f "$EXDIR/$name.yaml" >>"$EXDIR/run.log" 2>&1; then
    say "INVALID: the API refused holder $name; see run.log"
    HOLDER_FAILURE=apply-refused
    return 1
  fi
  HOLDER_FAILURE=""
  return 0
}

wait_holder_running() {
  local name="$1" node="$2" deadline=$((SECONDS + 120))
  while ((SECONDS < deadline)); do
    local phase on
    phase="$(k -n "$NS" get pods -l "job-name=$name" -o jsonpath='{.items[0].status.phase}' 2>/dev/null || true)"
    on="$(k -n "$NS" get pods -l "job-name=$name" -o jsonpath='{.items[0].spec.nodeName}' 2>/dev/null || true)"
    [[ "$phase" == "Running" && "$on" == "$node" ]] && return 0
    sleep 2
  done
  say "INVALID: holder $name did not reach Running on $node within 120s"
  return 1
}

cleanup_trial() {
  k -n "$NS" delete mltrainingjob --all --ignore-not-found >>"$EXDIR/run.log" 2>&1 || true
  k -n "$NS" delete job --all --ignore-not-found >>"$EXDIR/run.log" 2>&1 || true
  local deadline=$((SECONDS + 120))
  while ((SECONDS < deadline)); do
    local pods
    # A failed listing is not an empty one: it retries until the deadline rather than reading as clean.
    pods="$(kl_count k -n "$NS" get pods --no-headers)" || { sleep 2; continue; }
    [[ "$pods" == "0" ]] && return 0
    sleep 2
  done
  say "WARNING: pods still present in $NS after cleanup"
}

trial() {
  local arm="$1" rep="$2"
  local tag="$arm-$rep"
  # Object names take a lower-case arm letter; the record keeps the upper-case one.
  #
  # `frag-h1-F-0` is not a valid RFC 1123 subdomain, and the API says so only at apply time -- after the
  # trial has already torn down the previous one and patched the quota.
  local slug="${arm,,}-$rep"
  local target="frag-target-$slug"
  say "=== trial $tag ==="

  cleanup_trial
  verify_fixture || { echo -e "$arm\t$rep\tINVALID\tfixture" >>"$EXDIR/results.tsv"; return 0; }

  # Arms differ only in where the holders go and what the quota is.
  local quota=4
  case "$arm" in
    P) holders=("h1:$NODE_B" "h2:$NODE_B") ;;
    # R starts from F's placement, not P's.
    #
    # It was grouped with P in the first run -- `P | R)` -- which put both holders on one node, so the target
    # scheduled at t=0.3s and the repack hypothesis was never tested. The summary still said "R: 5/5 reached
    # scheduled", which is exactly the kind of green that means nothing.
    F) holders=("h1:$NODE_A" "h2:$NODE_B") ;;
    # Same placement as F, one more unit of quota.
    #
    # The pre-registration gave R a quota of 4, and at 4 the repack is arithmetically impossible: the two
    # holders reserve 2 and the target reserves 2, so the replica cannot be admitted and the second run
    # waited 120s for a Job that would never start. The `|| true` swallowed that, the original was deleted
    # anyway, and the target scheduled because background demand had DROPPED from 2 to 1 -- capacity
    # reduction, which is the one thing this arm must not do. Five lets the replica exist beside the
    # target's reservation, so demand goes 2 -> 3 -> 2 and capacity never changes.
    R)
      holders=("h1:$NODE_A" "h2:$NODE_B")
      quota=5
      ;;
    Q)
      holders=("h1:$NODE_B" "h2:$NODE_B")
      quota=3
      ;;
    S)
      holders=("h1:$NODE_B" "h2:$NODE_B" "h3:$NODE_A")
      quota=5
      ;;
    *)
      echo "unknown arm $arm" >&2
      return 1
      ;;
  esac

  set_quota "$quota"
  local spec
  for spec in "${holders[@]}"; do
    local hname="frag-${spec%%:*}-$slug" hnode="${spec##*:}"
    submit_holder "$hname" "$hnode" || { echo -e "$arm\t$rep\tINVALID\tholder-${HOLDER_FAILURE:-unknown}" >>"$EXDIR/results.tsv"; return 0; }
    wait_holder_running "$hname" "$hnode" || { echo -e "$arm\t$rep\tINVALID\tholder-placement" >>"$EXDIR/results.tsv"; return 0; }
  done

  headroom >"$EXDIR/headroom-before-$tag.json"
  say "headroom before target: $(cat "$EXDIR/headroom-before-$tag.json")"
  sleep 10

  sed "s|NAME_PLACEHOLDER|$target|g" "$REPO/experiments/fragmentation/target.yaml" >"$EXDIR/$target.yaml"
  if [[ ! -s "$EXDIR/$target.yaml" ]] || grep -q PLACEHOLDER "$EXDIR/$target.yaml"; then
    say "INVALID: the target manifest rendered empty or unsubstituted"
    echo -e "$arm\t$rep\tINVALID\ttarget-render" >>"$EXDIR/results.tsv"
    return 0
  fi
  local t0
  t0="$(now)"
  k apply -f "$EXDIR/$target.yaml" >>"$EXDIR/run.log" 2>&1
  say "target $target submitted"

  # One snapshot a second for the whole window, so the classification and the CR's own phase are recorded
  # side by side at every instant rather than reconciled afterwards.
  #
  # The sampler runs as its own process, so nothing the trial does in the foreground can pause it.
  # When it shared the loop with the repack, every R trial lost 13.6 s of samples to the intervention and broke
  # the pre-registration's 5 s gap rule, and the middle state was seen only by a point check in run.log.
  : >"$EXDIR/timeline-$tag.jsonl"
  python3 -c "print($t0 + $WINDOW)" >"$EXDIR/deadline-$tag"
  rm -f "$EXDIR/intervening-$tag"
  # The collector does not stop while this marker exists, and for R it exists from the start, so neither a window
  # shorter than REPACK_AT nor a slow intervention can end the sampling before the repack has been watched.
  if [[ "$arm" == "R" ]]; then : >"$EXDIR/intervening-$tag"; fi
  collect_timeline "$target" "$t0" "$tag" &
  local collector=$!
  # Recorded for the exit trap, which stops a collector the foreground abandoned by failing or being interrupted.
  COLLECTOR_PID=$collector
  COLLECTOR_TAG=$tag

  # The repack arm intervenes once, REPACK_AT seconds in, and never by deleting first.
  if [[ "$arm" == "R" ]]; then
    while (($(python3 -c "print(1 if $(now)-$t0 <= $REPACK_AT else 0)"))); do sleep 0.2; done
    local rescue_start rescue_end
    rescue_start="$(now)"
    event "$t0" "$tag" repack-start
    say "R: creating the replica holder on $NODE_B before deleting the original"
    # A replica that never runs is not a repack, so it ends the trial instead of being stepped over.
    if ! submit_holder "frag-h3-$slug" "$NODE_B" || ! wait_holder_running "frag-h3-$slug" "$NODE_B"; then
      say "INVALID: the replica holder never ran, so no repack took place"
      echo -e "$arm\t$rep\tINVALID\treplica-never-ran" >>"$EXDIR/results.tsv"
      stop_collector "$collector" "$tag"
      return 0
    fi
    event "$t0" "$tag" replica-running
    local middle
    middle="$(headroom)"
    say "R: middle state $middle"
    # The middle state is the evidence that demand was preserved: headroom must fall to 1 here, not stay
    # at 2. If it stayed at 2 the replica did not land and the recovery below would be a deletion.
    if [[ "$(python3 -c "import json,sys; print(json.loads(sys.argv[1])['sum_free'])" "$middle")" != "1" ]]; then
      say "INVALID: middle-state headroom is not 1; the replica did not take a device"
      echo -e "$arm\t$rep\tINVALID\tmiddle-state-not-reached" >>"$EXDIR/results.tsv"
      stop_collector "$collector" "$tag"
      return 0
    fi
    sleep 10
    say "R: deleting the original holder on $NODE_A"
    event "$t0" "$tag" original-delete
    k -n "$NS" delete job "frag-h1-$slug" --ignore-not-found >>"$EXDIR/run.log" 2>&1
    rescue_end="$(now)"
    # The window is extended by however long the intervention took, plus REPACK_WATCH seconds to watch the result.
    #
    # Without this the intervention ate the observation: creating and waiting for the replica took about
    # two minutes, so the deadline had passed before it returned and not one sample after the repack was
    # ever recorded.
    # It is also never less than REPACK_WATCH seconds after the deletion, which a window shorter than REPACK_AT
    # would otherwise cut short.
    python3 -c "print(max($(cat "$EXDIR/deadline-$tag") + ($rescue_end - $rescue_start), $rescue_end) + $REPACK_WATCH)" \
      >"$EXDIR/deadline-$tag.next"
    mv "$EXDIR/deadline-$tag.next" "$EXDIR/deadline-$tag"
    rm -f "$EXDIR/intervening-$tag"
    say "R: window extended to observe the recovery"
  fi
  # A collector that died left a timeline that ends early, which the gap rule alone would not see.
  if ! wait "$collector"; then
    COLLECTOR_PID=""
    say "INVALID: the timeline collector exited early; see collector-$tag.log"
    echo -e "$arm\t$rep\tINVALID\tcollector-failed" >>"$EXDIR/results.tsv"
    return 0
  fi
  COLLECTOR_PID=""
  # The instant the window was due to end, so the judgement can tell a timeline that covered it from one that
  # stopped early with no gap inside it.
  python3 -c "import json; print(json.dumps({'event': 'window-end', 't': round($(cat "$EXDIR/deadline-$tag") - $t0, 2)}))" \
    >>"$EXDIR/events-$tag.jsonl"

  # The verdict is the state that held for the window, plus whatever the CR claimed while it held.
  judge_timeline "$EXDIR/timeline-$tag.jsonl" "$arm" "$rep" "$EXDIR/events-$tag.jsonl" | tee -a "$EXDIR/results.tsv"
}

# Appends one row a second to the trial's timeline until the deadline file's instant has passed and no
# intervention is in progress.
#
# Each row carries its own time since submission, so the gap rule reads the collector's real cadence.
# Errors go to collector-<tag>.log rather than away, because a collector that dies quietly looks like a short
# window.
collect_timeline() {
  local target="$1" t0="$2" tag="$3"
  exec 2>>"$EXDIR/collector-$tag.log"
  while [[ -e "$EXDIR/intervening-$tag" ]] ||
    (($(python3 -c "print(1 if $(now) < $(cat "$EXDIR/deadline-$tag") else 0)"))); do
    local snap
    snap="$(classify "$target")"
    python3 -c "
import json,sys
d=json.loads(sys.argv[1]); d['t']=round($(now)-$t0,2); print(json.dumps(d,sort_keys=True))" "$snap" \
      >>"$EXDIR/timeline-$tag.jsonl"
    sleep 1
  done
}

# Ends the collector of a trial that is being abandoned, so it does not keep writing into the next trial's window.
stop_collector() {
  local pid="$1" tag="$2"
  rm -f "$EXDIR/intervening-$tag"
  echo 0 >"$EXDIR/deadline-$tag"
  wait "$pid" || true
  COLLECTOR_PID=""
}

# The exit trap: a foreground that failed under set -e or was interrupted mid-trial would otherwise leave its
# collector sampling forever, because the intervention marker it honours is never removed.
on_exit() {
  if [[ -n "${COLLECTOR_PID:-}" ]]; then
    # The whole process group, which set -m gives the collector: killing only its shell left a classifier blocked in
    # kubectl, with no timeout, running after the lock was released.
    kill -TERM -- "-$COLLECTOR_PID" 2>>"$EXDIR/run.log" || true
    stop_collector "$COLLECTOR_PID" "$COLLECTOR_TAG"
  fi
  release_lock
}

# Records when the foreground did something, against the same clock as the timeline, so the judgement can find
# the samples taken between two steps of the intervention.
event() {
  local t0="$1" tag="$2" name="$3"
  python3 -c "import json; print(json.dumps({'event': '$name', 't': round($(now) - $t0, 2)}))" \
    >>"$EXDIR/events-$tag.jsonl"
}

# The verdict line for one trial's timeline: final state, time in each state, the CR's false Running, the largest
# collection gap and whether it breaks the pre-registration's 5 s rule, and for the repack arm how many samples
# saw the middle state.
judge_timeline() {
  python3 - "$@" <<'PY'
import collections
import json
import os
import sys

path, arm, rep = sys.argv[1], sys.argv[2], sys.argv[3]
events_path = sys.argv[4] if len(sys.argv) > 4 else ""
rows = [json.loads(line) for line in open(path)]
states = collections.Counter(r["state"] for r in rows)
final = rows[-1]["state"] if rows else "none"
# H4: what did the CR say while no Pod was scheduled?
lying = [r for r in rows if r["state"] in ("fragmentation", "aggregate-shortage")
         and r.get("cr_phase") == "Running"]
# Samples and seconds are different quantities, and an earlier version printed the count with an "s" after
# it. That produced "145s" for a window the timeline shows spanning 179.06s, and the figure went into a
# write-up and a pull request before a review caught it.
span = (lying[-1]["t"] - lying[0]["t"]) if len(lying) > 1 else 0.0
# The largest hole between consecutive samples, because the pre-registration invalidates a trial on a
# collection gap over 5s and nothing was checking.
gaps = [rows[i + 1]["t"] - rows[i]["t"] for i in range(len(rows) - 1)]
worst = max(gaps) if gaps else 0.0
fields = [arm, rep, final,
          ",".join(f"{k}={v}" for k, v in states.most_common()),
          f"cr_running_while_unscheduled={len(lying)}samples/{span:.1f}s",
          f"max_gap={worst:.2f}s",
          "gap_rule=ok" if worst <= 5.0 else "gap_rule=INVALID"]
events = {}
if events_path and os.path.exists(events_path):
    for line in open(events_path):
        e = json.loads(line)
        events[e["event"]] = e["t"]
# The gap rule reads only between samples, so a collection that stopped early passes it; the window's two edges
# are held to the same 5 s, against the instant the window was due to end.
end = events.get("window-end")
if end is None or not rows:
    fields.append("coverage=unknown")
else:
    fields.append("coverage=ok" if rows[0]["t"] <= 5.0 and rows[-1]["t"] >= end - 5.0 else "coverage=INVALID")
if arm == "R":
    # The middle state has to be observed by the timeline, between the replica running and the original's
    # deletion, not only by the point check the foreground logs; zero such samples is reported, not assumed away.
    lo, hi = events.get("replica-running"), events.get("original-delete")
    middle = [r for r in rows if lo is not None and hi is not None and lo <= r["t"] <= hi and r.get("sum_free") == 1]
    fields.append(f"middle_state_samples={len(middle)}")
    # The registered bar: the same Pod, not a replacement, scheduled within 60 s of the original's deletion.
    # It was read by hand from the run log before; the timeline carries both the UID and the time.
    uids = {r.get("pod_uid") for r in rows if r.get("pod_uid")}
    scheduled = [r for r in rows if r["state"] == "scheduled"]
    # Recovery means a Pod the timeline saw stranded before the deletion, not one that first appeared after it.
    stranded = {r.get("pod_uid") for r in rows
                if hi is not None and r["t"] <= hi and r["state"] in ("fragmentation", "aggregate-shortage")}
    if hi is None or not scheduled:
        fields.append(f"pod_uids={len(uids)}\tscheduled_after_delete=none\trepack_bar=fail")
    else:
        after = scheduled[0]["t"] - hi
        ok = len(uids) == 1 and scheduled[0].get("pod_uid") in stranded and 0.0 <= after <= 60.0
        fields.append(f"pod_uids={len(uids)}\tscheduled_after_delete={after:.2f}s\trepack_bar={'pass' if ok else 'fail'}")
print("\t".join(fields))
PY
}

study() {
  printf 'arm\trep\tfinal_state\tstate_seconds\th4\n' >"$EXDIR/results.tsv"
  # Counterbalanced: each arm appears once in every position.
  local blocks=("P F Q S R" "F Q S R P" "Q S R P F" "S R P F Q" "R P F Q S")
  local block rep=0
  for block in "${blocks[@]}"; do
    rep=$((rep + 1))
    local arm
    for arm in $block; do
      trial "$arm" "$rep"
    done
  done
  cleanup_trial
  say "study complete"
  cat "$EXDIR/results.tsv" | tee -a "$EXDIR/run.log"
}

fixture() {
  say "applying namespace, ResourceFlavor, ClusterQueue and LocalQueue"
  k apply -f "$REPO/experiments/fragmentation/fixture.yaml" >>"$EXDIR/run.log" 2>&1
  local deadline=$((SECONDS + 120))
  while ((SECONDS < deadline)); do
    [[ "$(k get clusterqueue frag -o jsonpath='{.status.conditions[?(@.type=="Active")].status}' 2>/dev/null)" == "True" ]] &&
      {
        say "ClusterQueue frag is Active"
        return 0
      }
    sleep 3
  done
  say "ClusterQueue frag did not become Active within 120s"
  exit 1
}

teardown() {
  say "removing the experiment"
  k -n "$NS" delete mltrainingjob --all --ignore-not-found >>"$EXDIR/run.log" 2>&1 || true
  k -n "$NS" delete job --all --ignore-not-found >>"$EXDIR/run.log" 2>&1 || true
  k -n "$NS" delete localqueue frag --ignore-not-found >>"$EXDIR/run.log" 2>&1 || true
  k delete clusterqueue frag --ignore-not-found >>"$EXDIR/run.log" 2>&1 || true
  k delete resourceflavor frag --ignore-not-found >>"$EXDIR/run.log" 2>&1 || true
  k delete namespace "$NS" --ignore-not-found >>"$EXDIR/run.log" 2>&1 || true
  say "teardown complete"
}

main() {
  local cmd="${1:-}"
  case "$cmd" in
    fixture | trial | study | teardown) ;;
    *)
      echo "usage: $0 {fixture|trial <arm> <rep>|study|teardown}" >&2
      exit 1
      ;;
  esac
  shift

  acquire_lock
  EXDIR="${EXDIR:-ex/frag-$(date -u +%Y%m%dT%H%M%SZ)}"
  mkdir -p "$EXDIR"
  trap on_exit EXIT
  # An interrupt ends the script through exit, so the EXIT trap above runs and reaps a trial's collector.
  trap 'exit 130' INT
  trap 'exit 143' TERM

  "$cmd" "$@"
}

# Sourced by hack/test/check-fragmentation-collector.sh, which replaces the cluster calls with stubs.
if [[ "${BASH_SOURCE[0]}" == "$0" ]]; then
  main "$@"
fi
