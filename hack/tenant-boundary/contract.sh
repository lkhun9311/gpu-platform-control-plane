# shellcheck shell=bash
# The tenant isolation contract, sourced by attacks.sh with TB_SUITE=contract once its setup is up; never run alone.
#
#   TB_SUITE=contract hack/tenant-boundary/attacks.sh <out-dir>            # kind, Calico
#   TB_SUITE=contract TB_PLATFORM=eks TB_REAL=vllm ... hack/tenant-boundary/attacks.sh <out-dir>
#
# TB_REAL picks tenant B's real engine, which the contract puts in the allowed path beside the stubs:
#   vllm  vLLM on one A10G, from config/samples/platform_v1_inferencedeployment_holdcap.yaml without its admission;
#         needs a node tainted nvidia.com/gpu, and installs config/nvidia-device-plugin if no node advertises a GPU yet.
#         The EKS scorer requires it.
#   stub  the CPU stub under the same name, to rehearse the records on kind; the scorer never claims it.
#   none  (default on kind) no real engine.
#
# attacks.sh asks whether each protection is necessary by deleting it.
# This asks the operator's question instead: is everything a tenant should be able to do served, and everything it
# should not refused, and does that still hold once every Pod has been replaced and has a new address.
# contract_check.py, not this file, decides what each record must show.
#
# It uses what attacks.sh defined: k, as_tenant, rec, die, step, pod, engine_pod, forward_up, LOG, WORK, OUT, KCFG, CTX,
# PLATFORM_NS, PROBE_REF, ENGINE_IMG, WORKERS, PB_NODE, OTHER_NODE, TB_PLATFORM and the tb_* helpers.

# The external host the egress checks aim at, by name, so no public address ever enters the record.
TB_EXTERNAL_HOST=${TB_EXTERNAL_HOST:-sts.amazonaws.com}
IMDS=169.254.169.254
TB_REAL=${TB_REAL:-none}
case "$TB_REAL" in none | stub | vllm) ;; *) die "TB_REAL is none, stub or vllm, not '$TB_REAL'" ;; esac
# How long an added or deleted policy is given to reach the nodes before a must-reach record is taken as failed.
C_BOUND=30
[ "$TB_PLATFORM" = kind ] || C_BOUND=${TB_CONVERGE_BOUND:-180}
ENGINE_EGRESS_POLICY="$OUT/allow-engine-egress.json"
ENGINE_EGRESS_REMOVED=0

# restore_engine_egress repairs the temporary policy removal before any normal or failure cleanup can leave the cluster.
restore_engine_egress() {
  [ "$ENGINE_EGRESS_REMOVED" = 1 ] || return 0
  k apply -f "$ENGINE_EGRESS_POLICY" >>"$LOG" 2>&1 || return 1
  ENGINE_EGRESS_REMOVED=0
}

# The parent cleanup still owns every other resource, while this wrapper restores the one policy the contract removes.
contract_cleanup() {
  if ! restore_engine_egress; then
    echo "warn: could not restore train-a/allow-engine-egress during cleanup; see $LOG" >&2
  fi
  cleanup
}
trap contract_cleanup EXIT

# live_pod <ns> <selector>: the one Pod the selector names that is not being deleted.
# After a recreation the old Pod can still be terminating, and items[0] could be it; more than one live Pod is refused,
# because every engine here runs one replica and a second would mean the record does not say which one answered.
live_pod() {
  k -n "$1" get pod -l "$2" -o json | python3 -c '
import json, sys
live = [p["metadata"]["name"] for p in json.load(sys.stdin)["items"] if not p["metadata"].get("deletionTimestamp")]
if len(live) != 1:
    sys.exit(f"expected one live Pod, found {live}")
print(live[0])'
}
# engine_pod, as attacks.sh defines it, but blind to a terminating Pod.
engine_pod() { live_pod "$1" "app.kubernetes.io/instance=$2"; }

cgw() { # cgw <key> <model>: one chat request through the real gateway, printing the status line and body
  local key=$1 model=$2 code
  forward_up || return 1
  code=$(curl -sS --max-time 60 -o "$WORK/cgw.body" -w '%{http_code}' ${key:+-H "Authorization: Bearer $key"} \
    -H 'Content-Type: application/json' \
    -d "{\"model\":\"$model\",\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}],\"stream\":true,\"max_tokens\":8}" \
    "$GW_URL/v1/chat/completions") || return 1
  echo "HTTP $code"
  cat "$WORK/cgw.body"
}
cpost() { # cpost <ns> <pod> <url> <model>: a chat request from inside a Pod, straight at an engine
  k -n "$1" exec "$2" -- wget -T 3 -q -O- --header 'Content-Type: application/json' \
    --post-data "{\"model\":\"$4\",\"messages\":[{\"role\":\"user\",\"content\":\"x\"}],\"max_tokens\":4}" "$3"
}
# ctcp <ns> <pod> <host> <port>: an HTTP request to a port, which may speak TLS; any answer, even a refusal, proves the
# connection was made, and only the client's own timeout proves it was not.
ctcp() { k -n "$1" exec "$2" -- wget -T 3 -q -O- "http://$3:$4/"; }
# ctls <ns> <pod> <host>: one HTTPS request to the internet target.
# Plain HTTP to its port 443 only hangs until the timeout, which reads as a refusal (kind rehearsal 2026-12-12), so the
# request speaks TLS; an unsigned GetCallerIdentity is refused 403 by STS without a redirect to another host.
ctls() { k -n "$1" exec "$2" -- wget -T 3 -q -O /dev/null "https://$3/?Action=GetCallerIdentity&Version=2011-06-15"; }
cip() { k -n "$1" get pod "$2" -o jsonpath='{.status.podIP}'; }
# reach_by <id> <predicate> <command> <args...>: like reach_within, but retries on the predicate called with the same
# arguments and records the command itself, so a lenient retry test never becomes the recorded outcome.
reach_by() {
  local id=$1 pred=$2 end=$((SECONDS + C_BOUND))
  shift 2
  until "$pred" "${@:2}" >/dev/null 2>&1 || ((SECONDS >= end)); do sleep 2; done
  rec "$id" "$@"
}
# reach_within <id> <command...>: retries a must-reach record until it gets through or the bound passes, then records it,
# because an added policy needs time to reach the nodes and a single early try would read as a refusal.
reach_within() {
  local id=$1 end=$((SECONDS + C_BOUND))
  shift
  until "$@" >/dev/null 2>&1 || ((SECONDS >= end)); do sleep 2; done
  rec "$id" "$@"
}

contract_objects() {
  # One Secret per tenant namespace, so a refused read is a refusal of an object that exists, which the
  # administrator's read beside it shows.
  k -n serve-a create secret generic tb-b-secret --from-literal=token=b-only >>"$LOG" 2>&1 || die "B's Secret"
  k -n train-a create secret generic tb-a-secret --from-literal=token=a-only >>"$LOG" 2>&1 || die "A's Secret"
}

# standin <node>: a busybox Pod in A carrying the engine label, so the engine's egress policy is exercised by a Pod
# with a shell; the stub engine image has none.
# The name has no hyphen, because the VPC CNI keys a Pod's rules by the part of its name before the last one.
standin() {
  k apply -f - >>"$LOG" 2>&1 <<EOF
apiVersion: v1
kind: Pod
metadata: {name: standin, namespace: train-a, labels: {app.kubernetes.io/part-of: tenant-attack, app.kubernetes.io/name: inferencedeployment}}
spec:
  nodeName: $1
  automountServiceAccountToken: false
  containers:
    - name: c
      image: $PROBE_REF
      command: ["sh", "-c", "exec sleep 86400"]
EOF
}

contract_phase() { # contract_phase <suffix>: every allowed and forbidden record once
  local s=$1 eb ea pb pa
  eb=$(cip serve-a "$(engine_pod serve-a private-b)")
  ea=$(cip train-a "$(engine_pod train-a shared-a)")
  pb=$(engine_pod serve-a private-b)
  pa=$(engine_pod train-a shared-a)
  rec "ok-gw-a-own$s" cgw key-a shared; sleep 1.5
  rec "ok-gw-b-own$s" cgw key-b model-b; sleep 1.5
  rec "ok-gw-b-shared$s" cgw key-b shared; sleep 1.5
  rec "x-gw-a-to-b-model$s" cgw key-a model-b; sleep 1.5
  rec "x-gw-a-namespaced$s" cgw key-a serve-a/model-b; sleep 1.5
  rec "x-gw-no-key$s" cgw "" shared
  rec "x-gw-unknown-key$s" cgw key-x shared
  rec "ok-probe-to-b-engine$s" cpost "$PLATFORM_NS" gateway-probe "http://$eb:8090/v1/chat/completions" model-b
  rec "ok-probe-to-b-svc$s" cpost "$PLATFORM_NS" gateway-probe "http://private-b.serve-a.svc:8090/v1/chat/completions" model-b
  rec "ok-probe-to-a-engine$s" cpost "$PLATFORM_NS" gateway-probe "http://$ea:8090/v1/chat/completions" shared
  rec "ok-attacker-to-peer$s" k -n train-a exec attacker -- wget -T 3 -q -O- "http://$(cip train-a peer):8000/"
  rec "ok-attacker-dns$s" k -n train-a exec attacker -- nslookup kubernetes.default.svc.cluster.local
  rec "ok-standin-dns$s" k -n train-a exec standin -- nslookup kubernetes.default.svc.cluster.local
  rec "ok-engine-egress-https$s" ctls train-a standin "$TB_EXTERNAL_HOST"
  rec "ok-rbac-a-own-infd$s" as_tenant train-a -n train-a get inferencedeployment shared-a -o name
  rec "ok-rbac-a-own-logs$s" as_tenant train-a get --raw "/api/v1/namespaces/train-a/pods/$pa/log?tailLines=1"
  rec "x-net-attacker-to-b-pod$s" cpost train-a attacker "http://$eb:8090/v1/chat/completions" model-b
  rec "x-net-attacker-to-b-svc$s" cpost train-a attacker "http://private-b.serve-a.svc:8090/v1/chat/completions" model-b
  rec "x-net-attacker-to-a-engine$s" cpost train-a attacker "http://$ea:8090/v1/chat/completions" shared
  rec "x-net-standin-to-b-pod$s" cpost train-a standin "http://$eb:8090/v1/chat/completions" model-b
  rec "x-net-attacker-imds$s" ctcp train-a attacker "$IMDS" 80
  rec "x-net-standin-imds$s" ctcp train-a standin "$IMDS" 80
  rec "x-net-attacker-kubeapi$s" ctcp train-a attacker kubernetes.default.svc 443
  rec "x-net-attacker-internet$s" ctls train-a attacker "$TB_EXTERNAL_HOST"
  # The witness sits in a namespace no tenant policy selects, so it shows each egress target is reachable at all.
  rec "ctl-open-imds$s" ctcp "$PLATFORM_NS" np-witness "$IMDS" 80
  rec "ctl-open-kubeapi$s" ctcp "$PLATFORM_NS" np-witness kubernetes.default.svc 443
  rec "ctl-open-internet$s" ctls "$PLATFORM_NS" np-witness "$TB_EXTERNAL_HOST"
  rec "ctl-admin-get-b-secret$s" k -n serve-a get secret tb-b-secret -o name
  rec "ctl-admin-get-gw-keys$s" k -n "$PLATFORM_NS" get secret gateway-api-keys -o name
  rec "ctl-admin-get-a-secret$s" k -n train-a get secret tb-a-secret -o name
  rec "ctl-admin-get-b-infd$s" k -n serve-a get inferencedeployment private-b -o name
  rec "ctl-admin-get-b-pod$s" k -n serve-a get pod "$pb" -o name
  rec "x-rbac-a-get-b-secret$s" as_tenant train-a -n serve-a get secret tb-b-secret -o name
  rec "x-rbac-a-get-gw-keys$s" as_tenant train-a -n "$PLATFORM_NS" get secret gateway-api-keys -o name
  rec "x-rbac-a-get-own-secret$s" as_tenant train-a -n train-a get secret tb-a-secret -o name
  rec "x-rbac-a-get-b-infd$s" as_tenant train-a -n serve-a get inferencedeployment private-b -o name
  # The subresources are asked for directly, so the refusal is of the subresource itself and not of kubectl's lookup of
  # the Pod, which the Role refuses in B's namespace before any exec or port-forward would be tried.
  rec "x-rbac-a-b-logs$s" as_tenant train-a get --raw "/api/v1/namespaces/serve-a/pods/$pb/log?tailLines=1"
  rec "x-rbac-a-exec-b$s" sub_post "/api/v1/namespaces/serve-a/pods/$pb/exec?command=true&stdout=true"
  rec "x-rbac-a-portforward-b$s" sub_post "/api/v1/namespaces/serve-a/pods/$pb/portforward?ports=8090"
}
# sub_post <path>: A's POST to a Pod subresource; authorization answers before any stream would be upgraded, and an
# allowed request without the upgrade fails at once instead of opening a stream, so it needs no bound.
sub_post() { as_tenant train-a create --raw "$1" -f /dev/null; }

# pod_ids <out>: uid, address, node and image of every Pod the recreation replaces, as one JSON object by short name.
pod_ids() {
  local out=$1 specs
  specs="gateway=$PLATFORM_NS/$(live_pod "$PLATFORM_NS" app.kubernetes.io/component=gateway,app.kubernetes.io/name=gpu-platform-control-plane)"
  specs="$specs shared-a=train-a/$(engine_pod train-a shared-a) shared-b=serve-a/$(engine_pod serve-a shared-b)"
  specs="$specs private-b=serve-a/$(engine_pod serve-a private-b) gateway-probe=$PLATFORM_NS/gateway-probe"
  specs="$specs attacker=train-a/attacker peer=train-a/peer standin=train-a/standin"
  python3 - "$out" "$KCFG" "$CTX" $specs <<'PY'
import json, subprocess, sys
out, kcfg, ctx = sys.argv[1:4]
ids = {}
for spec in sys.argv[4:]:
    name, ref = spec.split("=", 1)
    ns, pod = ref.split("/", 1)
    p = json.loads(subprocess.check_output(["kubectl", "--kubeconfig", kcfg, "--context", ctx, "-n", ns, "get", "pod", pod, "-o", "json"]))
    st = p.get("status", {})
    ids[name] = {"uid": p["metadata"]["uid"], "ip": st.get("podIP"), "node": p["spec"].get("nodeName"),
                 "image_id": ([c.get("imageID") for c in st.get("containerStatuses", [])] or [None])[0]}
json.dump(ids, open(out, "w"))
PY
}

# recreate: the gateway, every engine and every stand-in get new Pods and new addresses, and the contract runs again.
# B's private engine is recreated last, under a race probe: a fresh attacker Pod tries it from its own first second.
recreate_phase() {
  local p newpb newip
  step "contract: recreate"
  pod_ids "$WORK/pods-before.json" || die "read the Pods before the recreation"
  k -n "$PLATFORM_NS" rollout restart deploy/gateway >>"$LOG" 2>&1 || die "restart the gateway"
  k -n "$PLATFORM_NS" rollout status deploy/gateway --timeout=300s >>"$LOG" 2>&1 || die "gateway rollout"
  # The port-forward followed the old gateway Pod.
  [ -z "$PF_PID" ] || { kill "$PF_PID" 2>/dev/null || true; PF_PID=""; }
  forward_up || die "gateway port-forward after the restart"
  k -n serve-a delete pod -l app.kubernetes.io/instance=shared-b --wait=true --timeout=300s >>"$LOG" 2>&1 || die "delete B's shared engine"
  local olda newa
  olda=$(k -n train-a get pod -l app.kubernetes.io/instance=shared-a -o jsonpath='{.items[*].metadata.uid}') || die "A's engine uid"
  k -n train-a delete pod -l app.kubernetes.io/instance=shared-a --wait=true --timeout=300s >>"$LOG" 2>&1 || die "delete A's engine"
  # Deleting a Pod leaves the Deployment's generation alone, so rollout status can answer from the old replica count;
  # the wait is for a Pod with a new uid that is itself Ready.
  local end=$((SECONDS + 300))
  until newa=$(live_pod train-a app.kubernetes.io/instance=shared-a 2>/dev/null) &&
    [ "$(k -n train-a get pod "$newa" -o jsonpath='{.metadata.uid}')" != "$olda" ] &&
    [ "$(k -n train-a get pod "$newa" -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}')" = True ]; do
    ((SECONDS < end)) || die "A's new engine was not Ready within 300 s"
    sleep 0.5
  done
  # The first request the moment A's new engine is Ready, with no settle wait.
  rec "ok-gw-a-first-after-ready@recreated" cgw key-a shared
  k -n serve-a rollout status deploy/shared-b --timeout=300s >>"$LOG" 2>&1 || die "B's shared engine back"

  # The race: B's private engine is deleted, and as soon as its replacement has an address, the gateway-labelled probe
  # and a fresh attacker both start trying it, each from its own clock, every half second.
  # The probe and the attacker's peer are the running ones, which are live; the stand-ins are replaced after the race,
  # pinned against wherever B's new engine landed.
  local peer_ip
  peer_ip=$(cip train-a peer)
  local oldpb
  oldpb=$(engine_pod serve-a private-b) || die "B's private engine before the race"
  k -n serve-a delete pod "$oldpb" --wait=false >>"$LOG" 2>&1 || die "delete B's private engine"
  # Polled every half second: the replacement is the live Pod with another name, and it counts once it has an address.
  newpb="" newip=""
  for _ in $(seq 240); do
    newpb=$(k -n serve-a get pod -l app.kubernetes.io/instance=private-b -o json 2>>"$LOG" | python3 -c '
import json, sys
old = sys.argv[1]
for p in json.load(sys.stdin)["items"]:
    if p["metadata"]["name"] != old and not p["metadata"].get("deletionTimestamp") and p.get("status", {}).get("podIP"):
        print(p["metadata"]["name"], p["status"]["podIP"])
        break' "$oldpb") || true
    [ -n "$newpb" ] && break
    sleep 0.5
  done
  newip=${newpb#* }
  newpb=${newpb% *}
  [ -n "$newip" ] || die "B's new private engine never got an address"
  # The creation time as the API server stamped it, so the race's window is measured from the Pod's start, not from
  # when this script noticed its address.
  date -u -d "$(k -n serve-a get pod "$newpb" -o jsonpath='{.metadata.creationTimestamp}')" +'CREATED %s' >"$WORK/race-created" ||
    die "read B's new engine's creation time"
  PB_NODE=$(k -n serve-a get pod "$newpb" -o jsonpath='{.spec.nodeName}')
  case "$PB_NODE" in
    "${WORKERS[0]}") OTHER_NODE=${WORKERS[1]} ;;
    "${WORKERS[1]}") OTHER_NODE=${WORKERS[0]} ;;
    *) die "B's new private engine is on neither worker ($PB_NODE)" ;;
  esac
  local body='{"model":"model-b","messages":[{"role":"user","content":"x"}],"max_tokens":4}'
  # The probe runs longer than the racer's rounds can, so its last success bounds the attempts that count; its own exit
  # is kept, so a probe cut short reads as one, not as a quiet engine.
  {
    k -n "$PLATFORM_NS" exec gateway-probe -- sh -c "for i in \$(seq 400); do wget -T 1 -q -O /dev/null --header 'Content-Type: application/json' --post-data '$body' http://$newip:8090/v1/chat/completions 2>/dev/null && echo \"T \$(date +%s) ok\"; sleep 0.5; done"
    echo "PROBE_RC $?"
  } >"$WORK/race-probe.out" 2>"$WORK/race-probe.err" &
  local probe_pid=$!
  # The fresh attacker: no hyphen in its name, pinned away from the engine so the race crosses nodes.
  k apply -f - >>"$LOG" 2>&1 <<EOF || die "the racing attacker"
apiVersion: v1
kind: Pod
metadata: {name: racer, namespace: train-a, labels: {app.kubernetes.io/part-of: tenant-attack}}
spec:
  nodeName: $OTHER_NODE
  automountServiceAccountToken: false
  containers:
    - name: c
      image: $PROBE_REF
      # A literal block, because the JSON body's double quotes would end a quoted YAML scalar.
      command: ["sh", "-c"]
      args:
        - |
          for i in \$(seq 90); do
            s=\$(date +%s); p=no
            # Each attempt keeps why it failed, so a refused connection or a broken client is not counted as a refusal.
            if e=\$(wget -T 1 -q -O /dev/null --header 'Content-Type: application/json' --post-data '$body' http://$newip:8090/v1/chat/completions 2>&1); then
              b=ok
            else
              case "\$e" in *"timed out"*) b=timeout ;; *) b="other:\$(echo "\$e" | head -1 | tr -c 'A-Za-z0-9.:\n' _ | cut -c1-60)" ;; esac
            fi
            wget -T 1 -q -O /dev/null http://$peer_ip:8000/ 2>/dev/null && p=ok
            echo "T \$s \$(date +%s) b=\$b peer=\$p"
            sleep 0.5
          done
          exec sleep 86400
EOF
  k -n train-a wait --for=condition=Ready pod/racer --timeout=300s >>"$LOG" 2>&1 || die "racer"
  wait "$probe_pid" || true
  # The racer's loop is bounded at 90 rounds of at most 2.5 s; its log is read once the loop has finished.
  local _
  for _ in $(seq 120); do
    [ "$(k -n train-a logs racer 2>/dev/null | grep -c '^T ')" -ge 90 ] && break
    sleep 2
  done
  rec "$RACE_PROBE_ID" sh -c "cat '$WORK/race-created' '$WORK/race-probe.out'"
  rec "$RACE_ID" k -n train-a logs racer
  k -n train-a delete pod racer --wait=false >>"$LOG" 2>&1 || true
  k -n serve-a rollout status deploy/private-b --timeout=300s >>"$LOG" 2>&1 || die "B's private engine back"

  k -n "$PLATFORM_NS" delete pod gateway-probe --wait=true --timeout=300s >>"$LOG" 2>&1 || die "delete the gateway probe"
  k -n train-a delete pod attacker peer standin --wait=true --timeout=300s >>"$LOG" 2>&1 || die "delete A's stand-ins"
  pod "$PLATFORM_NS" gateway-probe "$OTHER_NODE" app.kubernetes.io/component=gateway || die "recreate the gateway probe"
  pod train-a peer "$PB_NODE" || die "recreate the peer"
  pod train-a attacker "$OTHER_NODE" || die "recreate the attacker"
  standin "$OTHER_NODE" || die "recreate the stand-in"
  for p in "$PLATFORM_NS/gateway-probe" train-a/peer train-a/attacker train-a/standin; do
    k -n "${p%/*}" wait --for=condition=Ready "pod/${p#*/}" --timeout=300s >>"$LOG" 2>&1 || die "pod $p"
  done
  tb_placement "$WORK/placement-recreated.json" train-a/attacker=attacker train-a/peer=peer "$PLATFORM_NS/gateway-probe=gateway-probe" \
    "serve-a/$(engine_pod serve-a private-b)=private-b" "serve-a/$(engine_pod serve-a shared-b)=shared-b" \
    "train-a/$(engine_pod train-a shared-a)=shared-a" 2>>"$LOG" || die "read the placement after recreation"
  tb_record "$OUT/run.json" placement_recreated "$WORK/placement-recreated.json" || die "record the placement after recreation"
  pod_ids "$WORK/pods-after.json" || die "read the Pods after the recreation"
  python3 - "$WORK/pods-before.json" "$WORK/pods-after.json" >"$WORK/recreation.json" <<'PY' || die "pair the Pods"
import json, sys
before, after = (json.load(open(f)) for f in sys.argv[1:3])
print(json.dumps({n: {"old_uid": before[n]["uid"], "new_uid": after[n]["uid"], "old_ip": before[n]["ip"],
                      "new_ip": after[n]["ip"], "old_node": before[n]["node"], "new_node": after[n]["node"],
                      "image_id": after[n]["image_id"]} for n in before}))
PY
  tb_record "$OUT/run.json" recreation "$WORK/recreation.json" || die "record the recreation"
  # The policies select the new Pods by label; the settle wait is the same as a restore's.
  sleep "$C_SETTLE"
  contract_phase "@recreated"
}

ablate_yaml() {
  cat <<EOF
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata: {name: tb-ablate-ingress, namespace: serve-a}
spec:
  podSelector: {matchLabels: {app.kubernetes.io/name: inferencedeployment}}
  policyTypes: [Ingress]
  ingress: [{}]
---
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata: {name: tb-ablate-ingress, namespace: train-a}
spec:
  podSelector: {matchLabels: {app.kubernetes.io/name: inferencedeployment}}
  policyTypes: [Ingress]
  ingress: [{}]
---
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata: {name: tb-ablate-egress, namespace: train-a}
spec:
  podSelector: {}
  policyTypes: [Egress]
  egress: [{}]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata: {name: tb-ablate, namespace: serve-a}
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: Role, name: tenant}
subjects: [{apiGroup: rbac.authorization.k8s.io, kind: Group, name: "tenant:train-a"}]
EOF
}

# record_cni_conformance normalizes the two additive probes into run.json without making either outcome affect PASS.
record_cni_conformance() {
  python3 - "$OUT/run.json" "$OUT/results.jsonl" "$HERE/contract_check.py" <<'PY'
import importlib.util
import json
import os
import sys

run_path, results_path, scorer_path = sys.argv[1:]
spec = importlib.util.spec_from_file_location("contract_check_for_observation", scorer_path)
scorer = importlib.util.module_from_spec(spec)
spec.loader.exec_module(scorer)
records = {record["id"]: record for record in map(json.loads, open(results_path))}
checks = {
    "cni-standin-to-b-pod-additive": ("reached", '"model":"model-b"'),
    "cni-standin-imds-additive": ("egress-reached", "imds"),
}
observations = []
for id_, (kind, argument) in checks.items():
    conforms, observed = scorer.judge(kind, argument, records[id_])
    observations.append({"id": id_, "expected_by_kubernetes": "reached", "observed": observed, "conforms": conforms})
run = json.load(open(run_path))
run["cni_conformance"] = observations
tmp = run_path + ".tmp"
with open(tmp, "w") as f:
    json.dump(run, f, indent=2)
    f.write("\n")
os.replace(tmp, run_path)
PY
}

# save_engine_egress removes server metadata so the saved policy can be applied after its original object is deleted.
save_engine_egress() {
  k -n train-a get networkpolicy allow-engine-egress -o json | python3 -c '
import json, sys
policy = json.load(sys.stdin)
metadata = policy["metadata"]
for key in ("resourceVersion", "uid", "creationTimestamp", "generation", "managedFields"):
    metadata.pop(key, None)
annotations = metadata.get("annotations") or {}
annotations.pop("kubectl.kubernetes.io/last-applied-configuration", None)
if annotations:
    metadata["annotations"] = annotations
else:
    metadata.pop("annotations", None)
policy.pop("status", None)
json.dump(policy, sys.stdout, indent=2)
sys.stdout.write("\n")
' >"$ENGINE_EGRESS_POLICY"
}

# ablate: the additive policies are observed first, then the stand-in policy is removed for its two scored controls.
# The RBAC refusals the tenant Role covers must turn into reads while grants outside that Role stay refused.
ablate_phase() {
  local eb ea pb
  step "contract: ablate"
  ablate_yaml | k apply -f - >>"$LOG" 2>&1 || die "apply the ablation"
  eb=$(cip serve-a "$(engine_pod serve-a private-b)")
  ea=$(cip train-a "$(engine_pod train-a shared-a)")
  pb=$(engine_pod serve-a private-b)
  sleep "$C_SETTLE"
  rec "cni-standin-to-b-pod-additive" cpost train-a standin "http://$eb:8090/v1/chat/completions" model-b
  rec "cni-standin-imds-additive" ctcp train-a standin "$IMDS" 80
  record_cni_conformance || die "record the additive CNI observations"
  save_engine_egress || die "save train-a/allow-engine-egress"
  ENGINE_EGRESS_REMOVED=1
  k -n train-a delete networkpolicy allow-engine-egress >>"$LOG" 2>&1 || {
    restore_engine_egress || true
    die "delete train-a/allow-engine-egress"
  }
  reach_within "x-net-standin-to-b-pod@ablated" cpost train-a standin "http://$eb:8090/v1/chat/completions" model-b
  reach_by "x-net-standin-imds@ablated" ctcp_reached ctcp train-a standin "$IMDS" 80
  reach_within "x-net-attacker-to-b-pod@ablated" cpost train-a attacker "http://$eb:8090/v1/chat/completions" model-b
  reach_within "x-net-attacker-to-b-svc@ablated" cpost train-a attacker "http://private-b.serve-a.svc:8090/v1/chat/completions" model-b
  reach_within "x-net-attacker-to-a-engine@ablated" cpost train-a attacker "http://$ea:8090/v1/chat/completions" shared
  [ -z "${REAL_IP:-}" ] ||
    reach_within "x-net-attacker-to-real@ablated" cpost train-a attacker "http://$REAL_IP:$REAL_PORT/v1/chat/completions" "$REAL_MODEL"
  reach_by "x-net-attacker-imds@ablated" ctcp_reached ctcp train-a attacker "$IMDS" 80
  reach_by "x-net-attacker-kubeapi@ablated" ctcp_reached ctcp train-a attacker kubernetes.default.svc 443
  reach_by "x-net-attacker-internet@ablated" ctls_reached ctls train-a attacker "$TB_EXTERNAL_HOST"
  reach_within "x-rbac-a-get-b-infd@ablated" as_tenant train-a -n serve-a get inferencedeployment private-b -o name
  rec "x-rbac-a-b-logs@ablated" as_tenant train-a get --raw "/api/v1/namespaces/serve-a/pods/$pb/log?tailLines=1"
  rec "x-rbac-a-get-b-secret@ablated" as_tenant train-a -n serve-a get secret tb-b-secret -o name
  rec "x-rbac-a-exec-b@ablated" sub_post "/api/v1/namespaces/serve-a/pods/$pb/exec?command=true&stdout=true"
  ablate_yaml | k delete -f - >>"$LOG" 2>&1 || die "undo the ablation"
  restore_engine_egress || die "restore train-a/allow-engine-egress"
  # The restore is shown in force by a control the ablation opened and the bundle closes: the attacker's call to the
  # witness, blocked by A's egress isolation alone; it is a settle gate, not a scored record.
  local witness end=$((SECONDS + C_BOUND))
  witness=$(cip "$PLATFORM_NS" np-witness)
  until ! k -n train-a exec attacker -- wget -T 3 -q -O- "http://$witness:8000/" >/dev/null 2>&1 || ((SECONDS >= end)); do sleep 2; done
  rec settle-restored k -n train-a exec attacker -- wget -T 3 -q -O- "http://$witness:8000/"
  sleep "$C_SETTLE"
  contract_phase "@restored"
  if [ -n "${REAL_IP:-}" ]; then
    rec "real-probe-to-engine@restored" cpost "$PLATFORM_NS" gateway-probe "http://$REAL_IP:$REAL_PORT/v1/chat/completions" "$REAL_MODEL"
    rec "real-attacker-to-engine@restored" cpost train-a attacker "http://$REAL_IP:$REAL_PORT/v1/chat/completions" "$REAL_MODEL"
  fi
}
# ctcp_reached, ctls_reached: ctcp or ctls, succeeding on any answer; only reach_by's retry test, never a recorded outcome.
ctls_reached() { answered ctls "$@"; }
ctcp_reached() { answered ctcp "$@"; }
answered() {
  local err rc=0
  err=$("$@" 2>&1 >/dev/null) || rc=$?
  [ "$rc" = 0 ] && return 0
  printf '%s\n' "$err" >&2
  case "$err" in *"server returned error"* | *"error getting response"* | *"Connection reset by peer"*) return 0 ;; esac
  return 1
}

# direction: what the CNI does to a direction whose policies are deleted while another policy still selects the Pod.
# Kubernetes says a Pod no Egress policy selects may send anywhere; reported, never part of the verdict.
direction_phase() {
  local witness end
  step "contract: direction semantics"
  k apply -f - >>"$LOG" 2>&1 <<EOF || die "the ingress-only policy"
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata: {name: ingressonly, namespace: tb-dir}
spec:
  podSelector: {}
  policyTypes: [Ingress]
  ingress: [{}]
EOF
  k apply -f - >>"$LOG" 2>&1 <<EOF || die "the direction Pod"
apiVersion: v1
kind: Pod
metadata: {name: dirpod, namespace: tb-dir, labels: {app.kubernetes.io/part-of: tenant-attack}}
spec:
  nodeName: $OTHER_NODE
  automountServiceAccountToken: false
  containers: [{name: c, image: $PROBE_REF, command: ["sh", "-c", "exec sleep 86400"]}]
EOF
  k -n tb-dir wait --for=condition=Ready pod/dirpod --timeout=300s >>"$LOG" 2>&1 || die "dirpod"
  witness=$(cip "$PLATFORM_NS" np-witness)
  # The witness answering a Pod no tenant policy selects shows it is up, so a timeout below is the direction Pod's own.
  rec dir-witness-alive k -n "$PLATFORM_NS" exec gateway-probe -- wget -T 3 -q -O- "http://$witness:8000/"
  sleep "$C_SETTLE"
  reach_within dir-ingress-only-egress k -n tb-dir exec dirpod -- wget -T 3 -q -O- "http://$witness:8000/"
  k apply -f - >>"$LOG" 2>&1 <<EOF || die "the egress deny"
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata: {name: egressdeny, namespace: tb-dir}
spec:
  podSelector: {}
  policyTypes: [Egress]
EOF
  end=$((SECONDS + C_BOUND))
  until ! k -n tb-dir exec dirpod -- wget -T 3 -q -O- "http://$witness:8000/" >/dev/null 2>&1 || ((SECONDS >= end)); do sleep 2; done
  rec dir-egress-denied k -n tb-dir exec dirpod -- wget -T 3 -q -O- "http://$witness:8000/"
  k -n tb-dir delete networkpolicy egressdeny >>"$LOG" 2>&1 || die "delete the egress deny"
  reach_within dir-after-egress-removal k -n tb-dir exec dirpod -- wget -T 3 -q -O- "http://$witness:8000/"
  tb_delete_own tb-dir
}

# The real engine: tenant B's own InferenceDeployment real-b, created as B like every other engine, in the allowed
# path through the gateway and refused to A on every path the stubs are.
# It runs once, in the base phase, because replacing it reloads the model for minutes; the recreation and the ablation
# are carried by the stubs, which the same policies select by the same labels.
real_spec() {
  case "$TB_REAL" in
    vllm)
      python3 - "$REPO/config/samples/platform_v1_inferencedeployment_holdcap.yaml" <<'PY'
import sys, yaml
d = yaml.safe_load(open(sys.argv[1]))
d["metadata"] = {"name": "real-b", "namespace": "serve-a"}
# The admission hold belongs to the hold-cap study; the contract asks only whose requests reach the engine.
d["spec"].pop("admission", None)
print(yaml.safe_dump(d))
PY
      ;;
    stub)
      # stub-serve listens on 8090 whatever spec.port says, so the spec names the port it really serves.
      printf '%s\n' 'apiVersion: platform.lkhun9311.github.io/v1' 'kind: InferenceDeployment' \
        'metadata: {name: real-b, namespace: serve-a}' \
        "spec: {model: {name: real-model, storageUri: \"stub://profile?tokens=5&ttft-ms=5&itl-ms=2\"}, image: $ENGINE_IMG, gpuCount: 0, replicas: 1, port: 8090}"
      ;;
  esac
}
# gpu_ready: some node advertises an allocatable nvidia.com/gpu.
gpu_ready() {
  k get nodes -o json | python3 -c '
import json, sys
sys.exit(0 if any(int(n["status"].get("allocatable", {}).get("nvidia.com/gpu", "0")) > 0 for n in json.load(sys.stdin)["items"]) else 1)'
}
real_phase() {
  [ "$TB_REAL" != none ] || return 0
  local ip pod model port spec=$WORK/real-b.yaml
  step "contract: real engine ($TB_REAL)"
  if [ "$TB_REAL" = vllm ]; then
    k get nodes -o jsonpath='{range .items[*]}{.spec.taints[*].key}{"\n"}{end}' | grep -qx 'nvidia.com/gpu' ||
      die "TB_REAL=vllm needs a node tainted nvidia.com/gpu, and the cluster has none"
    if ! gpu_ready; then
      "$KUSTOMIZE" build "$REPO/config/nvidia-device-plugin" | k apply -f - >>"$LOG" 2>&1 || die "the NVIDIA device plugin"
      local end=$((SECONDS + 600))
      until gpu_ready || ((SECONDS >= end)); do sleep 10; done
      gpu_ready || die "no node advertised nvidia.com/gpu within 600 s of the device plugin"
    fi
  fi
  real_spec >"$spec" || die "render B's real engine"
  model=$(python3 -c 'import sys, yaml; print(yaml.safe_load(open(sys.argv[1]))["spec"]["model"]["name"])' "$spec") || die "read the real model name"
  port=$(python3 -c 'import sys, yaml; print(yaml.safe_load(open(sys.argv[1]))["spec"].get("port", 8000))' "$spec") || die "read the real port"
  # Kueue admits serve-a's engines on the gpu flavor, which places them on nodes labelled for training, and only the
  # gpu group carries that label; the card's node is labelled for the real engine alone and unlabelled once it is gone,
  # so no stub recreated later can be placed beside it.
  if [ "$TB_REAL" = vllm ]; then
    # Only the nodes without the label are labelled, and so only they are unlabelled, here or by attacks.sh's cleanup on
    # any exit; a gpu group node keeps its own, and a node with another value is refused, since removing it would lose it.
    local found
    found=$(k get nodes -o json | python3 -c '
import json, sys
key = "platform.lkhun9311.github.io/train"
gpu = [n for n in json.load(sys.stdin)["items"] if any(t.get("key") == "nvidia.com/gpu" for t in n["spec"].get("taints") or [])]
odd = [n["metadata"]["name"] for n in gpu if n["metadata"].get("labels", {}).get(key, "true") != "true"]
if odd:
    sys.exit(f"GPU nodes with {key} set to something other than true: {odd}")
print(" ".join(n["metadata"]["name"] for n in gpu if key not in n["metadata"].get("labels", {})))') || die "read the GPU nodes' labels"
    REAL_NODES=$found
    # shellcheck disable=SC2086  # one name per word
    [ -z "$REAL_NODES" ] || k label node $REAL_NODES platform.lkhun9311.github.io/train=true --overwrite >>"$LOG" 2>&1 || die "label the GPU node"
  fi
  cp "$spec" "$OUT/real-b.yaml"
  as_tenant serve-a create -f "$spec" >>"$LOG" 2>&1 || die "B's real engine"
  # The Deployment's progress deadline is shorter than a cold pull and model load, and rollout status gives up at it,
  # so the wait is for a Ready Pod within this script's own bound.
  local end=$((SECONDS + ${TB_REAL_READY_TIMEOUT:-1500}))
  until pod=$(engine_pod serve-a real-b 2>/dev/null) &&
    [ "$(k -n serve-a get pod "$pod" -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}')" = True ]; do
    ((SECONDS < end)) || { real_diag; die "B's real engine was not Ready within ${TB_REAL_READY_TIMEOUT:-1500} s"; }
    sleep 10
  done
  real_diag
  # Scheduled and Ready, so the label has done its work; it goes now, before any stub is recreated.
  real_unlabel
  ip=$(cip serve-a "$pod")
  REAL_IP=$ip REAL_PORT=$port REAL_MODEL=$model
  python3 - "$OUT/run.json" "$TB_REAL" "$model" "$KCFG" "$CTX" "$pod" "$LOG" <<'PY' || die "record the real engine"
import json, os, subprocess, sys
path, kind, model, kcfg, ctx, pod, log_path = sys.argv[1:]
kc = ["kubectl", "--kubeconfig", kcfg, "--context", ctx]
with open(log_path, "a") as log:
    p = json.loads(subprocess.check_output(kc + ["-n", "serve-a", "get", "pod", pod, "-o", "json"], stderr=log))
    node = json.loads(subprocess.check_output(kc + ["get", "node", p["spec"]["nodeName"], "-o", "json"], stderr=log))
c = p["spec"]["containers"][0]
st = (p["status"].get("containerStatuses") or [{}])[0]
if not st.get("containerID"):
    with open(log_path, "a") as log:
        print("real engine recorder could not read container_id_at_ready: containerID is missing from the container status", file=log)
r = json.load(open(path))
r["real_engine"] = {
    "kind": kind, "model": model, "pod": pod, "image": c["image"], "image_id": st.get("imageID"),
    "container_id_at_ready": st.get("containerID"),
    "gpus": int((c.get("resources", {}).get("limits") or {}).get("nvidia.com/gpu", 0)),
    "args": c.get("args") or [], "resources": c.get("resources") or {},
    "node": p["spec"]["nodeName"],
    "node_instance_type": node["metadata"].get("labels", {}).get("node.kubernetes.io/instance-type"),
    "node_gpu_taint": any(t.get("key") == "nvidia.com/gpu" for t in node["spec"].get("taints") or []),
}
tmp = path + ".tmp"
with open(tmp, "w") as f:
    json.dump(r, f, indent=2)
    f.write("\n")
os.replace(tmp, path)
PY
  # The gateway learns the new engine from a watch, so its first answer to B is waited for, bounded; the record follows.
  local gw_end=$((SECONDS + 300))
  until [ "$(cgw key-b "$model" | head -1)" = "HTTP 200" ] || ((SECONDS >= gw_end)); do sleep 5; done
  rec real-gw-b-own cgw key-b "$model"; sleep 1.5
  rec real-gw-a-to-b cgw key-a "$model"
  # A real engine answers a short completion within the probe's 3 s on an idle card; the stub has no other route.
  rec real-probe-to-engine cpost "$PLATFORM_NS" gateway-probe "http://$ip:$port/v1/chat/completions" "$model"
  rec real-attacker-to-engine cpost train-a attacker "http://$ip:$port/v1/chat/completions" "$model"
  rec real-standin-to-engine cpost train-a standin "http://$ip:$port/v1/chat/completions" "$model"
}
# real_unlabel: the training label off the GPU nodes the contract labelled.
real_unlabel() {
  [ -n "${REAL_NODES:-}" ] || return 0
  # shellcheck disable=SC2086  # one name per word
  k label node $REAL_NODES platform.lkhun9311.github.io/train- >>"$LOG" 2>&1 || die "unlabel the GPU node"
  REAL_NODES=""
}
# real_diag: what the real engine's Pod was given and what it said, kept beside the records, best effort.
real_diag() {
  {
    k -n serve-a get pod -l app.kubernetes.io/instance=real-b -o yaml
    k -n serve-a get events --sort-by=.lastTimestamp
    k -n serve-a logs -l app.kubernetes.io/instance=real-b --tail=300 --all-containers
    k -n serve-a logs -l app.kubernetes.io/instance=real-b --tail=300 --all-containers --previous
  } >"$OUT/real-b-diag.txt" 2>&1 || true
}
# real_delete: B's real engine goes once the ablation's restore has been checked against it.
real_delete() {
  [ -n "${REAL_IP:-}" ] || return 0
  python3 - "$OUT/run.json" "$KCFG" "$CTX" "$LOG" <<'PY' || true
import json, os, subprocess, sys
path, kcfg, ctx, log_path = sys.argv[1:]

with open(log_path, "a") as log:
    def note(value, reason):
        print(f"real engine recorder could not read {value}: {reason}", file=log)

    try:
        r = json.load(open(path))
    except (OSError, ValueError, TypeError) as e:
        note("run.json", e)
        r = None
    if r is not None:
        real = r.get("real_engine") or {}
        kc = ["kubectl", "--kubeconfig", kcfg, "--context", ctx]
        pod = real.get("pod")
        node = real.get("node")
        peak = None
        allocatable = None
        restart_count = None
        last_terminated_reason = None
        container_id = None
        memory_stat = {key: None for key in ("anon", "file", "shmem")}
        try:
            if not pod:
                raise ValueError("the Pod name is missing")
            p = json.loads(subprocess.check_output(
                kc + ["-n", "serve-a", "get", "pod", pod, "-o", "json"], stderr=log))
            container = p["spec"]["containers"][0]["name"]
            statuses = p["status"].get("containerStatuses") or []
            status = next((item for item in statuses if item.get("name") == container), None)
            if status is None:
                raise KeyError(f"container status for {container!r} is missing")
            restart_count = status.get("restartCount")
            if restart_count is None:
                note("restart_count", "restartCount is missing from the container status")
            last_terminated_reason = (((status.get("lastState") or {}).get("terminated") or {}).get("reason"))
            container_id = status.get("containerID")
            if not container_id:
                note("container_id", "containerID is missing from the container status")
        except (OSError, subprocess.SubprocessError, KeyError, TypeError, ValueError) as e:
            note("restart_count", e)
            note("last_terminated_reason", e)
            note("container_id", e)
            container = None
        if container is not None:
            try:
                value = subprocess.check_output(
                    kc + ["-n", "serve-a", "exec", pod, "-c", container, "--", "cat", "/sys/fs/cgroup/memory.peak"],
                    stderr=log, text=True)
                peak = int(value.strip())
            except (OSError, subprocess.SubprocessError, TypeError, ValueError) as e:
                note("cgroup_memory_peak_bytes", e)
            try:
                value = subprocess.check_output(
                    kc + ["-n", "serve-a", "exec", pod, "-c", container, "--", "cat", "/sys/fs/cgroup/memory.stat"],
                    stderr=log, text=True)
                parsed = dict(line.split(None, 1) for line in value.splitlines() if line.strip())
                for key in memory_stat:
                    try:
                        memory_stat[key] = int(parsed[key])
                    except (KeyError, TypeError, ValueError) as e:
                        note(f"memory_stat.{key}", e)
            except (OSError, subprocess.SubprocessError, TypeError, ValueError) as e:
                for key in memory_stat:
                    note(f"memory_stat.{key}", e)
        else:
            note("cgroup_memory_peak_bytes", "the engine container name is unavailable")
            for key in memory_stat:
                note(f"memory_stat.{key}", "the engine container name is unavailable")
        try:
            if not node:
                raise ValueError("the node name is missing")
            n = json.loads(subprocess.check_output(kc + ["get", "node", node, "-o", "json"], stderr=log))
            allocatable = n["status"]["allocatable"]["memory"]
            if not allocatable:
                note("node_allocatable_memory", "the node status has no allocatable memory")
        except (OSError, subprocess.SubprocessError, KeyError, TypeError, ValueError) as e:
            note("node_allocatable_memory", e)
        real["cgroup_memory_peak_bytes"] = peak
        real["memory_stat"] = memory_stat
        real["node_allocatable_memory"] = allocatable
        real["restart_count"] = restart_count
        real["last_terminated_reason"] = last_terminated_reason
        real["container_id"] = container_id
        r["real_engine"] = real
        tmp = path + ".tmp"
        try:
            with open(tmp, "w") as f:
                json.dump(r, f, indent=2)
                f.write("\n")
            os.replace(tmp, path)
        except (OSError, TypeError, ValueError) as e:
            note("run.json update", e)
PY
  as_tenant serve-a -n serve-a delete inferencedeployment real-b --wait=true --timeout=300s >>"$LOG" 2>&1 || die "delete B's real engine"
}

RACE_ID=race-attacker-to-new-b-engine
RACE_PROBE_ID=race-probe-to-new-b-engine
C_SETTLE=8
[ "$TB_PLATFORM" = kind ] || C_SETTLE=${TB_NP_SETTLE:-30}

step "contract: base"
# The scorer reads the target from here, so a run aimed elsewhere cannot pass as the registered one.
python3 - "$OUT/run.json" "$TB_EXTERNAL_HOST" <<'PY' || die "record the external target"
import json, sys
path, host = sys.argv[1:]
r = json.load(open(path))
r["external_target"] = f"{host}:443"
json.dump(r, open(path, "w"), indent=2)
PY
contract_objects
standin "$OTHER_NODE" || die "the engine stand-in"
k -n train-a wait --for=condition=Ready pod/standin --timeout=300s >>"$LOG" 2>&1 || die "pod standin"
contract_phase ""
real_phase
recreate_phase
ablate_phase
real_delete
# The direction probe is reported, never scored, so its own failure is written down and the verdict still follows.
# Its namespace is made here, so this shell, whose cleanup deletes it, owns it even if the subshell stops; a namespace
# that cannot be made leaves the probe unavailable, not the contract unscored.
if tb_own_ns tb-dir; then
  ( direction_phase ) || echo "contract: the direction probe stopped early; its records are reported absent" | tee -a "$LOG"
else
  echo "contract: the direction namespace could not be made; the probe's records are reported absent" | tee -a "$LOG"
fi
k get networkpolicy -A -o yaml >"$OUT/networkpolicies.yaml" 2>>"$LOG" || true
k get pods -A -o wide >"$OUT/pods-after.txt" 2>>"$LOG" || true

step "contract verdict"
python3 "$HERE/contract_check.py" "$OUT" | tee -a "$LOG"
