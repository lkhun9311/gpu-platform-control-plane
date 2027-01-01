# Shared helpers for hack/eks-integration/run.sh and rehearse-kind.sh; sourced, never run.
#
# Every function here acts only on the context the caller named, never on the default one.
# shellcheck shell=bash

# The label every object this run creates carries, so its cleanup deletes those objects and nothing else.
EKSINT_LABEL=eksint.lkhun9311.github.io/run

# log writes to the run's log and to fd 3, which run.sh opens on its own stdout, so a phase's stdout carries only the
# one-line reason it failed and the line a reader watches is never mistaken for it.
log() { printf '%s  [eksint] %s\n' "$(date -u +%H:%M:%SZ)" "$*" | tee -a "$LOG" >&3; }
run() {
  echo "+ $*" >>"$LOG"
  "$@" >>"$LOG" 2>&1
}
k() { kubectl --context "$CONTEXT" "$@"; }

# own_ns NAME: creates NAME labelled as this run's, refusing one that already exists.
# create, not apply, so a namespace someone made since the check is refused rather than adopted.
own_ns() {
  local ns=$1
  if k get namespace "$ns" >/dev/null 2>&1; then
    echo "namespace $ns already exists and this run did not create it"
    return 1
  fi
  k create -f - >>"$LOG" 2>&1 <<EOF || { echo "could not create namespace $ns"; return 1; }
apiVersion: v1
kind: Namespace
metadata:
  name: $ns
  labels: {$EKSINT_LABEL: $RUN_ID}
EOF
  # A VPC CNI in strict mode denies every Pod no policy selects, so the allow-all policy exists before any Pod starts.
  if [[ "${NETPOL_ALLOW_ALL:-no}" == yes ]]; then
    k apply -f - >>"$LOG" 2>&1 <<EOF || { echo "could not allow traffic in $ns"; return 1; }
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata: {name: eksint-allow-all, namespace: $ns, labels: {$EKSINT_LABEL: $RUN_ID}}
spec:
  podSelector: {}
  policyTypes: [Ingress, Egress]
  ingress: [{}]
  egress: [{}]
EOF
  fi
  for _ in $(seq 60); do k -n "$ns" get serviceaccount default >/dev/null 2>&1 && return 0; sleep 1; done
  echo "namespace $ns has no default ServiceAccount after 60 s"
  return 1
}

# wait_until SECONDS CMD...: true once CMD succeeds, false when SECONDS pass first.
wait_until() {
  local limit=$1 end
  shift
  end=$(($(date +%s) + limit))
  while (($(date +%s) < end)); do
    "$@" >/dev/null 2>&1 && return 0
    sleep 3
  done
  return 1
}

# kwait NS ARGS...: a `kubectl wait` or `rollout status` in NS that, when it fails, records why before the cleanup
# deletes the Pods that could have said so.
# An EKS run once lost a phase to a Ready timeout whose archive held nothing but "timed out", and the run's objects were
# gone by the time anyone asked.
kwait() {
  local ns=$1 rc
  shift
  run k -n "$ns" "$@" && return 0
  rc=$?
  stall_diag "$ns" "$*"
  return "$rc"
}

# stall_diag NS WHAT: writes the namespace's Pods, their describe output and events, and every node's conditions and
# requested-against-allocatable resources into a stall-N directory of the current phase.
# It prints one line naming the scheduler's last complaint, which becomes the phase's FAILED reason, so the verdict says
# more than "see run.log".
stall_diag() {
  local ns=$1 what=$2 base d n=1 why
  base=${STALL_DIR:-$OUT}
  while [ -e "$base/stall-$n" ]; do n=$((n + 1)); done
  d="$base/stall-$n"
  mkdir -p "$d"
  printf 'namespace %s\nfailed: %s\nat: %s\n' "$ns" "$what" "$(date -u +%FT%TZ)" >"$d/what.txt"
  k -n "$ns" get pods -o wide >"$d/pods.txt" 2>&1
  k -n "$ns" describe pods >"$d/describe-pods.txt" 2>&1
  k -n "$ns" get events --sort-by=.lastTimestamp >"$d/events.txt" 2>&1
  # The node view is computed rather than taken from `describe nodes`, which would add every other tenant's Pods.
  # The whole-cluster snapshots it reads stay outside the archive, because a phase stopped mid-way leaves them behind
  # and they carry every workload's full spec.
  local snap
  snap=$(mktemp -d "${WORK:-${TMPDIR:-/tmp}}/stall-XXXXXX") || return 1
  if k get nodes -o json >"$snap/nodes.json" 2>>"$d/nodes.txt" && k get pods -A -o json >"$snap/pods.json" 2>>"$d/nodes.txt"; then
    python3 -I - "$snap/nodes.json" "$snap/pods.json" >>"$d/nodes.txt" 2>&1 <<'PY'
import json, sys

def cpu_m(v):
    v = str(v)
    return int(float(v[:-1])) if v.endswith("m") else int(float(v) * 1000)

def mem_mi(v):
    v = str(v)
    for suf, mul in (("Ki", 1 / 1024), ("Mi", 1), ("Gi", 1024), ("k", 1000 / 1048576), ("M", 1e6 / 1048576), ("G", 1e9 / 1048576)):
        if v.endswith(suf):
            return int(float(v[: -len(suf)]) * mul)
    return int(float(v) / 1048576)

def req(ctr):
    r = ctr.get("resources", {}).get("requests", {})
    return cpu_m(r.get("cpu", "0")), mem_mi(r.get("memory", "0"))

# effective follows the scheduler's arithmetic, not a sum of the app containers.
# Sidecars (restartable init containers) run beside everything after them, an ordinary init step reserves itself plus
# the sidecars started before it, and the Pod reserves the larger of that peak and its containers with the sidecars,
# plus its overhead.
def effective(spec):
    out = []
    for i in (0, 1):
        side = peak = 0
        for ctr in spec.get("initContainers", []):
            if ctr.get("restartPolicy") == "Always":
                side += req(ctr)[i]
                peak = max(peak, side)
            else:
                peak = max(peak, req(ctr)[i] + side)
        app = sum(req(ctr)[i] for ctr in spec.get("containers", [])) + side
        over = spec.get("overhead", {})
        extra = cpu_m(over.get("cpu", "0")) if i == 0 else mem_mi(over.get("memory", "0"))
        out.append(max(app, peak) + extra)
    return out

nodes = json.load(open(sys.argv[1]))["items"]
pods = json.load(open(sys.argv[2]))["items"]
used = {}
for p in pods:
    node = p["spec"].get("nodeName")
    # A finished Pod holds no resources, so counting it would invent a shortage.
    if not node or p.get("status", {}).get("phase") in ("Succeeded", "Failed"):
        continue
    c, m = effective(p["spec"])
    u = used.setdefault(node, [0, 0, []])
    u[0] += c
    u[1] += m
    if c:
        u[2].append("%s/%s=%dm" % (p["metadata"]["namespace"], p["metadata"]["name"], c))
for n in nodes:
    name = n["metadata"]["name"]
    lab = n["metadata"].get("labels", {})
    alloc = n["status"].get("allocatable", {})
    u = used.get(name, [0, 0, []])
    print("node %s type=%s gpu-label=%s" % (name, lab.get("node.kubernetes.io/instance-type", "?"),
          "yes" if any(k.startswith("platform.lkhun9311.github.io/") for k in lab) else "no"))
    taints = ", ".join("%s=%s:%s" % (t.get("key"), t.get("value", ""), t.get("effect")) for t in n["spec"].get("taints", []))
    print("  taints: %s" % (taints or "none"))
    print("  conditions: %s" % ", ".join("%s=%s" % (c["type"], c["status"]) for c in n["status"].get("conditions", [])))
    print("  cpu requested %dm of allocatable %dm; memory requested %dMi of allocatable %dMi"
          % (u[0], cpu_m(alloc.get("cpu", "0")), u[1], mem_mi(alloc.get("memory", "0"))))
    print("  cpu requests: %s" % (", ".join(sorted(u[2])) or "none"))
PY
  fi
  rm -rf "$snap"
  why=$(grep -E 'FailedScheduling|Failed|BackOff|ErrImagePull' "$d/events.txt" 2>/dev/null | tail -1 | sed -E 's/ +/ /g' | cut -c1-300)
  echo "${what%% --timeout*} failed; ${why:-no warning event}; diagnostics in ${d#"$OUT"/}"
}

# budget_left: seconds until DEADLINE less the teardown reserve, which a phase must fit inside or not start.
budget_left() { echo $((DEADLINE - TEARDOWN_RESERVE - $(date +%s))); }

# The identifiers an archive under results/ must never carry, the same kinds hack/check-evidence-identifiers.sh refuses,
# plus a public IPv4 address, which on this path can only be the operator's or a node's.
# A private address is kept, because the analyses read Pod addresses and they name nothing outside a destroyed VPC.
# REDACT_LITERAL, when set, is the account id itself, removed wherever it stands alone, because a resource attribute
# such as cloud.account.id carries it with none of the context the patterns above key on.
redact_archive() {
  local dir=$1
  find "$dir" -type f ! -name '*.gz' -print0 | while IFS= read -r -d '' f; do
    grep -Iq . "$f" 2>/dev/null || continue
    sed -i -E \
      -e 's/[0-9]{12}\.dkr\.ecr\./<account>.dkr.ecr./g' \
      -e 's/arn:aws:([a-z0-9-]+):([a-z0-9-]*):[0-9]{12}:/arn:aws:\1:\2:<account>:/g' \
      -e 's#/home/[A-Za-z0-9._-]+#/home/<user>#g' \
      -e 's/AWSReservedSSO_[A-Za-z0-9_-]+/<sso-role>/g' \
      -e 's/(^|[^A-Za-z0-9])ip-[0-9]{1,3}-[0-9]{1,3}-[0-9]{1,3}-[0-9]{1,3}/\1ip-<node>/g' \
      -e 's/(^|[^A-Za-z0-9_-])(i|vpc|subnet|sg|eni|vol|nat|igw|rtb|eipalloc|acl|vpce)-([0-9a-f]{17}|[0-9a-f]{8})([^0-9a-f]|$)/\1\2-<id>\4/g' \
      ${REDACT_LITERAL:+-e "s/$REDACT_LITERAL/<account>/g"} \
      "$f"
    python3 -I - "$f" <<'PY'
import ipaddress, re, sys
p = sys.argv[1]
text = open(p, encoding="utf-8", errors="surrogateescape").read()
def sub(m):
    try:
        ip = ipaddress.ip_address(m.group(0))
    except ValueError:
        return m.group(0)
    return m.group(0) if (ip.is_private or ip.is_loopback or ip.is_unspecified or ip.is_link_local) else "<public-ip>"
out = re.sub(r"(?<![0-9.])(?:[0-9]{1,3}\.){3}[0-9]{1,3}(?![0-9.])", sub, text)
if out != text:
    open(p, "w", encoding="utf-8", errors="surrogateescape").write(out)
PY
  done
}

# add_redacted_file_to_archive SOURCE DIR NAME keeps a late diagnostic consistent with the already sealed archive.
add_redacted_file_to_archive() {
  local source=$1 dir=$2 name=$3
  cp "$source" "$dir/$name" || return 1
  redact_archive "$dir/$name" || return 1
  (cd "$dir" && sha256sum "$name" >>SHA256SUMS)
}

# leaked_identifiers DIR: prints every line that still carries one, so a redaction that missed one fails the run.
leaked_identifiers() {
  grep -rInE \
    -e '[0-9]{12}\.dkr\.ecr\.' -e 'arn:aws:[a-z0-9-]+:[a-z0-9-]*:[0-9]{12}:' -e '/home/[A-Za-z0-9._-]+' -e 'AWSReservedSSO_' \
    -e '(^|[^A-Za-z0-9])ip-[0-9]{1,3}-[0-9]{1,3}-[0-9]{1,3}-[0-9]{1,3}([^0-9]|$)' \
    -e '(^|[^A-Za-z0-9_-])(i|vpc|subnet|sg|eni|vol|nat|igw|rtb|eipalloc|acl|vpce)-([0-9a-f]{8}|[0-9a-f]{17})([^0-9a-f]|$)' \
    ${REDACT_LITERAL:+-e "$REDACT_LITERAL"} \
    "$1" 2>/dev/null | head -20
}

# seal_archive DIR: redacts, refuses a leftover identifier, and writes SHA256SUMS over what is left.
seal_archive() {
  local dir=$1 left
  redact_archive "$dir"
  left=$(leaked_identifiers "$dir")
  if [[ -n "$left" ]]; then
    printf '%s\n' "$left" >"$dir/IDENTIFIERS-LEFT.txt"
    return 1
  fi
  (cd "$dir" && find . -type f ! -name SHA256SUMS -print0 | sort -z | xargs -0 sha256sum >SHA256SUMS)
}

# kill_tree PID ends PID and every process under it, children first, so a command a stopped phase was running cannot go
# on acting on the cluster or hold the phase's output pipe open past its budget.
kill_tree() {
  local c
  for c in $(pgrep -P "$1" 2>/dev/null); do kill_tree "$c"; done
  kill "$1" 2>/dev/null
}

# end_loadgens: ends the load generators this run started in the client Pod, known by LOADGEN, the run's own copy of the
# binary, because another run's generators may share the Pod and ending them would interrupt that run's experiment.
# The client image has no pkill, so /proc is read directly.
end_loadgens() {
  k -n "$NS_H" exec gwha-client -- sh -c 'for p in /proc/[0-9]*; do case "$(tr "\0" " " <"$p/cmdline" 2>/dev/null)" in "$1 "*) kill "${p#/proc/}" ;; esac; done' \
    sh "$LOADGEN"
}

# run_phases: runs each phase in $PHASES within budget_of's seconds, recording each in $OUT/phases.tsv, and sets overall
# to 1 when any phase failed or was skipped; the caller defines budget_of and fn_of.
run_phases() {
  : >"$OUT/phases.tsv"
  overall=0
  for p in $PHASES; do
    need=$(budget_of "$p")
    left=$(budget_left)
    if ((left < need)); then
      skip "$p" "${left}s left before the deadline's teardown reserve, under the phase's budget of ${need}s"
      printf '%s\tskipped\t0\n' "$p" >>"$OUT/phases.tsv"
      # A phase asked for and not run is not a pass, so the session reports it rather than "every phase run passed".
      overall=1
      continue
    fi
    started=$(date +%s)
    # A wait that times out inside the phase files its diagnostics beside the phase's verdict.
    STALL_DIR="$OUT/$p"
    log "phase $p: budget ${need}s, ${left}s left"
    mkdir -p "$OUT/$p"
    # A phase with no budget only records why it is not run, so it runs here, outside the monitor that would stop it at
    # once and report that as a failure.
    if [ "$need" = 0 ]; then
      why=$("$(fn_of "$p")" 2>>"$LOG")
      rc=$?
    else
    # Each phase is bounded by its own budget, so one that hangs cannot eat the phases after it or the teardown.
    why=$( (
      trap - EXIT
      timeout_at=$((started + need))
      "$(fn_of "$p")" &
      pid=$!
      while kill -0 "$pid" 2>/dev/null; do
        if (($(date +%s) >= timeout_at)); then
          kill_tree "$pid"
          # A loadgen started in the client Pod is not a child of this shell, so it is ended there.
          end_loadgens >/dev/null 2>&1 || true
          echo "the phase ran past its budget of ${need}s and was stopped"
          exit 1
        fi
        sleep 5
      done
      wait "$pid"
    ) 2>>"$LOG")
    rc=$?
    fi
    took=$(($(date +%s) - started))
    if [ "$rc" = 0 ]; then
      log "phase $p: done in ${took}s"
      printf '%s\tdone\t%s\n' "$p" "$took" >>"$OUT/phases.tsv"
    else
      overall=1
      log "phase $p: FAILED after ${took}s: ${why:-see run.log}"
      printf 'FAILED: %s\n' "${why:-see run.log}" >>"$OUT/$p/verdict.txt"
      printf '%s\tfailed\t%s\n' "$p" "$took" >>"$OUT/phases.tsv"
    fi
  done
}

# finish_run: seals $OUT, after which nothing may be written into it.
finish_run() {
  if ! seal_archive "$OUT"; then
    log "the archive still carries identifiers after redaction (IDENTIFIERS-LEFT.txt); it must not be committed"
    return 1
  fi
  # After sealing nothing may be written into the archive, so the last line goes to the console only.
  printf '%s  [eksint] record: %s\n' "$(date -u +%H:%M:%SZ)" "$OUT" >&3
}
