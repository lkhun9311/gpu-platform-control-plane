#!/usr/bin/env bash
# Checks that a cluster probe acts only on a cluster it names, with kubectl, curl and sleep stubbed.
#
#   bash hack/test/check-probes-name-their-cluster.sh
#
# Seven probes called kubectl bare, so they acted on whatever context was current, the paid cluster after a session included.
# One of them patched a deployment on every exit, and one wrote a record of holds it had not measured.
# No cluster is touched: every probe runs with stubs first on PATH and a KUBECONFIG that does not exist.
set -uo pipefail
cd "$(dirname "$0")/../.." || exit 1
fails=0
ok() { echo "ok: $*"; }
bad() { echo "FAIL: $*"; fails=$((fails + 1)); }
W=$(mktemp -d) && [[ -n "$W" ]] || { echo "FAIL: no scratch directory"; exit 1; }
trap 'rm -rf "$W"' EXIT

PROBES="hack/alert-firing-verification.sh hack/chaos-fr004-degraded-node.sh hack/chaos-fr002-serving-pod-killed.sh
  hack/kueue-deployment-integration.sh hack/kserve-queue-label-propagation.sh hack/queue-drain-under-load.sh
  hack/grace-holds-the-device.sh hack/verify-webhook-live.sh hack/chaos-fr002b-backend-fallback.sh"

# --- every hack script that calls kubectl names its cluster
cat >"$W/finder.py" <<'PY'
"""Prints each script that runs kubectl against a cluster with neither a context nor a kubeconfig of its own."""
import re
import sys

# Verbs that read or render local files and reach no cluster.
LOCAL = re.compile(r"(kustomize|config|version --client|create [a-z]+ .*--dry-run=client)\b")
CALL = re.compile(r"(^|[;&|(`{!]|\$\(|\bthen\b|\bdo\b|\belse\b)\s*kubectl\s+(.*)")

for path in sys.argv[1:]:
    src = open(path, encoding="utf-8", errors="replace").read()
    # A script that exports its own kubeconfig has named its cluster for every call below.
    if re.search(r"^\s*export KUBECONFIG=", src, re.M):
        continue
    for n, line in enumerate(src.split("\n"), 1):
        if line.strip().startswith("#"):
            continue
        # Single-quoted text is never run; a double-quoted string is, where it holds a command substitution.
        code = re.sub(r"'[^']*'", "''", line)
        code = re.sub(r"\"[^\"]*\"", lambda q: " ".join(re.findall(r"\$\([^)]*\)?|`[^`]*`", q.group(0))) or '""', code)
        for m in CALL.finditer(code):
            rest = m.group(2)
            if "--context" in rest or "--kubeconfig" in rest or LOCAL.match(rest):
                continue
            print(f"{path}:{n}")
            break
PY
# Scripts that call kubectl bare and are left so, each for a stated reason.
# Any other script that does is a new copy of the pattern, and this check fails until it names its cluster or is listed here.
EXEMPT="
hack/gpu-fault-instance.sh
hack/gpu-session.sh
hack/m5a-ephemeral-runbook.sh
hack/m5b-arms.sh
hack/test/check-pool-runner.sh
"
# gpu-fault-instance.sh and gpu-session.sh run on a rented instance, whose only cluster is the one they made there.
# m5a-ephemeral-runbook.sh acts on the cluster it created a few lines earlier and made current itself.
# m5b-arms.sh reads one node label to find its node group, before the k wrapper it uses for everything else.
# check-pool-runner.sh defines a wrapper for a stubbed kubectl.
mapfile -t scripts < <(git ls-files --cached --others --exclude-standard -- 'hack/*.sh' 'oss/*.sh' | grep -vE '/golden/|/20[0-9][0-9]-')
found=$(python3 "$W/finder.py" "${scripts[@]}" | cut -d: -f1 | sort -u)
[[ "${#scripts[@]}" -gt 100 ]] && ok "${#scripts[@]} scripts were read" || bad "only ${#scripts[@]} scripts were read, so the finder's silence means nothing"
extra=$(comm -23 <(echo "$found") <(echo "$EXEMPT" | grep . | sort))
stale=$(comm -13 <(echo "$found") <(echo "$EXEMPT" | grep . | sort))
[[ -z "$extra" ]] && ok "no script outside the named five calls kubectl without a context or a kubeconfig" || bad "kubectl with no context or kubeconfig in: $(tr '\n' ' ' <<<"$extra")"
[[ -z "$stale" ]] && ok "each of the five named scripts still has the call that put it on the list" || bad "listed as exempt and no longer bare: $(tr '\n' ' ' <<<"$stale")"
# The finder on planted scripts, so that its silence above is an answer.
mkdir -p "$W/plant"
printf 'set -u\nkubectl delete ns x\n' >"$W/plant/bare.sh"
printf 'x=$(kubectl get nodes -o name)\n' >"$W/plant/sub.sh"
printf 'pods="$(kubectl get pods)"\necho "run kubectl get pods to see them"\n' >"$W/plant/quoted.sh"
printf 'if ! kubectl -n x get pod y; then exit 1; fi\n' >"$W/plant/cond.sh"
printf 'k() { kubectl --context "$KCTX" "$@"; }\nk get nodes\necho "kubectl get nodes"\n# kubectl delete ns x\nkubectl kustomize config/default\n' >"$W/plant/named.sh"
printf 'export KUBECONFIG=$WORK/kubeconfig\nkubectl get nodes\n' >"$W/plant/own.sh"
planted=$(cd "$W/plant" && python3 "$W/finder.py" bare.sh sub.sh quoted.sh cond.sh named.sh own.sh | tr '\n' ' ')
[[ "$planted" == "bare.sh:2 sub.sh:1 quoted.sh:1 cond.sh:1 " ]] && ok "the finder reports a bare call, one in a substitution, one in a quoted substitution and one in a condition, and passes a wrapper, quoted text and a kubeconfig of its own" || bad "the finder on planted scripts: $planted"

# --- the stubs
mkdir -p "$W/bin"
cat >"$W/bin/kubectl" <<'STUB'
#!/usr/bin/env bash
echo "kubectl $*" >>"$CALLS"
case " $* " in
  *" version "*) [ "${STUB_UNREACHABLE:-}" = 1 ] && exit 1; exit 0 ;;
esac
[ "${STUB_MODE:-refuse}" = refuse ] && exit 1
case " $* " in
  *" jsonpath={.spec.replicas} "*) echo "${STUB_REPLICAS-3}" ;;
  *" jsonpath={.status.phase} "*) [ "${STUB_NEVER_RUNS:-}" = 1 ] || echo Running ;;
  *" delete pod "*"--wait=false"*) case " $* " in *--ignore-not-found*) exit 0 ;; esac; [ "${STUB_DELETE_FAILS:-}" = 1 ] && exit 1; : >"$CALLS.deleted" ;;
  *" get pod "*" -o name "*)
    [ -e "$CALLS.deleted" ] || { echo "pod/x"; exit 0; }
    n=$(($(cat "$CALLS.polls" 2>/dev/null || echo 0) + 1)); echo "$n" >"$CALLS.polls"
    # The second message is what kubectl prints when the context itself is gone: an error that says "not found".
    if [ "$n" -le "${STUB_READ_ERRORS:-0}" ]; then echo "${STUB_READ_ERROR_TEXT:-Unable to connect to the server: net/http: request canceled (Client.Timeout exceeded)}" >&2; exit 1; fi
    if [ "${STUB_NEVER_GONE:-}" = 1 ]; then echo "pod/x"; exit 0; fi
    rm -f "$CALLS.deleted"
    # With --ignore-not-found a Pod that is gone is a success with no output.
    case " $* " in *" --ignore-not-found "*) exit 0 ;; esac
    echo 'Error from server (NotFound): pods "x" not found' >&2; exit 1 ;;
esac
exit 0
STUB
cat >"$W/bin/curl" <<'STUB'
#!/usr/bin/env bash
echo "curl $*" >>"$CALLS"
case "$*" in
  *"/-/ready"*) exit 0 ;;
  *"/api/v1/alerts"*) echo '{"data":{"alerts":[]}}' ;;
  *"%{http_code}"*) printf '%s' "${STUB_HIT:-200}" ;;
esac
exit 0
STUB
printf '#!/usr/bin/env bash\nexit 0\n' >"$W/bin/sleep"
# docker and kind are stubs as well: the node probe's cleanup starts a kubelet with docker exec, and with the real
# docker on PATH this offline test reached a kind node that happened to be running on the machine.
cat >"$W/bin/docker" <<'STUB'
#!/usr/bin/env bash
echo "docker $*" >>"$CALLS"
case "$1" in
  inspect) [ -n "${STUB_NODE_CLUSTER-platform}" ] || exit 1; echo "${STUB_NODE_CLUSTER-platform}" ;;
esac
exit 0
STUB
printf '#!/usr/bin/env bash\necho "kind $*" >>"$CALLS"\n[ "$1 $2" = "get clusters" ] && printf "%%s\\n" ${STUB_KIND_CLUSTERS:-}\nexit 0\n' >"$W/bin/kind"
printf '#!/usr/bin/env bash\necho "go $*" >>"$CALLS"\nexit 0\n' >"$W/bin/go"
chmod +x "$W"/bin/*
# probe SCRIPT [settings...]: runs one probe against the stubs, in a scratch directory, and sets rc.
probe() {
  local script="$1"; shift
  CALLS="$W/calls"; : >"$CALLS"; rm -f "$CALLS".*
  (cd "$W" && env -u KCTX -u ALLOW_NON_KIND_CONTEXT PATH="$W/bin:$PATH" CALLS="$CALLS" KUBECONFIG="$W/no-kubeconfig" OUT="$W/out.json" "$@" \
    timeout 60 bash "$OLDPWD/$script" >"$W/stdout" 2>"$W/stderr"); rc=$?
}

# --- every probe names its context, refuses one that is not kind, and stops at a cluster that does not answer
for p in $PROBES; do
  probe "$p"
  bare=$(grep -c '^kubectl ' "$CALLS"); named=$(grep -c '^kubectl --context kind-platform ' "$CALLS")
  [[ "$bare" -gt 0 && "$bare" == "$named" ]] && ok "$p sends each of its $bare kubectl call(s) to the context it names" || bad "$p: $named of $bare kubectl call(s) name kind-platform: $(grep '^kubectl ' "$CALLS" | grep -v -- '--context kind-platform ' | head -n 2 | tr '\n' ';')"
  [[ "$p" == hack/chaos-fr002b-backend-fallback.sh ]] && continue
  probe "$p" KCTX=paid-cluster
  [[ $rc != 0 && ! -s "$CALLS" ]] && grep -q "is not a kind cluster" "$W/stderr" && ok "$p refuses a context that is not a kind cluster and makes no call" || bad "$p with KCTX=paid-cluster: exit $rc, $(wc -l <"$CALLS") call(s)"
  probe "$p" KCTX=paid-cluster ALLOW_NON_KIND_CONTEXT=1
  [[ "$(grep -c '^kubectl --context paid-cluster ' "$CALLS")" -gt 0 ]] && ok "$p goes to another context when the switch says so" || bad "$p with the switch made no call to paid-cluster"
  probe "$p" STUB_UNREACHABLE=1
  [[ $rc != 0 && "$(grep -c '^kubectl ' "$CALLS")" == 1 ]] && grep -q "does not answer" "$W/stderr" && ok "$p stops at a cluster that does not answer, after the one read that asked" || bad "$p with no answer: exit $rc, calls: $(tr '\n' ';' <"$CALLS" | cut -c1-200)"
done

# --- the alert probe changes nothing before its scale-down and puts back what it read
A=hack/alert-firing-verification.sh
probe "$A" STUB_MODE=answer STUB_HIT=503
[[ $rc != 0 && "$(grep -c ' patch ' "$CALLS")" == 0 ]] && ok "the alert probe sends no write when it stops before its scale-down" || bad "the alert probe stopped early with exit $rc and sent: $(grep ' patch ' "$CALLS" | tr '\n' ';')"
probe "$A" STUB_MODE=answer STUB_REPLICAS=3
patches=$(grep ' patch ' "$CALLS" | sed 's/.* -p //' | tr '\n' ' ')
[[ $rc != 0 && "$patches" == '{"spec":{"replicas":0}} {"spec":{"replicas":3}} ' ]] && ok "after its scale-down the alert probe puts back the three replicas it read" || bad "the alert probe's patches were [$patches] (exit $rc)"
probe "$A" STUB_MODE=answer STUB_REPLICAS=
[[ $rc != 0 && "$(grep -c ' patch ' "$CALLS")" == 0 ]] && ok "the alert probe changes nothing when it cannot read the replica count" || bad "an unreadable replica count: exit $rc, patches: $(grep -c ' patch ' "$CALLS")"

# --- the grace probe writes a record only of holds it measured
G=hack/grace-holds-the-device.sh
record() { [[ -e "$W/out.json" ]] && python3 -c 'import json,sys; print(" ".join(str(r["heldMs"]) for r in json.load(open(sys.argv[1]))["rows"]))' "$W/out.json" 2>&1 || echo "<no record>"; }
rm -f "$W/out.json"; probe "$G" GRACES="10 20"
[[ $rc != 0 && "$(record)" == "<no record>" ]] && ok "the grace probe writes no record when the namespace cannot be created" || bad "no namespace: exit $rc, record: $(record)"
rm -f "$W/out.json"; probe "$G" STUB_MODE=answer GRACES="10 20" STUB_NEVER_RUNS=1
[[ $rc != 0 && "$(record)" == "<no record>" ]] && ok "the grace probe writes no record when no Pod ever ran" || bad "no Pod ran: exit $rc, record: $(record)"
rm -f "$W/out.json"; probe "$G" STUB_MODE=answer GRACES=120 STUB_DELETE_FAILS=1
[[ $rc != 0 && "$(record)" == "<no record>" ]] && ok "the grace probe writes no record when the delete failed" || bad "a failed delete: exit $rc, record: $(record)"
rm -f "$W/out.json"; probe "$G" STUB_MODE=answer GRACES=120 STUB_NEVER_GONE=1
[[ $rc != 0 && "$(record)" == "<no record>" ]] && ok "the grace probe writes no record, and no hold below zero, when the Pod was never seen to go" || bad "a Pod that never goes: exit $rc, record: $(record)"
rm -f "$W/out.json"; probe "$G" STUB_MODE=answer GRACES=120 STUB_READ_ERRORS=3
polls=$(cat "$CALLS.polls" 2>/dev/null || echo 0)
[[ $rc == 0 && "$polls" == 4 && "$(record)" =~ ^[0-9]+$ ]] && ok "three failed reads do not end the measurement: the hold ends at the fourth read, which says NotFound" || bad "three failed reads: exit $rc, $polls poll(s), record: $(record)"
rm -f "$W/out.json"; probe "$G" STUB_MODE=answer GRACES=120 STUB_READ_ERRORS=3 STUB_READ_ERROR_TEXT='error: context "kind-platform" was not found for specified context'
polls=$(cat "$CALLS.polls" 2>/dev/null || echo 0)
[[ $rc == 0 && "$polls" == 4 ]] && ok "a failed read whose text says 'not found' does not end the measurement either" || bad "failed reads that say not found: exit $rc, $polls poll(s), record: $(record)"

# --- the node probe sends its fault to one container, and only to a node of the cluster its context names
N=hack/chaos-fr004-degraded-node.sh
probe "$N" STUB_NODE_CLUSTER=other
[[ $rc != 0 ]] && ! grep -q '^docker exec' "$CALLS" && grep -q "is a node of the kind cluster 'other'" "$W/stderr" && ok "the node probe refuses a container of another cluster and runs nothing in it, its cleanup included" || bad "a node of another cluster: exit $rc, docker: $(grep '^docker' "$CALLS" | tr '\n' ';')"
probe "$N" STUB_NODE_CLUSTER=
[[ $rc != 0 ]] && ! grep -q '^docker exec' "$CALLS" && ok "the node probe refuses when no container carries the node's name" || bad "no such container: exit $rc, docker: $(grep '^docker' "$CALLS" | tr '\n' ';')"
probe "$N" KCTX=kind-alt NODE=alt-worker2 STUB_NODE_CLUSTER=alt
execs=$(grep -c '^docker exec' "$CALLS"); ours=$(grep -c '^docker exec alt-worker2 ' "$CALLS")
[[ "$execs" -gt 0 && "$execs" == "$ours" ]] && ok "with another kind context every docker exec goes to the node named, and none to a node of the default cluster" || bad "another context: $ours of $execs docker exec call(s) name alt-worker2: $(grep '^docker exec' "$CALLS" | tr '\n' ';')"

probe "$N" KCTX=kind-alt CLUSTER=platform STUB_NODE_CLUSTER=platform
[[ $rc != 0 ]] && ! grep -q '^docker' "$CALLS" && ok "the node probe refuses a CLUSTER that is not the context's" || bad "CLUSTER against the context: exit $rc, docker: $(grep '^docker' "$CALLS" | tr '\n' ';')"

# --- the SLO lab reads the reused cluster's kubeconfig before it writes to it
mkdir -p "$W/slo/hack"; cp -r hack/slo-autoscaling.sh hack/lib "$W/slo/hack/"
CALLS="$W/calls"; : >"$CALLS"
(cd "$W/slo" && PATH="$W/bin:$PATH" CALLS="$CALLS" STUB_KIND_CLUSTERS=slo-autoscaling STUB_MODE=answer REUSE_CLUSTER=1 timeout 60 bash hack/slo-autoscaling.sh up >"$W/stdout" 2>"$W/stderr")
exported=$(grep -n '^kind export kubeconfig --name slo-autoscaling --kubeconfig ' "$CALLS" | head -n 1 | cut -d: -f1)
first_write=$(grep -n '^kind load \|^kubectl .* apply ' "$CALLS" | head -n 1 | cut -d: -f1)
[[ -n "$exported" && -n "$first_write" && "$exported" -lt "$first_write" ]] && ok "a reused SLO cluster's kubeconfig is exported before the first image load or apply" || bad "the reused SLO cluster: export at line ${exported:-none}, first write at line ${first_write:-none}"

# --- a library is sourced before the script changes directory
for s in hack/m7-evidence-trail.sh hack/m6-kind-e2e.sh hack/m1-m4-kind-e2e.sh hack/m5b-gateway-path.sh; do
  late=$(awk '/^cd /{moved=1} moved && /^\. "\$\(dirname "\$0"\)/{print FILENAME ":" FNR}' "$s")
  [[ -z "$late" ]] && ok "$s sources nothing by a path relative to \$0 after its cd" || bad "$s sources a library by \$0 after changing directory, so a relative start fails: $late"
done

# --- a run's transcript is its own
(
  . hack/lib/run-log.sh
  cd "$W" || exit 1
  a=$(rl_new_log t) || exit 1
  b=$(rl_new_log t "$W/given/x.log") || exit 1
  [[ -f "$a" && "$a" == tmp/t/*/evidence.log && -f "$b" ]] || { echo "FAIL: new transcripts were [$a] and [$b]"; exit 1; }
  echo kept >"$b"
  rl_new_log t "$b" >/dev/null 2>&1 && { echo "FAIL: a transcript that exists was handed out again"; exit 1; }
  [[ "$(cat "$b")" == kept ]] || { echo "FAIL: a refused transcript was emptied"; exit 1; }
  # A path that the existence check passes and that is not free: a link to nowhere.
  # A plain redirection writes through it, and that is also what the second of two racing runs did to the first one's file.
  ln -s "$W/given/elsewhere.log" "$W/given/raced.log"
  rl_new_log t "$W/given/raced.log" >/dev/null 2>&1 && { echo "FAIL: a transcript was opened without exclusive creation"; exit 1; }
  [[ ! -e "$W/given/elsewhere.log" ]] || { echo "FAIL: the refused transcript was written through"; exit 1; }
  RUN_LOG_ROOT="$W/taken" ; mkdir -p "$W/taken/t"
  date() { echo 20260101T000000Z; }
  RUN_LOG_ROOT="$W/taken" rl_new_log t >/dev/null || exit 1
  RUN_LOG_ROOT="$W/taken" rl_new_log t >/dev/null 2>&1 && { echo "FAIL: a run directory that exists was handed out again"; exit 1; }
  exit 0
) && ok "a run gets a new transcript, and one that exists is refused and left as it was" || fails=$((fails + 1))

[[ $fails == 0 ]] || { echo "$fails check(s) failed"; exit 1; }
echo "all checks passed"
