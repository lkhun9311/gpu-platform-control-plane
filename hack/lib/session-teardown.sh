#!/usr/bin/env bash
# The paid session's teardown checks, kept apart from hack/eks-gitops-session.sh so they can be run against stubs:
# the session itself only ever runs against AWS, where a check that cannot fire is found out by a bill.
#
#   teardown_residue REGION CLUSTER EXDIR   asks each service that charges what is left, into billing_left and unasked
#   killswitch_program ...                  prints the detached watchdog's program, with every value quoted
#   killswitch_others                       lists the watchdogs of this user still armed on this host

# The watchdog's destroy is given this long once the TTL fires; the session refuses a credential that cannot outlive it.
KILL_DESTROY_MINUTES=40

# teardown_residue REGION CLUSTER EXDIR: billing_left names what still charges and unasked what could not be asked.
#
# Three answers, not two: none, some, and COULD NOT ASK.
# This discarded stderr and forced rc=0 once, so a query refused on expired credentials or a denied policy came back
# empty and read as "nothing left" -- and the kill switch was disarmed on the strength of it.
# EFS is asked for by its creation token: it was missing from this census, so a file system the destroy left behind
# would have read as nothing left (codex census before the full stage).
#
# billing_other names what charges but belongs to a gpu-kit run (hack/gpu-kit-session.sh), which is not this session's.
# The census asks the whole region, so on 2026-12-07 another session's gpu-kit instance, its volume and its Spot request
# failed a teardown that was complete and left the kill switch armed.
# Only an instance tagged purpose=gpu-kit-runner whose study-deadline tag is still ahead, and the volume and Spot request
# attached to it, are set aside; an untagged instance, or a Spot request with no instance yet, still counts as this session's.
# The deadline is what tells a live gpu-kit run from one that died and left its instance behind: the tag alone says only
# who launched it, and a gpu-kit instance past its own deadline fails this teardown as it did before.
# When the gpu-kit instances cannot be listed, nothing is set aside and that query is unasked.
teardown_residue() {
  local region="$1" cluster="$2" exdir="$3" gpukit="" rows="" rc=0 iid deadline now
  billing_left=""
  billing_other=""
  unasked=""
  rows="$(aws ec2 describe-instances --region "$region" \
    --filters "Name=tag:purpose,Values=gpu-kit-runner" "Name=instance-state-name,Values=running,pending,stopping,shutting-down" \
    --query 'Reservations[].Instances[].[InstanceId,Tags[?Key==`study-deadline`]|[0].Value]' --output text \
    2>"$exdir/aws-gpukit.err")" || rc=$?
  if ((rc != 0)); then
    unasked="${unasked}gpukit(rc=$rc: $(tr '\n' ' ' <"$exdir/aws-gpukit.err" | cut -c1-110)); "
    rows=""
  fi
  now=$(date +%s)
  while read -r iid deadline _; do
    # A missing tag reads as None; an instance without a readable deadline is not set aside.
    [[ -n "$iid" && "$deadline" =~ ^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9:]{8}Z$ ]] || continue
    deadline=$(date -u -d "$deadline" +%s) || continue
    if ((deadline > now)); then gpukit="$gpukit $iid"; fi
  done <<<"$rows"
  gpukit="$gpukit "
  # _residue_still [--owned] LABEL COMMAND...: with --owned, COMMAND prints one "ID INSTANCE" line per resource, and a
  # resource whose instance is a gpu-kit one goes to billing_other.
  _residue_still() {
    local owned=0
    [[ "$1" == --owned ]] && { owned=1; shift; }
    local label="$1"
    shift
    # The status has to be collected in the same list as the command that produced it.
    #
    # `rc=$?` on its own line never ran: under `set -e` a plain assignment whose command substitution fails takes that
    # status and ends the shell right there, so an expired token was never once classified.
    local out rc=0 id owner mine="" theirs=""
    out="$("$@" 2>"$exdir/aws-$label.err")" || rc=$?
    if ((rc == 0 && owned)); then
      while read -r id owner _; do
        [[ -n "$id" ]] || continue
        if [[ -n "${owner:-}" && "$gpukit" == *" $owner "* ]]; then theirs="$theirs $id"; else mine="$mine $id"; fi
      done <<<"$out"
      out="${mine# }"
      [[ -z "$theirs" ]] || billing_other="$billing_other$label=${theirs# }; "
    fi
    out="$(printf '%s' "$out" | tr '\t' ' ')"
    if ((rc != 0)); then
      unasked="$unasked$label(rc=$rc: $(tr '\n' ' ' <"$exdir/aws-$label.err" | cut -c1-110)); "
    elif [[ -n "${out// /}" ]]; then
      billing_left="$billing_left$label=$out; "
    fi
    return 0
  }
  _residue_still eks aws eks list-clusters --region "$region" --query 'clusters' --output text
  _residue_still --owned ec2 aws ec2 describe-instances --region "$region" \
    --filters "Name=instance-state-name,Values=running,pending,stopping,shutting-down" \
    --query 'Reservations[].Instances[].[InstanceId,InstanceId]' --output text
  _residue_still nat aws ec2 describe-nat-gateways --region "$region" \
    --filter "Name=state,Values=available,pending" --query 'NatGateways[].NatGatewayId' --output text
  _residue_still eip aws ec2 describe-addresses --region "$region" --query 'Addresses[].PublicIp' --output text
  _residue_still --owned ebs aws ec2 describe-volumes --region "$region" \
    --query 'Volumes[].[VolumeId,Attachments[0].InstanceId]' --output text
  _residue_still asg aws autoscaling describe-auto-scaling-groups --region "$region" \
    --query 'AutoScalingGroups[].AutoScalingGroupName' --output text
  _residue_still elb aws elbv2 describe-load-balancers --region "$region" \
    --query 'LoadBalancers[].LoadBalancerName' --output text
  # A Service of type LoadBalancer on the legacy controller makes a classic one, which elbv2 does not list.
  _residue_still elbclassic aws elb describe-load-balancers --region "$region" \
    --query 'LoadBalancerDescriptions[].LoadBalancerName' --output text
  # The GPU case buys its nodes on Spot, and a request left open can launch an instance after the census.
  _residue_still --owned spot aws ec2 describe-spot-instance-requests --region "$region" \
    --filters "Name=state,Values=open,active" --query 'SpotInstanceRequests[].[SpotInstanceRequestId,InstanceId]' \
    --output text
  _residue_still schedule aws scheduler list-schedules --region "$region" --name-prefix "gpu-ttl-$cluster-" \
    --query 'Schedules[].Name' --output text
  _residue_still logs aws logs describe-log-groups --region "$region" --log-group-name-prefix "/aws/eks/$cluster/" \
    --query 'logGroups[].logGroupName' --output text
  _residue_still efs aws efs describe-file-systems --region "$region" --creation-token "$cluster-restart" \
    --query 'FileSystems[].FileSystemId' --output text
  unset -f _residue_still
}

# tag_mount_interfaces REGION FILE_SYSTEM: puts the project tag on the network interface of each mount target.
#
# EFS makes the interface, so it carries none of the tags Terraform gives the rest.
# The reaper and the CI apply role may delete an interface by that tag, whichever way EFS asks for the deletion.
# It is no aws_ec2_tag, because Terraform destroys that one before the mount target, which is when the tag is needed.
# It prints the interfaces it tagged, or the reason it did not, and returns non-zero then.
tag_mount_interfaces() {
  local out eni enis
  [[ "$2" =~ ^fs-[0-9a-f]+$ ]] || { echo "the file system's ID is '$2'"; return 1; }
  out="$(timeout -k 5 60 aws efs describe-mount-targets --region "$1" --file-system-id "$2" \
    --query 'MountTargets[].NetworkInterfaceId' --output text 2>&1)" || { echo "the mount targets of $2 were not read: ${out:0:300}"; return 1; }
  read -r -a enis <<<"$(tr -s '[:space:]' ' ' <<<"$out")"
  ((${#enis[@]} > 0)) || { echo "$2 has no mount target"; return 1; }
  for eni in "${enis[@]}"; do
    [[ "$eni" =~ ^eni-[0-9a-f]+$ ]] || { echo "a mount target of $2 names no interface: '${eni:0:80}'"; return 1; }
  done
  out="$(timeout -k 5 60 aws ec2 create-tags --region "$1" --resources "${enis[@]}" \
    --tags Key=project,Value=gpu-platform-control-plane 2>&1)" || { echo "${enis[*]} not tagged: ${out:0:300}"; return 1; }
  echo "${enis[*]}"
}

# residue_own_gpu_ttl FILE: takes the session's own GPU deadline, named in FILE, out of billing_left into own_gpu_ttl.
#
# It sets variables rather than printing, because a command substitution would change billing_left in a subshell only.
# The census counts every gpu-ttl schedule of the cluster, the session's own included.
# Its own is still registered whenever S6 could not show the nodes gone, which is also the case when none was ever bought.
# On 2026-12-08 Spot had no g5 capacity and no node joined.
# That schedule alone then failed a teardown that had left nothing, and kept the kill switch armed and the lease held.
# The kill switch's own program already sets it aside the same way; with the cluster gone it can only fire against nothing.
# It is set aside only when it is the one schedule found, so a second one, the session's or not, still fails the teardown.
residue_own_gpu_ttl() {
  local own=""
  own_gpu_ttl=""
  [[ -f "$1" ]] && own="$(cat "$1")"
  [[ -n "$own" && "$billing_left" == *"schedule=$own; "* ]] || return 0
  billing_left="${billing_left/"schedule=$own; "/}"
  own_gpu_ttl="$own"
}

# killswitch_program PIDFILE LOG WORKDIR TTL_SECONDS DESTROY_SECONDS PROFILE REGION CLUSTER_DIR CLUSTER TF_VARS EXDIR
# [GRACE_SECONDS] [SESSION_PID] [LEASE_NAME]: the detached watchdog's program.
#
# With LEASE_NAME, the session's lease (hack/lib/session-lease.sh) is read when the TTL fires, and a lease that no longer
# exists stops the watchdog before any terraform: its session has been reaped by the cloud side, and the shared state
# may already hold another session's cluster, which a laptop resuming from suspend would otherwise destroy (round 4 of
# the adversarial review of docs/superpowers/specs/2026-11-07-session-cloud-safety-design.md). A read that fails for
# another reason does not stop it: while this session's lease could still exist no other session can have started.
#
# Every value is assigned with printf %q and the body is a quoted heredoc, so a path holding an apostrophe no longer
# ends a single-quoted string inside the generated code and breaks the watchdog (codex census before the full stage).
# Each destroy attempt is cut at what is left of DESTROY_SECONDS from when the TTL fired: three lock waits of ten
# minutes and the retries' sleeps once made the 40 minutes the credential check allows for it a hope, not a bound.
# The cut is TERM and then, GRACE_SECONDS later, KILL, both inside the allowance: terraform shuts down gracefully on
# TERM and can take as long as it likes doing it (codex review of 73c3e3e1).
# timeout leads a process group of its own, so the watchdog writes that group's id beside its own pid, and
# killswitch_disarm stops it too: stopping the watchdog's group alone once left a running destroy behind
# (codex review of 73c3e3e1).
# The allowance is counted on /proc/uptime, CLOCK_BOOTTIME, as the phase supervisor counts its deadlines: bash's SECONDS
# follows the wall clock, so a step forward ended the destroys early and a step back let one run past the 40 minutes
# (gpt-6-astra's third attack before the corelimit run).
# SESSION_PID, the session that armed it, is overdue once the TTL fires, so it is stopped first with everything it runs:
# a foreground terraform hung on the state lock defeated every destroy attempt, whose lock waits cannot evict a holder
# (gpt-6-astra's second attack before the corelimit run, accepted for that run and fixed after it).
# A destroy refused by a lock whose holder is this host's user, with that session stopped, releases the lock once with
# force-unlock; a lock held by anyone else, the nightly destroy's runner included, is left to its holder.
# The holder is read from terraform's own error, which carries ANSI colour codes even into a file and a box-drawing
# border before each line, never inside the ID or Who value, so each is read from where its label ends (captured from
# terraform 1.16.0, hack/test/session-teardown/terraform-lock-error.txt).
#
# A destroy that returned zero is checked with teardown_residue, as the foreground teardown is, before it is called
# SUCCEEDED and the GPU deadline removed: a resource a killed apply had created but not yet written to the state is
# one a destroy that succeeds never sees (gpt-6-astra's review of 116092ef, r5 finding 6).
killswitch_program() {
  printf 'KILL_PIDFILE=%q\nKILL_LOG=%q\nWORKDIR=%q\nTTL_SECONDS=%q\nDESTROY_SECONDS=%q\nPROFILE=%q\nREGION=%q\n' \
    "$1" "$2" "$3" "$4" "$5" "$6" "$7"
  printf 'CLUSTER_DIR=%q\nCLUSTER=%q\nTF_VARS=%q\nEXDIR=%q\nGRACE_SECONDS=%q\nSESSION_PID=%q\nLEASE_NAME=%q\n' "$8" "$9" \
    "${10}" "${11}" "${12:-30}" "${13:-}" "${14:-}"
  declare -f teardown_residue
  cat <<'PROGRAM'
# gpu-platform-killswitch-watchdog: killswitch_others finds an armed watchdog by this line.
echo $$ >"$KILL_PIDFILE"
# An empty PROFILE means the session pinned its checked credential into the environment this process inherited, and a
# profile named here would let terraform's SDK resolve that profile instead (restart_credential_pin).
if [ -n "$PROFILE" ]; then export AWS_PROFILE="$PROFILE"; else unset AWS_PROFILE AWS_DEFAULT_PROFILE; fi
sleep "$TTL_SECONDS"
echo "[ttl] $(date -u +%H:%M:%SZ) TTL reached; force-destroying" >>"$KILL_LOG" 2>&1
if [ -n "$LEASE_NAME" ]; then
  if lease_out="$(timeout 60 aws ssm get-parameter --region "$REGION" --name "$LEASE_NAME" \
    --query Parameter.Name --output text 2>&1)"; then
    echo "[ttl] the session lease $LEASE_NAME is still held; this session still owns the state" >>"$KILL_LOG"
  elif printf '%s' "$lease_out" | grep -q ParameterNotFound; then
    echo "[ttl] the session lease $LEASE_NAME is gone: the cloud side reaped this session, and the state may hold another session's cluster; not destroying" >>"$KILL_LOG"
    exit 0
  else
    echo "[ttl] the session lease could not be read (${lease_out:0:200}); destroying, since no other session can start while it may exist" >>"$KILL_LOG"
  fi
fi
cd "$WORKDIR" || { echo "[ttl] could not enter $WORKDIR" >>"$KILL_LOG"; exit 1; }
mono() { local up rest; read -r up rest </proc/uptime; echo "${up%.*}"; }
until=$(($(mono) + DESTROY_SECONDS))
read -ra tfvars <<<"$TF_VARS"
running() { local s; s="$(ps -o stat= -p "$1")" && [ -n "$s" ] && [ "${s#Z}" = "$s" ]; }
# The session and its descendants, never this watchdog, which the session started and so is one of its children.
tree() { local c; for c in $(ps -o pid= --ppid "$1"); do [ "$c" = "$$" ] || tree "$c"; done; echo "$1"; }
if [ -n "$SESSION_PID" ] && running "$SESSION_PID"; then
  pids=" $(tree "$SESSION_PID" | paste -sd' ') "
  echo "[ttl] stopping the overdue session $SESSION_PID and what it runs:$pids" >>"$KILL_LOG"
  # shellcheck disable=SC2086  # the pid list is split on purpose
  kill -TERM $pids >>"$KILL_LOG" 2>&1
  stop=$(($(mono) + GRACE_SECONDS))
  alive="$pids"
  while (($(mono) < stop)); do
    # What the session's own TERM and EXIT handlers start while it shuts down is gathered too, while it can still be
    # found as the session's descendant, and killed with the rest if it outlives the grace (codex review of 3e3896cb).
    if running "$SESSION_PID"; then
      for p in $(tree "$SESSION_PID"); do case "$pids" in *" $p "*) ;; *) pids="$pids$p " ;; esac; done
    fi
    alive=""
    for p in $pids; do running "$p" && alive="$alive $p"; done
    [ -z "$alive" ] && break
    sleep 1
  done
  if [ -n "$alive" ]; then
    echo "[ttl] killing what outlived the TERM:$alive" >>"$KILL_LOG"
    # shellcheck disable=SC2086
    kill -KILL $alive >>"$KILL_LOG" 2>&1
  fi
fi
me="$(id -un)@$(uname -n)"
unlocked=""
# This user's terraform processes still working on a cluster root: a lock whose Who is this host's user is only shown
# stale when none is left, since another operation by the same user on the same host carries the same Who (codex review
# of 3e3896cb).
# A process counts when its working directory ends in CLUSTER_DIR, in whatever checkout: every checkout of this
# repository has the same backend and so the same state. terraform changes into its -chdir before it takes the lock
# (seen on terraform's own process: started from infra/aws with -chdir=cluster, its cwd is infra/aws/cluster), so the
# working directory is the one to read; resolving -chdir against it again missed exactly that holder (bare codex review
# of the r5 fixes). The -chdir, resolved against the working directory, is also read, for a process caught before it
# has changed directory.
# Matching this checkout's path, or a -chdir spelled relative to it, missed a terraform started from inside another
# checkout's cluster root or given an absolute -chdir into one (gpt-6-astra's review of 116092ef, r5 finding 2).
# Leaving a lock to a holder that turns out unrelated costs a manual unlock, where releasing a live one could corrupt
# the state.
# A copy of the root under another name, or one run on another host as the same user@host, is still not seen.
live_holders() {
  local p cwd dir arg
  for p in $(pgrep -u "$(id -u)" -x terraform); do
    # A process that exited since pgrep listed it holds nothing.
    cwd="$(readlink "/proc/$p/cwd")" || continue
    dir=""
    while IFS= read -r -d '' arg; do
      case "$arg" in
        -chdir=/*) dir="${arg#-chdir=}" ;;
        -chdir=*) dir="$cwd/${arg#-chdir=}" ;;
      esac
    done <"/proc/$p/cmdline"
    case "$cwd/" in */"$CLUSTER_DIR"/) echo "$p"; continue ;; esac
    [ -n "$dir" ] && case "$(realpath -m "$dir")/" in */"$CLUSTER_DIR"/) echo "$p" ;; esac
  done
}
# A disarm that stops this watchdog stops the destroy it started too: $! is set the moment the destroy is launched, so
# no TERM can fall between the launch and the record of it, and wait returns to run this at once (codex review).
trap 'if [ -n "$!" ]; then kill -TERM -- "-$!"; sleep 1; kill -KILL -- "-$!"; fi; exit 143' TERM
ttl_rc=1
# The cluster first, and only the cluster. It is what bills; the Helm release bills nothing and its destroy needs a
# reachable API endpoint that, by the time this fires, may well be gone.
# Waits on the state lock and tries three times: its one attempt used to be spent on a lock the foreground destroy, or
# the nightly one, still held.
for attempt in 1 2 3; do
  left=$((until - $(mono) - GRACE_SECONDS))
  if ((left < 1)); then
    echo "[ttl] the ${DESTROY_SECONDS}s destroy allowance ran out before attempt $attempt" >>"$KILL_LOG"
    break
  fi
  AWS_REGION="$REGION" timeout -k "$GRACE_SECONDS" "$left" terraform -chdir="$CLUSTER_DIR" \
    destroy -auto-approve -lock-timeout=10m -var="region=$REGION" -var="cluster_name=$CLUSTER" "${tfvars[@]}" \
    >"$KILL_LOG.attempt" 2>&1 &
  destroy=$!
  echo "$destroy" >"$KILL_PIDFILE.destroy"
  wait "$destroy"
  ttl_rc=$?
  cat "$KILL_LOG.attempt" >>"$KILL_LOG"
  if [ "$ttl_rc" != 0 ] && [ -z "$unlocked" ] && grep -q 'Error acquiring the state lock' "$KILL_LOG.attempt"; then
    lock_id="$(sed -n 's/.*ID:[[:space:]]*\([0-9a-f-]\{36\}\).*/\1/p' "$KILL_LOG.attempt" | tail -n 1)"
    lock_who="$(sed -n 's/.*Who:[[:space:]]*\([^[:space:]]*\).*/\1/p' "$KILL_LOG.attempt" | tail -n 1)"
    holders="$(live_holders | paste -sd' ')"
    left=$((until - $(mono) - GRACE_SECONDS))
    ((left > 120)) && left=120
    if [ -z "$lock_id" ] || [ "$lock_who" != "$me" ] || { [ -n "$SESSION_PID" ] && running "$SESSION_PID"; }; then
      echo "[ttl] the state lock ${lock_id:-unread} is held by ${lock_who:-unread}, not this host's stopped session; left to its holder" >>"$KILL_LOG"
    elif [ -n "$holders" ]; then
      echo "[ttl] the state lock $lock_id is this host's user's, and terraform $holders of that user still works on $CLUSTER_DIR; left to it" >>"$KILL_LOG"
    elif ((left < 1)); then
      echo "[ttl] the state lock $lock_id is stale, but the ${DESTROY_SECONDS}s allowance has no time left to release it" >>"$KILL_LOG"
    else
      echo "[ttl] the state lock $lock_id is held by $lock_who, this host's user, with the session stopped and no terraform of that user left on $CLUSTER_DIR; releasing it" >>"$KILL_LOG"
      # Inside what is left of the allowance, and recorded as the destroy is, so a disarm stops it too (codex review of
      # 3e3896cb).
      AWS_REGION="$REGION" timeout -k "$GRACE_SECONDS" "$left" terraform -chdir="$CLUSTER_DIR" \
        force-unlock -force "$lock_id" >>"$KILL_LOG" 2>&1 &
      unlock=$!
      echo "$unlock" >"$KILL_PIDFILE.destroy"
      wait "$unlock" && unlocked=1
      [ -n "$(pgrep -g "$unlock")" ] && kill -KILL -- "-$unlock"
      : >"$KILL_PIDFILE.destroy"
    fi
  fi
  # timeout exits with its child and sends no KILL to a provider that ignored TERM, which stays in its group, so the
  # group is emptied here and its record cleared only after (codex review before the re-verification).
  if [ -n "$(pgrep -g "$destroy")" ]; then
    kill -KILL -- "-$destroy"
    echo "[ttl] killed what outlived attempt $attempt in its group $destroy" >>"$KILL_LOG"
  fi
  : >"$KILL_PIDFILE.destroy"
  [ "$ttl_rc" = 0 ] && break
  echo "[ttl] attempt $attempt failed rc=$ttl_rc" >>"$KILL_LOG" 2>&1
  if ((until - $(mono) > 60)); then sleep 60; fi
done
if [ "$ttl_rc" = 0 ]; then
  gpu_ttl=""
  [ -f "$EXDIR/gpu-ttl-schedule.txt" ] && gpu_ttl=$(cat "$EXDIR/gpu-ttl-schedule.txt")
  # Asked as the foreground teardown asks, into a directory of its own so the session's census evidence is kept.
  export AWS_REGION="$REGION"
  mkdir -p "$EXDIR/ttl-residue"
  teardown_residue "$REGION" "$CLUSTER" "$EXDIR/ttl-residue"
  # The session's own GPU deadline is still registered at this point, and is removed below only once the rest is clean.
  [ -n "$gpu_ttl" ] && billing_left="${billing_left/"schedule=$gpu_ttl; "/}"
  # What another session's gpu-kit run still charges does not hold this teardown back, but is written down.
  [ -z "${billing_other// /}" ] ||
    echo "[ttl] $(date -u +%H:%M:%SZ) charging but another session's gpu-kit run, not this session's: ${billing_other}" >>"$KILL_LOG" 2>&1
  if [ -n "${unasked// /}" ] || [ -n "${billing_left// /}" ]; then
    echo "[ttl] $(date -u +%H:%M:%SZ) force-destroy INCOMPLETE: the destroy returned zero, but left=[${billing_left}] unasked=[${unasked}]; the GPU deadline is kept -- the account may still be billing" >>"$KILL_LOG" 2>&1
  else
    echo "[ttl] $(date -u +%H:%M:%SZ) force-destroy SUCCEEDED: the destroy returned zero and no residue query found this session's resources" >>"$KILL_LOG" 2>&1
    # The GPU deadline is removed only after a verified teardown: with the cluster gone it can only fire against
    # nothing, and left in place it makes the next session refuse to arm its own.
    [ -n "$gpu_ttl" ] && aws scheduler delete-schedule --name "$gpu_ttl" >>"$KILL_LOG" 2>&1
  fi
else
  echo "[ttl] $(date -u +%H:%M:%SZ) force-destroy FAILED rc=$ttl_rc -- the cluster may still be billing" >>"$KILL_LOG" 2>&1
fi
PROGRAM
}

# killswitch_alive PID: the process runs; a zombie does not, though kill -0 succeeds on one that has exited and not been
# reaped, and asking that right after the kill reported a gone watchdog as one that survived (2026-10-12).
killswitch_alive() {
  local stat
  stat="$(ps -o stat= -p "$1")" && [[ -n "$stat" && "$stat" != Z* ]]
}

# killswitch_scope NAME: prints, one word per line, the command that places the watchdog outside this session's systemd
# unit, or nothing when the session runs in no unit.
#
# setsid leaves a process in its parent's cgroup, and a unit started by systemd-run stops its whole cgroup when its main
# process exits.
# On 2026-12-08 a review found the watchdog of a session run under systemd-run in that session's cgroup, so a session that
# ended with "kill switch LEFT ARMED" had in fact taken its watchdog with it.
# A transient scope of its own is a cgroup the unit's stop does not reach.
# systemd-run substitutes $NAME and ${NAME} in the command it is given, which would rewrite the watchdog's program, so
# that substitution is turned off.
killswitch_scope() {
  [[ -n "${INVOCATION_ID:-}" ]] || return 0
  printf '%s\n' systemd-run --user --scope --collect --quiet --expand-environment=no "--unit=ttl-killswitch-$1" --
}

# killswitch_outside_unit PID: succeeds when PID's cgroup is not this shell's, or when this shell runs in no unit.
killswitch_outside_unit() {
  [[ -n "${INVOCATION_ID:-}" ]] || return 0
  local mine theirs
  mine="$(cat /proc/$$/cgroup 2>/dev/null)" || return 1
  theirs="$(cat "/proc/$1/cgroup" 2>/dev/null)" || return 1
  [[ -n "$theirs" && "$theirs" != "$mine" ]]
}

# killswitch_others: the pids of every watchdog of this user still armed on this host, one per line.
#
# Every session shares the one state of the cluster root, and a watchdog destroys whatever that state holds when its TTL
# fires, so a watchdog left by a failed session would tear down the next session built into the same state; the
# session refuses to arm while one is alive (gpt-6-astra's review of 116092ef, r5 finding 1).
# Found by the marker line the program carries, which a bash -c watchdog shows in its command line; the bracket keeps
# the pattern from matching a command that merely names it.
killswitch_others() {
  local p
  for p in $(pgrep -u "$(id -u)" -f 'gpu-platform-killswitch-watchdo[g]'); do
    killswitch_alive "$p" && echo "$p"
  done
  return 0
}

# killswitch_group_alive PGID: some member of the process group runs. pgrep -g selects by process group, where ps -g
# selects by session, and a destroy's group lives inside the watchdog's session.
# The whole group, not its leader: a provider that outlived terraform kept a destroy running after timeout exited
# (codex review).
killswitch_group_alive() {
  local p
  for p in $(pgrep -g "$1"); do
    killswitch_alive "$p" && return 0
  done
  return 1
}

# killswitch_gone PID: waits up to five seconds for PID to leave.
killswitch_gone() {
  local i
  for i in 1 2 3 4 5 6 7 8 9 10; do
    killswitch_alive "$1" || return 0
    sleep 0.5
  done
  return 1
}

# killswitch_group_gone PGID: waits up to five seconds for every member of the process group to leave.
killswitch_group_gone() {
  local i
  for i in 1 2 3 4 5 6 7 8 9 10; do
    killswitch_group_alive "$1" || return 0
    sleep 0.5
  done
  return 1
}

# killswitch_disarm PID PIDFILE: the watchdog and any destroy it has started stopped; fails if either survived.
#
# The watchdog leads its own session, so its group holds its sleep; a destroy it started leads another group, timeout's,
# whose id it wrote to PIDFILE.destroy.
#
# The watchdog goes first, so it can launch no destroy after the record of one is read; its TERM trap stops a destroy it
# started. Then whatever the record names is checked as a whole group, and killed if any member is left.
killswitch_disarm() {
  local pid="$1" pidfile="$2" destroy="" survived="" group
  _killswitch_stop() {
    kill -- "-$1" 2>&1 | grep -v 'No such process'
    if ! killswitch_group_gone "$1"; then
      kill -9 -- "-$1" 2>&1 | grep -v 'No such process'
      killswitch_group_gone "$1" || survived="$survived $1"
    fi
  }
  _killswitch_stop "$pid"
  [[ -s "$pidfile.destroy" ]] && destroy="$(cat "$pidfile.destroy")"
  if [[ "$destroy" =~ ^[0-9]+$ ]]; then
    for group in $destroy; do
      _killswitch_stop "$group"
    done
  fi
  unset -f _killswitch_stop
  [[ -z "$survived" ]] || { echo "survived disarming:$survived"; return 1; }
}
