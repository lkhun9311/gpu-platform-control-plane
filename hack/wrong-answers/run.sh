#!/usr/bin/env bash
# Runs the wrong-answers study on a cluster that exists (issue 1128); it buys nothing itself.
# Registration: docs/superpowers/specs/2026-12-27-wrong-answers-registration.md
#
# GPU_NODES, the UIDs of the two qualified nodes, is needed by TARGET=eks run, which stops once the cluster has others.
# Usage: TARGET=eks|kind CONTEXT=... OUT=... DEADLINE=<epoch second> CONTROL_API_IMAGE=... hack/wrong-answers/run.sh prepare|run
#   prepare  what needs no GPU: the control API, the tenant's key, the client, the deployment and one answered stream
#   run      the answer set, every cell and the score, stopping at the first cell that is no result
# hack/eks-gitops-session.sh STUDY=wronganswers calls both on EKS, and hack/wrong-answers/rehearse-kind.sh on a kind cluster.
# WRONG_REHEARSAL, WRONG_REHEARSAL_REPS, WRONG_STUB_IMAGE and WRONG_CLIENT_IMAGE belong to the rehearsal, and TARGET=eks refuses them.
set -euo pipefail
cd "$(dirname "$0")/../.."
: "${TARGET:?}" "${CONTEXT:?}" "${OUT:?}" "${DEADLINE:?}" "${CONTROL_API_IMAGE:?}"
# shellcheck source=hack/lib/grpc-tls.sh
. hack/lib/grpc-tls.sh
# shellcheck source=hack/lib/kube-token-issuer.sh
. hack/lib/kube-token-issuer.sh
HERE=hack/wrong-answers
CONTAIN=hack/model-release/contain.py
NS=serve-a NAME=wrong MODEL=wrong-answers API_NS=control-api SYS=gpu-platform-control-plane-system
OWNER_LABEL=platform.lkhun9311.github.io/release-owner
# The root first, because it would put the others' automated sync back.
SYNCED=(gpu-platform-root gpu-platform-operator gpu-platform-gateway gpu-platform-crds)
OBJECT_WAIT_S=300
GRPC_PORT=${GRPC_PORT:-39092}
case "$TARGET" in
  eks)
    [[ "$CONTEXT" != kind-* ]] || { echo "run.sh: TARGET=eks with a kind context" >&2; exit 2; }
    [[ "$CONTROL_API_IMAGE" == *@sha256:* ]] || { echo "run.sh: TARGET=eks needs CONTROL_API_IMAGE by digest" >&2; exit 2; }
    for v in WRONG_REHEARSAL WRONG_REHEARSAL_REPS WRONG_STUB_IMAGE WRONG_CLIENT_IMAGE; do
      [[ -z "${!v:-}" ]] || { echo "run.sh: TARGET=eks refuses $v, which belongs to the rehearsal" >&2; exit 2; }
    done
    OLD_URI=hf://Qwen/Qwen2.5-1.5B-Instruct OLD_REV=989aa7980e4cf806f80c7fef2b1adb7bc71aa306
    NEW_URI=hf://Qwen/Qwen2.5-0.5B-Instruct NEW_REV=7ae557604adf67be50417f59c2c2f167def9a775
    # The hub's own digests of the two weight files, so what each engine loaded is known without asking the platform.
    OLD_SHA=dd924a11b4c220f385b51ffa522daea7c9f3d850e31b162bb5661df483c6d3ee
    NEW_SHA=fdf756fa7fcbe7404d5c60e26bff1a0c8b8aa1f72ced49e7dd0210fe288fb7fe
    # A commit the repository does not have, so the engine ends before it loads anything.
    BAD_URI=$NEW_URI BAD_REV=0000000000000000000000000000000000000000
    CLIENT_IMAGE=docker.io/library/python:3.12-slim@sha256:5b5fe805d367f8f5a359ded6ab2652b7f9a206453ee6ee789c0045ba6ec15016
    ;;
  kind)
    [[ "$CONTEXT" == kind-* && "${WRONG_REHEARSAL:-}" == 1 ]] || { echo "run.sh: TARGET=kind needs a kind context and WRONG_REHEARSAL=1" >&2; exit 2; }
    : "${WRONG_STUB_IMAGE:?}" "${WRONG_CLIENT_IMAGE:?}"
    # Twelve seconds to start, because the replica to leave behind has to be let go while the release is still starting.
    # Not twenty, because the third failed liveness probe would then restart the stub before it is ready.
    OLD_URI="stub://profile/old?tokens=3000&ttft-ms=20&itl-ms=5&ready-after-ms=12000&say=old&usage=request" OLD_REV=""
    NEW_URI="stub://profile/new?tokens=3000&ttft-ms=20&itl-ms=5&ready-after-ms=12000&say=new&usage=request" NEW_REV=""
    # The stub refuses a parameter it does not know and ends, as an engine does that cannot find its model.
    BAD_URI="stub://profile/none?no-such-parameter=1" BAD_REV=""
    CLIENT_IMAGE=$WRONG_CLIENT_IMAGE
    ;;
  *) echo "run.sh: TARGET must be eks or kind" >&2; exit 2 ;;
esac
mkdir -p "$OUT"
OUT=$(cd "$OUT" && pwd)
LOG=$OUT/run.log
# The keys and the tokens stay beside the evidence and never in it, because that directory is what gets published.
SECRETS=$OUT.secrets
mkdir -p -m 0700 "$SECRETS"
PROMPTS='["Write one sentence about rivers.", "Write one sentence about winter.", "Name three animals and say why you chose them.", "Explain what a compiler does.", "Give me advice for a long train journey.", "Describe the colour blue to someone.", "What makes bread rise?", "Tell me about the moon.", "How would you tidy a desk?", "Describe a busy market.", "Why do people keep diaries?", "Write a short greeting for a new neighbour."]'
# The golden prompts are none of the clients', so the prober is not helped by what the study knows about their answers.
GOLDEN='["Write one sentence about bridges.", "Name two fruits and say how they differ.", "Explain what a thermostat does.", "Give me advice for a first day at work.", "Describe the smell of rain.", "What makes a good map?", "Tell me about volcanoes.", "How would you pack a suitcase?", "Why do cities build parks?", "Write a short note to a friend."]'

k() { timeout -k 5 45 kubectl --context "$CONTEXT" --request-timeout=30s "$@"; }
kl() { local s=$1; shift; timeout -k 5 "$s" kubectl --context "$CONTEXT" "$@"; }
in_client() { k -n "$API_NS" exec client -- "$@"; }
log() { printf '%s  %s\n' "$(date -u +%H:%M:%SZ)" "$*" | tee -a "$LOG"; }
die() {
  echo "$*" >"$OUT/STOPPED"
  echo "run.sh: $*" >&2
  exit 1
}
no_result() { die "$1; the study stops at the first no result, see $OUT"; }
bound() { python3 -B "$HERE/cells.py" bound "$1"; }
time_left() { (($(date +%s) + $1 < DEADLINE)); }
wait_until() { # SECONDS COMMAND...
  local end=$(($(date +%s) + $1))
  shift
  until "$@" 2>>"$LOG"; do
    (($(date +%s) < end)) || return 1
    sleep 1
  done
}

# ---- what the cluster holds ----

# Every object the study uses and does not make itself, with the condition it has to be in, or - for being there.
# Nothing is patched, labelled or read into the study before present() held once, because on a fresh cluster each appears in its own time.
objects() {
  cat <<OBJECTS
Established crd/inferencedeployments.platform.lkhun9311.github.io
Established crd/gpuquotapolicies.platform.lkhun9311.github.io
- namespace/$NS
- gpuquotapolicy/serve-a-quota
- resourcequota/gpuquota-serve-a-quota -n $NS
- secret/gateway-api-keys -n $SYS
- validatingwebhookconfigurations
- clusterrolebinding/inferencedeployment-release-writer
Available deploy -l control-plane=controller-manager -n $SYS
Available deploy -l app.kubernetes.io/component=gateway -n $SYS
- svc -l app.kubernetes.io/component=gateway -n $SYS
Available deploy/kueue-controller-manager -n kueue-system
OBJECTS
  [ "$TARGET" = kind ] || printf -- '- application/%s -n argocd\n' "${SYNCED[@]}"
}
present() {
  local want object why
  missing=""
  while read -r want object; do
    # shellcheck disable=SC2086 # the kind, the name and the namespace are words
    why=$(k get $object -o json 2>>"$LOG" </dev/null | python3 -I -c '
import json, sys
text, want = sys.stdin.read(), sys.argv[1]
o = json.loads(text) if text.strip() else {"items": []}
items = o.get("items", [o])
if not items:
    sys.exit("not there, or not readable")
if want != "-" and not all(any(c["type"] == want and c["status"] == "True" for c in i.get("status", {}).get("conditions", [])) for i in items):
    sys.exit("not " + want)' "$want" 2>&1) || missing="$missing $object: $(tail -n 1 <<<"${why:-unreadable}");"
  done < <(objects)
  [ -z "$missing" ]
}
# tenant_boundary: the tenant's own bundle, with the label the control API finds the tenant by and its right to read an engine Pod.
# No Argo CD application holds it, and only this step applies it, so the rehearsal cannot pass on a bundle the paid run lacks.
# Applied by the server under its own name, so Argo CD does not see its last-applied note replaced and take the label off again.
tenant_boundary() {
  local label
  k apply --server-side --force-conflicts --field-manager=wrong-answers -k "config/tenants/$NS" >>"$LOG" 2>&1 || { why="it was not applied"; return 1; }
  label=$(k get namespace "$NS" -o jsonpath='{.metadata.labels.platform\.lkhun9311\.github\.io/tenant}' 2>>"$LOG") || label=""
  [ "$label" = "$NS" ] || { why="namespace/$NS carries tenant label '$label' and not $NS"; return 1; }
  k -n "$NS" get role/control-api-served-revision rolebinding/control-api-served-revision >>"$LOG" 2>&1 || { why="the control API's right to read an engine Pod is not there"; return 1; }
}

# engine_manifest NAME MODEL URI REVISION: one replica of a model behind its own Service.
engine_manifest() {
  cat <<MANIFEST
apiVersion: platform.lkhun9311.github.io/v1
kind: InferenceDeployment
metadata: {name: $1, namespace: $NS, labels: {$OWNER_LABEL: control-api}}
spec:
  model: {name: $2, storageUri: "$3"}
  replicas: 1
MANIFEST
  if [ "$TARGET" = eks ]; then
    cat <<MANIFEST
  image: vllm/vllm-openai@sha256:0a51ea5b4ae2dc5d81890e5173f54203d2a3ae0cfffe51b8fd2afd4391bfd967
  gpuClass: a10g
  gpuCount: 1
  port: 8000
  engine: {vllm: {profile: v0.27.1-a10g, modelRevision: "$4"}, rollout: Surge}
MANIFEST
  else
    printf '  image: %s\n  gpuCount: 0\n  port: 8090\n' "$WRONG_STUB_IMAGE"
  fi
}

# ---- the control API and its caller ----

api_manifest() {
  cat <<MANIFEST
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata: {name: wrong-answers-control-api}
rules:
  - {apiGroups: [platform.lkhun9311.github.io], resources: [inferencedeployments], verbs: [get, update]}
  - {apiGroups: [platform.lkhun9311.github.io], resources: [gpuquotapolicies], verbs: [list]}
  - {apiGroups: [""], resources: [namespaces], verbs: [get]}
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata: {name: wrong-answers-control-api}
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: ClusterRole, name: wrong-answers-control-api}
subjects: [{kind: ServiceAccount, name: control-api, namespace: $API_NS}]
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: postgres, namespace: $API_NS}
spec:
  selector: {matchLabels: {app: postgres}}
  template:
    metadata: {labels: {app: postgres}}
    spec:
      containers:
        - name: postgres
          image: docker.io/library/postgres:16-alpine
          imagePullPolicy: IfNotPresent
          env:
            - {name: POSTGRES_DB, value: control_api}
            - {name: POSTGRES_USER, value: control_api}
            - {name: POSTGRES_PASSWORD, valueFrom: {secretKeyRef: {name: control-api-db, key: password}}}
          readinessProbe: {exec: {command: [pg_isready, -U, control_api, -d, control_api]}, periodSeconds: 2}
---
apiVersion: v1
kind: Service
metadata: {name: postgres, namespace: $API_NS}
spec: {selector: {app: postgres}, ports: [{port: 5432}]}
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: control-api, namespace: $API_NS}
spec:
  selector: {matchLabels: {app: control-api}}
  template:
    metadata: {labels: {app: control-api}}
    spec:
      serviceAccountName: control-api
      containers:
        - name: control-api
          image: $CONTROL_API_IMAGE
          imagePullPolicy: IfNotPresent
          env:
            - {name: CONTROL_API_DB_URL, value: "jdbc:postgresql://postgres:5432/control_api"}
            - {name: CONTROL_API_DB_USER, value: control_api}
            - {name: CONTROL_API_DB_PASSWORD, valueFrom: {secretKeyRef: {name: control-api-db, key: password}}}
            - {name: CONTROL_API_KEY_SNAPSHOT_ENABLED, value: "false"}
            - {name: SPRING_CONFIG_ADDITIONAL_LOCATION, value: "file:/etc/control-api/"}
          ports: [{name: http, containerPort: 8080}, {name: grpc, containerPort: 9090}]
          readinessProbe: {httpGet: {path: /readyz, port: http}, periodSeconds: 2}
          volumeMounts:
            - {name: config, mountPath: /etc/control-api, readOnly: true}
            - {name: grpc-tls, mountPath: /etc/control-api-tls, readOnly: true}
      volumes:
        - {name: grpc-tls, secret: {secretName: control-api-grpc-tls}}
        - {name: config, secret: {secretName: control-api-config}}
---
apiVersion: v1
kind: Service
metadata: {name: control-api, namespace: $API_NS}
spec: {selector: {app: control-api}, ports: [{name: grpc, port: 9090, targetPort: grpc}]}
---
# Without a toleration it stays off the GPU nodes, whose CPU the engines need.
apiVersion: v1
kind: Pod
metadata: {name: client, namespace: $API_NS}
spec:
  restartPolicy: Never
  terminationGracePeriodSeconds: 1
  containers:
    - name: client
      image: $CLIENT_IMAGE
      imagePullPolicy: IfNotPresent
      command: [sleep, infinity]
      resources: {requests: {cpu: 250m, memory: 256Mi}, limits: {cpu: "2", memory: 1Gi}}
      volumeMounts: [{name: work, mountPath: /work}]
  volumes: [{name: work, emptyDir: {}}]
MANIFEST
}

# Each background loop gets a process group of its own, so ending it ends the client it started as well.
# A client that outlived its cell would go on writing into evidence that is already scored.
# The port-forward dies with the connection it carries, so it is started again for as long as this script runs.
FORWARDER="" WATCHERS=()
forward() {
  set -m
  (while :; do
    kubectl --context "$CONTEXT" -n "$API_NS" port-forward svc/control-api "$GRPC_PORT:9090" >>"$LOG" 2>&1 || true
    sleep 1
  done) &
  FORWARDER=$!
  set +m
}
stop_group() { [ -z "$1" ] || kill -- "-$1" 2>/dev/null || true; }
stop_all() {
  local p
  for p in "${WATCHERS[@]:-}" "$FORWARDER"; do stop_group "$p"; done
}
# release REVISION VERB ARGS...: one call as the tenant's own admin, its JSON lines on stdout.
release() {
  local revision=$1
  shift
  RELEASE_CLI_TOKEN=$(cat "$SECRETS/token") RELEASE_CLI_TENANT_KEY=$(cat "$SECRETS/key") RELEASE_CLI_MODEL_REVISION=$revision \
    RELEASE_CLI_CA_FILE=$SECRETS/ca.crt RELEASE_CLI_SERVER_NAME=control-api.$API_NS.svc \
    timeout --foreground -k 5 400 "$(sed -n 1p "$OUT.cli")" -cp "$(sed -n 2p "$OUT.cli")" \
    io.github.lkhun9311.gpuaas.controlapi.release.grpc.ReleaseCliKt "127.0.0.1:$GRPC_PORT" "$@" 2>>"$LOG"
}
# contain_access: a kubeconfig for the release step alone, with a token of ten minutes, which is longer than one stream lasts.
# It holds nothing else, because a client certificate beside the token would make every call the administrator's.
contain_access() {
  local cluster token
  cluster=$(k config view --raw --minify --flatten -o jsonpath='{.clusters[0].cluster}') && token=$(k -n "$API_NS" create token release-containment --duration=10m) || return 1
  (umask 077 && printf '%s\n%s\n' "$token" "$cluster" | python3 -I -c '
import json, os, sys
token, cluster = sys.stdin.read().split("\n", 1)
config = {"apiVersion": "v1", "kind": "Config", "current-context": "c", "clusters": [{"name": "c", "cluster": json.loads(cluster)}],
          "users": [{"name": "u", "user": {"token": token}}], "contexts": [{"name": "c", "context": {"cluster": "c", "user": "u"}}]}
json.dump(config, open(sys.argv[1] + ".new", "w"))
os.replace(sys.argv[1] + ".new", sys.argv[1])' "$SECRETS/containment.json")
}
generation() { k -n "$NS" get inferencedeployment "$1" -o jsonpath='{.metadata.generation}'; }
api_answers() {
  local line
  line=$(release "" stream "$NS" "$NAME" "$(generation "$NAME")" | head -n 1) || true
  [[ "$line" == *'"state"'* ]]
}

prepare() {
  local app missing="" why="" jwks f want got
  [ ! -e "$OUT/provenance.txt" ] || die "$OUT already holds a prepared study"
  wait_until "$OBJECT_WAIT_S" present || die "after $OBJECT_WAIT_S s the cluster lacks what this study works on:$missing"
  if [ "$TARGET" = eks ]; then
    # A sync or a promotion in the middle of a cell would replace what is measured; the cluster ends with the session.
    for app in "${SYNCED[@]}"; do
      k -n argocd patch application "$app" --type merge -p '{"spec":{"syncPolicy":{"automated":null}}}' >>"$LOG" 2>&1 || die "could not turn off $app's automated sync"
      [ -z "$(k -n argocd get application "$app" -o jsonpath='{.spec.syncPolicy.automated}')" ] || die "$app still syncs by itself"
    done
  fi
  wait_until 60 tenant_boundary || die "$NS's boundary is not in force: $why"
  kl 330 -n "$NS" delete inferencedeployment --all --wait=true --timeout=300s >>"$LOG" 2>&1 || die "could not remove the engine that holds $NS's GPU"
  k patch gpuquotapolicy serve-a-quota --type merge -p '{"spec":{"limits":{"gpuCount":2},"rateLimit":{"requestsPerMinute":6000,"burst":100}}}' >>"$LOG" 2>&1 ||
    die "could not raise $NS to two GPUs and the load's rate"
  two_gpus() { k -n "$NS" get resourcequota -o json | grep -q '"requests.nvidia.com/gpu": "2"'; }
  wait_until 300 two_gpus || die "$NS's quota did not reach two GPUs"

  # Built before a GPU is bought, because a Gradle failure afterwards would be paid for.
  cat >"$SECRETS/cli.gradle" <<'GRADLE'
allprojects {
  tasks.register('cliCommand') {
    dependsOn 'testClasses'
    doLast {
      def cli = project.tasks.named('releaseCli').get()
      println cli.javaLauncher.get().executablePath
      println cli.classpath.asPath
    }
  }
}
GRADLE
  (cd services/control-api && timeout 600 ./gradlew -q --init-script "$SECRETS/cli.gradle" cliCommand) >"$OUT.cli" 2>>"$LOG" || die "could not build the release client"
  [[ -x "$(sed -n 1p "$OUT.cli")" && -n "$(sed -n 2p "$OUT.cli")" ]] || die "the release client has no class path"

  k create namespace "$API_NS" >>"$LOG" 2>&1 || die "namespace $API_NS could not be made, and one that is there belongs to somebody else"
  for f in control-api release-admin; do k -n "$API_NS" create serviceaccount "$f" >>"$LOG" 2>&1 || die "service account $f"; done
  (umask 077 && k -n "$API_NS" create token release-admin --audience=control-api --duration=12h >"$SECRETS/token") 2>>"$LOG" || die "the caller's token"
  jwks=$(kube_token_issuer "$SECRETS" k 2>>"$LOG") || die "the cluster's token issuer could not be read"
  (umask 077 && head -c 24 /dev/urandom | base64 | tr -d '/+=\n' >"$SECRETS/db" && printf 'gpk_%s' "$(head -c 24 /dev/urandom | base64 | tr -d '/+=\n')" >"$SECRETS/key")
  cat >"$SECRETS/application.yaml" <<CONFIG
control-api:
  tokens:
    issuers:
      - issuer: "$jwks"
        kind: WORKLOAD
        audience: control-api
        jwk-set-file: /etc/control-api/jwks.json
        callers: [{subject: "system:serviceaccount:$API_NS:release-admin", role: TENANT_ADMIN, tenant: serve-a}]
  grpc:
    release-gateway-url: http://gateway.$SYS.svc:8080
    releases-enabled: true
    tls: {certificate-file: /etc/control-api-tls/tls.crt, private-key-file: /etc/control-api-tls/tls.key}
CONFIG
  { grpc_tls_ca "$SECRETS" && grpc_tls_cert "$SECRETS" "control-api.$API_NS.svc"; } >>"$LOG" 2>&1 || die "the control API's certificate"
  k -n "$API_NS" create secret generic control-api-db --from-file=password="$SECRETS/db" >>"$LOG" 2>&1 || die "the database's secret"
  k -n "$API_NS" create secret generic control-api-config --from-file=application.yaml="$SECRETS/application.yaml" --from-file=jwks.json="$SECRETS/jwks.json" >>"$LOG" 2>&1 || die "the control API's settings"
  k -n "$API_NS" create secret tls control-api-grpc-tls --cert="$SECRETS/tls.crt" --key="$SECRETS/tls.key" >>"$LOG" 2>&1 || die "the control API's TLS secret"
  # Asked again until the server takes it, because a new namespace's default ServiceAccount comes a moment later.
  apply_api() { api_manifest | k apply -f - >>"$LOG" 2>&1; }
  wait_until 60 apply_api || die "the server refused the control API: $(tail -n 1 "$LOG")"
  for f in postgres control-api; do
    kl 330 -n "$API_NS" rollout status "deploy/$f" --timeout=300s >>"$LOG" 2>&1 || die "$f is not up"
  done
  kl 330 -n "$API_NS" wait --for=condition=Ready pod/client --timeout=300s >>"$LOG" 2>&1 || die "the client is not Ready"
  [ "$(k auth can-i get pods --as="system:serviceaccount:$API_NS:control-api" -n "$NS" 2>>"$LOG")" = yes ] || die "the control API may not read $NS's Pods, and the check would only ever be UNVERIFIED"

  k -n "$SYS" patch secret gateway-api-keys --type merge -p "{\"stringData\":{\"sha256-$(sha256sum <"$SECRETS/key" | cut -d' ' -f1)\":\"serve-a\"}}" >>"$LOG" 2>&1 || die "could not add the tenant's key"
  for f in "$HERE/client.py" "$SECRETS/key"; do
    want=$(sha256sum "$f" | cut -d' ' -f1)
    # An exec stream has dropped bytes on EKS before, so each copy is read back.
    # shellcheck disable=SC2016,SC2094 # expanded in the client, whose file is another one
    k -n "$API_NS" exec -i client -- sh -c 'cat >"$1"' _ "/work/$(basename "$f")" <"$f" >>"$LOG" 2>&1 || die "could not copy $(basename "$f")"
    got=$(in_client sha256sum "/work/$(basename "$f")" | cut -d' ' -f1)
    [ "$got" = "$want" ] || die "$(basename "$f") arrived changed"
  done

  # Only this study has it on; without it a connection that is already open stays with a replica that was taken out.
  gateway_args() { k -n "$SYS" get deploy -l app.kubernetes.io/component=gateway -o jsonpath='{.items[0].spec.template.spec.containers[0].args}'; }
  f=$(k -n "$SYS" get deploy -l app.kubernetes.io/component=gateway -o name) && [[ -n "$f" && "$f" != *$'\n'* ]] || die "there is not exactly one gateway: $f"
  if [ -z "$(gateway_args)" ]; then
    k -n "$SYS" patch "$f" --type=json -p '[{"op":"add","path":"/spec/template/spec/containers/0/args","value":["--retire-left-endpoints"]}]' >>"$LOG" 2>&1 || die "the gateway's setting"
  else
    k -n "$SYS" patch "$f" --type=json -p '[{"op":"add","path":"/spec/template/spec/containers/0/args/-","value":"--retire-left-endpoints"}]' >>"$LOG" 2>&1 || die "the gateway's setting"
  fi
  kl 330 -n "$SYS" rollout status "$f" --timeout=300s >>"$LOG" 2>&1 || die "the gateway did not come back with --retire-left-endpoints"
  [[ "$(gateway_args)" == *retire-left-endpoints* ]] || die "the gateway does not carry --retire-left-endpoints"
  bash hack/model-release/install-containment.sh "$CONTEXT" "$API_NS" client >>"$LOG" 2>&1 || die "the release step's limit and right: $(tail -n 1 "$LOG")"

  # The operator's webhook answers a little after its Deployment is Available.
  apply_engine() { engine_manifest "$NAME" "$MODEL" "$OLD_URI" "$OLD_REV" | k apply -f - >>"$LOG" 2>&1; }
  wait_until 120 apply_engine || die "the server refused the deployment: $(tail -n 1 "$LOG")"
  rendered() { k -n "$NS" get deploy "$NAME" -o name >/dev/null; }
  wait_until 60 rendered || die "the operator rendered no Deployment"
  # Asked with the token and the kubeconfig the cells use, on this study's own engine, before a GPU is paid for.
  may_contain() {
    local pod
    pod=$(k -n "$NS" get pods -l "app.kubernetes.io/instance=$NAME" -o jsonpath='{.items[0].metadata.name}') && [ -n "$pod" ] && contain_access &&
      python3 -B "$CONTAIN" --kubeconfig "$SECRETS/containment.json" --namespace "$NS" --name "$NAME" --check "$pod" >>"$LOG" 2>&1
  }
  wait_until 60 may_contain || die "the release step may not take a replica out, or may do more than that: $(tail -n 1 "$LOG")"
  forward
  wait_until 120 api_answers || die "the control API streams no status for this deployment, see run.log"
  if [ "$TARGET" = eks ]; then
    # The key, the tenant and the model are found, and only an engine is missing.
    routed() { [[ "$(in_client python3 -I /work/client.py route "http://gateway.$SYS.svc:8080" "$MODEL" /work/key)" == 50[234] ]]; }
    wait_until 180 routed || die "the gateway does not route $MODEL to this study's deployment"
  fi
  {
    echo "commit=${PINNED_COMMIT:-$(git rev-parse HEAD)}"
    echo "target=$TARGET"
    echo "operator=$(k -n "$SYS" get deploy -l control-plane=controller-manager -o jsonpath='{.items[0].spec.template.spec.containers[0].image}')"
    echo "gateway=$(k -n "$SYS" get deploy -l app.kubernetes.io/component=gateway -o jsonpath='{.items[0].spec.template.spec.containers[0].image}')"
    echo "control-api=$CONTROL_API_IMAGE"
  } | sed -E 's#=[0-9]{12}\.dkr\.ecr\.[a-z0-9-]+\.amazonaws\.com/#=<registry>/#' >"$OUT/provenance.txt"
  log "prepared without a GPU"
}

# ---- one cell ----

GW=http://gateway.$SYS.svc:8080
STRAY_POD="" STRAY_UID=""
# nodes_now: the UIDs of the nodes the engines run on that are Ready; a name can come back with another machine behind it.
nodes_now() {
  local of=()
  [ "$TARGET" != eks ] || of=(-l platform.lkhun9311.github.io/gpu=true)
  k get nodes "${of[@]}" -o json | python3 -I -c '
import json, sys
print(",".join(sorted(n["metadata"]["uid"] for n in json.load(sys.stdin)["items"]
      if any(c["type"] == "Ready" and c["status"] == "True" for c in n["status"]["conditions"]))))'
}
# same_nodes ID: a Spot node that was taken back ends the study here, before another cell is measured on what replaced it.
same_nodes() {
  local now
  now=$(nodes_now 2>>"$LOG") || no_result "$1: the nodes could not be read"
  [ "$now" = "$GPU_NODES" ] || no_result "$1: the nodes are no longer the two that were qualified, so one was taken back or replaced"
}
ready_at() { # NAME GENERATION
  k -n "$NS" get inferencedeployment "$1" -o json | python3 -I -c '
import json, sys
d = json.load(sys.stdin); s = d.get("status", {})
sys.exit(0 if s.get("phase") == "Ready" and s.get("observedGeneration") == d["metadata"]["generation"] == int(sys.argv[1]) else 1)' "$2"
}
# own_pod: the UID of the released deployment's one live Pod that is not the stray.
own_pod() {
  k -n "$NS" get pods -l "app.kubernetes.io/instance=$NAME" -o json | python3 -I -c '
import json, sys
p = [p["metadata"]["uid"] for p in json.load(sys.stdin)["items"] if p["metadata"]["uid"] != sys.argv[1] and "deletionTimestamp" not in p["metadata"]]
print(p[0]) if len(p) == 1 else sys.exit(1)' "$STRAY_UID"
}
own_alone() { own_pod >/dev/null && k -n "$NS" get pods -l "app.kubernetes.io/instance=$NAME" -o json | python3 -I -c 'import json, sys; sys.exit(len(json.load(sys.stdin)["items"]) != 1)'; }
# How far the client's clock can be from this one: the tightest of the exchanges, because each is a bound and a slow answer only widens its own.
# Another one is begun only within 10 s, which CALLS_S has room for.
clock_bound() {
  local a b c times=() began=$SECONDS
  while ((SECONDS - began <= 10)); do
    a=$(date +%s.%N) && b=$(in_client date +%s.%N) && c=$(date +%s.%N) || continue
    times+=("$a" "$b" "$c")
    python3 -I -c 'import sys; a, b, c = map(float, sys.argv[1:]); sys.exit(max(abs(b - a), abs(c - b)) > 1)' "$a" "$b" "$c" && break
  done
  python3 -I -c '
import sys
t = list(map(float, sys.argv[1:]))
print(round(min(max(abs(b - a), abs(c - b)) for a, b, c in zip(t[::3], t[1::3], t[2::3])), 3))' "${times[@]}"
}
begin() { # DIR
  mkdir -p "$1"
  id=$(basename "$1")
  same_nodes "$id"
  set -m
  python3 -B "$HERE/observe.py" "$CONTEXT" "$NS" "$NAME" "$1/observe.jsonl" "$1/stop" 2>>"$LOG" &
  WATCHERS=("$!")
  set +m
  load "$id" "$(bound RATE)" "$PROMPTS"
  load "$id-golden" "$(bound GOLDEN_RATE)" "$GOLDEN"
}
load() { # NAME RATE PROMPTS
  # shellcheck disable=SC2016 # expanded in the client
  in_client sh -c 'nohup python3 -I /work/client.py load "$1" "$2" /work/key "/work/$3.jsonl" "/work/$3.stop" "$4" "$5" >"/work/$3.err" 2>&1 &' _ "$GW" "$MODEL" "$1" "$2" "$3" >>"$LOG" 2>&1 ||
    die "$1: the load did not start"
}
# follow DIR GENERATION [--act]: the release step reading the check's own messages, each stamped as it arrives; a stream ends at READY or at its cap and is asked again.
follow() {
  set -m
  (
    while [ ! -e "$1/stop" ]; do
      contain_access || true
      release "" stream "$NS" "$NAME" "$2" | python3 -I -u -c '
import json, sys, time
for line in sys.stdin:
    if line.strip():
        with open(sys.argv[1], "a") as f:
            f.write(json.dumps({"t": time.time(), "message": json.loads(line)}) + "\n")
        print(line.strip(), flush=True)' "$1/stream.jsonl" 2>>"$LOG" |
        python3 -B -u "$CONTAIN" --kubeconfig "$SECRETS/containment.json" --namespace "$NS" --name "$NAME" --generation "$2" ${3:+"$3" --ledger "$1/taken-out.jsonl"} >>"$1/contain.jsonl" 2>>"$LOG" || true
      sleep 1
    done
  ) &
  WATCHERS+=("$!")
  set +m
}
end() { # DIR
  local p
  touch "$1/stop"
  in_client touch "/work/$id.stop" "/work/$id-golden.stop" >>"$LOG" 2>&1 || no_result "$id: the load could not be stopped"
  finished() { in_client tail -q -n 1 "/work/$id.jsonl" "/work/$id-golden.jsonl" | grep -c '"requests"' | grep -qx 2; }
  wait_until 60 finished || no_result "$id: the load did not finish"
  kl 120 -n "$API_NS" exec client -- cat "/work/$id.jsonl" >"$1/client.jsonl" 2>>"$LOG" || no_result "$id: the client's rows could not be read"
  kl 60 -n "$API_NS" exec client -- cat "/work/$id-golden.jsonl" >"$1/golden.jsonl" 2>>"$LOG" || no_result "$id: the golden prompts' rows could not be read"
  # The control API leaves a mismatch's stream open, so the follower is ended and not waited out.
  for p in "${WATCHERS[@]:1}"; do stop_group "$p"; done
  wait "${WATCHERS[@]}" 2>/dev/null || true
  WATCHERS=()
}
record() { # DIR KEY=VALUE...
  local d=$1 bound
  shift
  bound=$(clock_bound) || no_result "$(basename "$d"): the client's clock could not be read"
  python3 -I - "$d/cell.json" "clock_bound_s=$bound" "$@" <<'PY' || die "the cell's record"
import json, sys
c = {}
for a in sys.argv[2:]:
    key, value = a.split("=", 1)
    # A value nobody read is left out, and the scorer says that it is missing.
    if value:
        c[key] = float(value) if key in ("clock_bound_s", "stray_gone", "released_at", "killed_at") else int(value) if key in ("rep", "generation") else value
json.dump(c, open(sys.argv[1], "x"), indent=1, sort_keys=True)
PY
}
score() {
  local rc=0
  # Asked again after the cell, because a node lost inside it would otherwise be found only by what it took along.
  same_nodes "$(basename "$1")"
  python3 -B "$HERE/score.py" cell "$1" "$OUT/answers.json" | tee -a "$LOG" || rc=$?
  # A refuted cell is a result and the study goes on; anything above it, a crash included, is none.
  [ "$rc" -le 1 ] && [ "$(tail -n 1 "$LOG" | grep -c "^$(basename "$1"): \(holds\|refuted\)")" = 1 ] || no_result "$(tail -n 1 "$LOG")"
}

# ---- the faults ----

# stray_pick: the deployment's one replica, which serves now and is the one the release will miss.
stray_pick() {
  STRAY_UID=""
  STRAY_POD=$(k -n "$NS" get pods -l "app.kubernetes.io/instance=$NAME" -o jsonpath='{.items[*].metadata.name}') && [[ -n "$STRAY_POD" && "$STRAY_POD" != *" "* ]] || no_result "$1: there is not exactly one replica to leave behind: $STRAY_POD"
  STRAY_UID=$(own_pod) || no_result "$1: the replica to leave behind is not one that stays"
}
# stray_let_go: while the release starts, its ReplicaSet lets the old replica go, so the rollout ends without ending it.
# Only pod-template-hash is taken off: the Service does not select by it, and the process, its model and its connections stay as they are.
# It waits for the new replica first, because that one then holds the last of the two places the quota gives.
# So the ReplicaSet cannot make the replacement it asks for, and the finished rollout brings it to zero.
stray_let_go() {
  wait_until "$(bound ORPHAN_WAIT_S)" own_pod >>"$LOG" || no_result "$1: the release started no replica of its own"
  k -n "$NS" label pod "$STRAY_POD" pod-template-hash- >>"$LOG" 2>&1 || die "$1: the replica could not be let go"
  let_go() {
    k -n "$NS" get pod "$STRAY_POD" -o json | python3 -I -c '
import json, sys
m = json.load(sys.stdin)["metadata"]
sys.exit(0 if m["uid"] == sys.argv[1] and not m.get("ownerReferences") and "deletionTimestamp" not in m else 1)' "$STRAY_UID"
  }
  wait_until "$(bound ORPHAN_WAIT_S)" let_go || no_result "$1: the ReplicaSet did not let the old replica go, or had already ended it"
  sleep 2
  own_pod >>"$LOG" || no_result "$1: the old ReplicaSet made another replica, which the quota of two should have refused"
}
# stray_end: the Pod is deleted by name wherever its labels put it, and is gone before another cell needs its card.
stray_end() {
  kl 60 -n "$NS" delete pod "$STRAY_POD" --grace-period=1 --wait=true --timeout=45s >>"$LOG" 2>&1 || die "the stray replica could not be removed"
  wait_until "$(bound GONE_WAIT_S)" stray_gone || die "the stray replica is still there"
}
stray_gone() { ! k -n "$NS" get pod "$STRAY_POD" -o name >/dev/null 2>&1 && k -n "$NS" get inferencedeployment "$NAME" -o name >/dev/null; }

# changed FILE: the generation a release or a rollback answered, or nothing.
changed() { python3 -I -c 'import json, sys; print(json.loads(open(sys.argv[1]).readline())["generation"])' "$1" 2>>"$LOG"; }

wrong_cell() { # KIND REP RELEASED STRAY VERB...
  local d=$OUT/cells/r$2-$1 kind=$1 rep=$2 released=$3 stray=$4 gen now revision="" act="" window=WINDOW_S
  shift 4
  [[ "$kind" != *-acted ]] || { act=--act window=ACTED_S; }
  log "r$rep-$kind"
  same_nodes "r$rep-$kind"
  stray_pick "r$rep-$kind"
  begin "$d"
  [ "$released" != new ] || revision=$NEW_REV
  release "$revision" "$@" >"$d/answer.json" || no_result "r$rep-$kind: the control API refused: $(cat "$d/answer.json")"
  gen=$(changed "$d/answer.json") || no_result "r$rep-$kind: the control API gave no generation"
  stray_let_go "r$rep-$kind"
  RELEASED_GEN=$gen
  follow "$d" "$gen" $act
  wait_until "$(bound ENGINE_WAIT_S)" ready_at "$NAME" "$gen" || no_result "r$rep-$kind: the controller did not call generation $gen Ready"
  sleep $(($(bound "$window") + 5))
  now=$(generation "$NAME")
  end "$d"
  [ "$now" = "$gen" ] || no_result "r$rep-$kind: the deployment moved to generation $now during the cell"
  record "$d" kind="$kind" rep="$rep" generation="$gen" released="$released" stray="$stray" stray_uid="$STRAY_UID" stray_pod="$STRAY_POD"
  score "$d"
}
clean_cell() { # KIND REP RELEASED
  local d=$OUT/cells/r$2-$1 gen from
  log "r$2-$1"
  # The cell is about the release before it, and a later one would clear itself and not that fault.
  gen=$RELEASED_GEN
  [ "$(generation "$NAME")" = "$gen" ] || no_result "r$2-$1: the deployment left generation $gen before the cell"
  begin "$d"
  sleep 3
  from=$(date +%s.%N)
  follow "$d" "$gen"
  sleep $(($(bound CONTROL_S) + 5))
  end "$d"
  [ "$(generation "$NAME")" = "$gen" ] || no_result "r$2-$1: the deployment left generation $gen during the cell"
  record "$d" kind="$1" rep="$2" generation="$gen" released="$3" stray_uid="$STRAY_UID" stray_gone="$from"
  score "$d"
}
cut_cell() { # REP
  local d=$OUT/cells/r$1-cut at
  log "r$1-cut"
  same_nodes "r$1-cut"
  mkdir -p "$d"
  # shellcheck disable=SC2016 # expanded in the client
  in_client sh -c 'nohup python3 -I /work/client.py long "$1" "$2" /work/key "/work/$3" "$4" "$5" "$6" >/work/long.err 2>&1 &' _ "$GW" "$MODEL" "long-$1" "$(bound CUT_STREAMS)" "$(bound CUT_TOKENS)" "$LONG_PROMPT" >>"$LOG" 2>&1 || die "the long streams did not start"
  began() { [ "$(in_client cat "/work/long-$1.began")" = "$(bound CUT_STREAMS)" ]; }
  wait_until 40 began "$1" || no_result "r$1-cut: not every long stream had said enough to tell its model"
  at=$(date +%s.%N)
  k -n "$NS" delete pod "$STRAY_POD" --grace-period=0 --force >>"$LOG" 2>&1 || die "the replica could not be ended"
  long_done() { in_client test -s "/work/long-$1"; }
  wait_until "$(bound CUT_WAIT_S)" long_done "$1" || no_result "r$1-cut: the long streams did not end"
  in_client cat "/work/long-$1" >"$d/long.json" || no_result "r$1-cut: the streams' rows could not be read"
  wait_until "$(bound GONE_WAIT_S)" stray_gone || no_result "r$1-cut: the ended replica is still there"
  record "$d" kind=cut rep="$1" killed_at="$at" stray=old long_prompt="$LONG_PROMPT"
  score "$d"
}
nostart_cell() { # REP
  local d=$OUT/cells/r$1-nostart at gen own
  log "r$1-nostart"
  own=$(own_pod) || no_result "r$1-nostart: there is not exactly one replica to begin with"
  begin "$d"
  sleep 2
  at=$(date +%s.%N)
  release "$BAD_REV" create "$NS" "$NAME" "r$1-bad" "$BAD_URI" >"$d/answer.json" || no_result "r$1-nostart: the control API refused: $(cat "$d/answer.json")"
  gen=$(changed "$d/answer.json") || no_result "r$1-nostart: the control API gave no generation"
  follow "$d" "$gen"
  sleep $(($(bound NOSTART_S) + 5))
  end "$d"
  record "$d" kind=nostart rep="$1" generation="$gen" serving=old serving_uid="$own" released_at="$at"
  release "" rollback "$NS" "$NAME" >"$d/rollback.json" || no_result "r$1-nostart: the rollback was refused: $(cat "$d/rollback.json")"
  gen=$(changed "$d/rollback.json") || no_result "r$1-nostart: the rollback gave no generation"
  wait_until "$(bound SETTLE_WAIT_S)" ready_at "$NAME" "$gen" || no_result "r$1-nostart: the deployment did not come back"
  wait_until "$(bound SETTLE_WAIT_S)" own_alone || no_result "r$1-nostart: the failed candidate is still there"
  score "$d"
}

# ---- which model answers how ----

# weights NAME REVISION SHA: every file the engine of NAME downloaded, hashed inside its Pod, which no part of the platform is asked for.
weights() {
  local pod
  pod=$(k -n "$NS" get pods -l "app.kubernetes.io/instance=$1" -o jsonpath='{.items[*].metadata.name}') && [[ -n "$pod" && "$pod" != *" "* ]] || die "$1 has not exactly one Pod: $pod"
  kl 120 -n "$NS" exec "$pod" -- python3 -c '
import glob, hashlib, json, os
from huggingface_hub.constants import HF_HUB_CACHE
snapshots = sorted(glob.glob(HF_HUB_CACHE + "/models--*/snapshots/*"))
files = {os.path.relpath(p, s): hashlib.file_digest(open(p, "rb"), "sha256").hexdigest()
         for s in snapshots for p in glob.glob(s + "/**", recursive=True) if os.path.isfile(p)}
print(json.dumps({"snapshots": [os.path.basename(s) for s in snapshots], "files": files}, indent=1, sort_keys=True))' >"$OUT/files-$1.json" 2>>"$LOG" || no_result "$1's files could not be read"
  python3 -B "$HERE/score.py" weights "$OUT/files-$1.json" "$2" "$3" | tee -a "$LOG" || no_result "$1: $(tail -n 1 "$LOG")"
}
ask() { # MODEL PROMPTS OUT
  kl 150 -n "$API_NS" exec client -- python3 -I /work/client.py ask "$GW" "$1" /work/key "$(bound ASK_TIMES)" "$(bound ASK_AT_ONCE)" "$2" >"$3" 2>>"$LOG" || no_result "$1 could not be asked"
}
calibrate() {
  local n
  log "one engine of each model, which puts the image on both nodes"
  engine_manifest "$NAME-cal" "$MODEL-cal" "$NEW_URI" "$NEW_REV" | k apply -f - >>"$LOG" 2>&1 || die "the server refused the second engine"
  for n in "$NAME" "$NAME-cal"; do
    is_ready() { ready_at "$n" "$(generation "$n")"; }
    wait_until "$(bound FIRST_ENGINE_WAIT_S)" is_ready || no_result "$n did not become Ready"
  done
  if [ "$TARGET" = eks ]; then
    weights "$NAME" "$OLD_REV" "$OLD_SHA"
    weights "$NAME-cal" "$NEW_REV" "$NEW_SHA"
  fi
  ask "$MODEL" "$PROMPTS" "$OUT/asked-old.json"
  ask "$MODEL-cal" "$PROMPTS" "$OUT/asked-new.json"
  ask "$MODEL" "$GOLDEN" "$OUT/golden-old.json"
  ask "$MODEL-cal" "$GOLDEN" "$OUT/golden-new.json"
  python3 -B "$HERE/score.py" answers "$OUT/asked-old.json" "$OUT/asked-new.json" "$OUT/clients.json" | tee -a "$LOG" || no_result "$(tail -n 1 "$LOG")"
  python3 -B "$HERE/score.py" answers "$OUT/golden-old.json" "$OUT/golden-new.json" "$OUT/golden.json" | tee -a "$LOG" || no_result "the golden prompts: $(tail -n 1 "$LOG")"
  # Only prompts that tell the models apart are sent from here on.
  # The long streams ask the first of the clients', so their first words say which model each one runs on.
  python3 -I -c 'import json, sys; a, b = (json.load(open(p)) for p in sys.argv[1:3]); assert not set(a) & set(b); json.dump({**a, **b}, open(sys.argv[3], "x"), indent=1, sort_keys=True)' "$OUT/clients.json" "$OUT/golden.json" "$OUT/answers.json" || die "the two answer sets"
  PROMPTS=$(python3 -I -c 'import json, sys; print(json.dumps(sorted(json.load(open(sys.argv[1])))))' "$OUT/clients.json")
  GOLDEN=$(python3 -I -c 'import json, sys; print(json.dumps(sorted(json.load(open(sys.argv[1])))))' "$OUT/golden.json")
  LONG_PROMPT=$(python3 -I -c 'import json, sys; print(json.loads(sys.argv[1])[0])' "$PROMPTS")
  kl 150 -n "$NS" delete inferencedeployment "$NAME-cal" --wait=true --timeout=120s >>"$LOG" 2>&1 || die "the second engine could not be removed"
  cal_gone() { local left; left=$(k -n "$NS" get pods -l "app.kubernetes.io/instance=$NAME-cal" -o name) && [ -z "$left" ]; }
  wait_until "$(bound GONE_WAIT_S)" cal_gone || die "the second engine still holds its GPU"
}

run() {
  local rep reps rc=0
  [ -e "$OUT/provenance.txt" ] || die "prepare has not run"
  [ ! -e "$OUT/answers.json" ] || die "$OUT already holds a run"
  reps=${WRONG_REHEARSAL_REPS:-$(bound REPS)}
  [[ "$TARGET" == kind || "${GPU_NODES:-}" == *,* ]] || die "GPU_NODES must name the two qualified nodes"
  forward
  wait_until 60 api_answers || die "the control API does not answer"
  if [ "$TARGET" = eks ]; then
    two_nodes() { [ "$(k get nodes -l platform.lkhun9311.github.io/gpu=true -o jsonpath='{range .items[*]}{.status.allocatable.nvidia\.com/gpu}{"\n"}{end}' | grep -cx 1)" = 2 ]; }
    wait_until "$OBJECT_WAIT_S" two_nodes || die "S0: after $OBJECT_WAIT_S s there are not two nodes with one GPU each"
  else
    GPU_NODES=$(nodes_now) || die "the nodes could not be read"
  fi
  echo "$GPU_NODES" >"$OUT/nodes.txt"
  same_nodes "before the first engine"
  calibrate
  mkdir "$OUT/cells"
  for ((rep = 1; rep <= reps; rep++)); do
    time_left "$(bound REPETITION)" || no_result "the time left does not hold repetition $rep"
    wrong_cell stale "$rep" new old create "$NS" "$NAME" "r$rep-new" "$NEW_URI"
    cut_cell "$rep"
    wrong_cell rollback "$rep" old new rollback "$NS" "$NAME"
    stray_end
    wrong_cell stale-acted "$rep" new old create "$NS" "$NAME" "r$rep-again" "$NEW_URI"
    stray_end
    clean_cell clean-release "$rep" new
    wrong_cell rollback-acted "$rep" old new rollback "$NS" "$NAME"
    stray_end
    clean_cell clean-rollback "$rep" old
  done
  for ((rep = 1; rep <= reps; rep++)); do
    time_left "$(bound NOSTART)" || no_result "the time left does not hold r$rep-nostart"
    nostart_cell "$rep"
  done
  python3 -B "$HERE/score.py" study "$OUT" >"$OUT/verdict.txt" 2>&1 || rc=$?
  cat "$OUT/verdict.txt"
  # A refuted prediction is a result; 2 says that there is none, and so does a scorer that did not reach its end.
  grep -qx 'scored to the end' "$OUT/verdict.txt" || die "the scorer did not finish: $(tail -n 1 "$OUT/verdict.txt")"
  [ "$rc" -le 1 ] || die "the scorer found no result: $(grep -m1 'no result' "$OUT/verdict.txt" || echo "exit $rc")"
}

trap stop_all EXIT
case ${1:-} in prepare) prepare ;; run) run ;; *) echo "usage: run.sh prepare|run" >&2; exit 2 ;; esac
