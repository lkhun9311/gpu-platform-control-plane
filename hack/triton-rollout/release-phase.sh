# shellcheck shell=bash
# The release phase of hack/triton-rollout-kind.sh, which sources this after its capacity checks and calls release_phase.
#
# It puts the control API and the gateway into the cluster and makes one release and one rollback of a Triton deployment through ModelReleaseService.
# The odd replica of each case is a Pod of the operator's own template with one annotation changed, put behind the Service beside the operator's replicas.
# Every stream is written down as it came, and hack/triton-rollout/judge.py decides from the files alone.
#
# It uses the caller's k, run, die, log, check, wait_for, gpus, ready and status, and its variables.

RL=rl
RL_BEFORE=aa8e72537993ba99e69dfaafa59ed015b17504d1
RL_RELEASED=$(printf '1%.0s' $(seq 40))
RL_URI=hf://Qwen/Qwen2.5-3B-Instruct
RL_TENANT=triton-release
RL_MODEL_JSON=platform.lkhun9311.github.io/triton-model.json
API_NS=control-api
API_PORT=${GRPC_PORT:-39191}
RL_FORWARDER=""
RL_SECRETS=""

release_phase_end() {
  # The forwarder runs in a process group of its own, so its loop and the kubectl it started end together.
  [ -z "$RL_FORWARDER" ] || kill -- "-$RL_FORWARDER" 2>/dev/null
  # The keys and tokens are of this cluster only, and they end with it.
  [ -z "$RL_SECRETS" ] || rm -rf "$RL_SECRETS"
}

# release_images builds what only this phase runs, before a cluster exists that a failed build would waste.
release_images() {
  (cd services/control-api && timeout 900 ./gradlew bootJar --max-workers=4 --console=plain) >>"$LOG" 2>&1 || die "control API jar"
  run docker build --provenance=false -t "control-api:$TAG" services/control-api || die "control API image"
  run make docker-build-gateway GATEWAY_IMG="gateway:$TAG" || die "gateway image"
  RL_SECRETS=$(mktemp -d) || die "a private directory"
  # The client is started by java directly, because Gradle turns every refusal into the same exit and adds its own output.
  cat >"$RL_SECRETS/cli.gradle" <<'GRADLE'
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
  (cd services/control-api && timeout 900 ./gradlew -q --init-script "$RL_SECRETS/cli.gradle" cliCommand) >"$RL_SECRETS/cli" 2>>"$LOG" || die "the release client"
  [[ -x "$(sed -n 1p "$RL_SECRETS/cli")" && -n "$(sed -n 2p "$RL_SECRETS/cli")" ]] || die "the release client has no class path"
}

# call REVISION VERB ARGS... makes one call as the tenant's admin and prints its JSON lines; a refusal is a line too.
call() {
  local revision=$1
  shift
  RELEASE_CLI_TOKEN=$(cat "$RL_SECRETS/token") RELEASE_CLI_TENANT_KEY=$(cat "$RL_SECRETS/key") RELEASE_CLI_MODEL_REVISION=$revision \
    RELEASE_CLI_CA_FILE=$RL_SECRETS/ca.crt RELEASE_CLI_SERVER_NAME=control-api.$API_NS.svc \
    timeout --foreground -k 5 400 "$(sed -n 1p "$RL_SECRETS/cli")" -cp "$(sed -n 2p "$RL_SECRETS/cli")" \
    io.github.lkhun9311.gpuaas.controlapi.release.grpc.ReleaseCliKt "127.0.0.1:$API_PORT" "$@" 2>>"$LOG"
}
# follow FILE streams the deployment's rollout into FILE until it is READY or the server's time is up.
follow() {
  call "" stream "$NS" "$RL" "$(status "$RL" | jq -r .metadata.generation)" >"$EVIDENCE/$1"
  log "  $1: $(jq -s -c '[.[] | .state // .error] | unique_by(.) | map(sub("ROLLOUT_STATE_"; ""))' "$EVIDENCE/$1" 2>>"$LOG")"
}
api_answers() { call "" stream "$NS" "$RL" 0 | head -n 1 | grep -q '"state"'; }

api_manifest() {
  cat <<EOF
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata: {name: triton-rollout-control-api}
rules:
  - {apiGroups: [platform.lkhun9311.github.io], resources: [inferencedeployments], verbs: [get, update]}
  - {apiGroups: [platform.lkhun9311.github.io], resources: [gpuquotapolicies], verbs: [list]}
  - {apiGroups: [""], resources: [namespaces], verbs: [get]}
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata: {name: triton-rollout-control-api}
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: ClusterRole, name: triton-rollout-control-api}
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
          image: control-api:$TAG
          imagePullPolicy: Never
          env:
            - {name: CONTROL_API_DB_URL, value: "jdbc:postgresql://postgres:5432/control_api"}
            - {name: CONTROL_API_DB_USER, value: control_api}
            - {name: CONTROL_API_DB_PASSWORD, valueFrom: {secretKeyRef: {name: control-api-db, key: password}}}
            - {name: CONTROL_API_KEY_SNAPSHOT_ENABLED, value: "false"}
            - {name: SPRING_CONFIG_ADDITIONAL_LOCATION, value: "file:/etc/control-api/"}
          ports: [{name: http, containerPort: 8080}, {name: grpc, containerPort: 9090}]
          readinessProbe: {httpGet: {path: /actuator/health/readiness, port: http}, periodSeconds: 2}
          resources: {limits: {memory: 1Gi}}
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
EOF
}

# release_platform installs the gateway, the control API and the rule that holds a release's fields for it.
release_platform() {
  local issuer sa
  (umask 077 && head -c 24 /dev/urandom | base64 | tr -d '/+=\n' >"$RL_SECRETS/db" &&
    printf 'gpk_%s' "$(head -c 24 /dev/urandom | base64 | tr -d '/+=\n')" >"$RL_SECRETS/key") || die "the run's keys"
  printf %s "$RL_TENANT" >"$RL_SECRETS/tenant"
  # The cluster gets the key's hash, which is all the gateway needs.
  k -n "$SYS" create secret generic gateway-api-keys --from-file="sha256-$(sha256sum <"$RL_SECRETS/key" | cut -d' ' -f1)=$RL_SECRETS/tenant" >>"$LOG" 2>&1 || die "the key's hash"
  kubectl kustomize config/gateway >"$OUT/gateway.yaml" || die "render gateway"
  run k apply --server-side -f "$OUT/gateway.yaml" || die "gateway"
  run k -n "$SYS" set image deploy/gateway "gateway=gateway:$TAG" || die "gateway image set"
  run k -n "$SYS" rollout status deploy/gateway --timeout=180s || die "gateway rollout"
  run k apply -f config/policy/release-owned-fields.yaml || die "the policy of the release's fields"

  run k create namespace "$API_NS" || die "namespace $API_NS"
  for sa in control-api release-admin; do run k -n "$API_NS" create serviceaccount "$sa" || die "service account $sa"; done
  (umask 077 && k -n "$API_NS" create token release-admin --audience=control-api --duration=4h >"$RL_SECRETS/token") 2>>"$LOG" || die "the caller's token"
  issuer=$(kube_token_issuer "$RL_SECRETS" k 2>>"$LOG") || die "the cluster's token issuer"
  # A stream that is held out lasts as long as the server lets it, so that time is short here.
  cat >"$RL_SECRETS/application.yaml" <<EOF
control-api:
  tokens:
    issuers:
      - issuer: "$issuer"
        kind: WORKLOAD
        audience: control-api
        jwk-set-file: /etc/control-api/jwks.json
        callers: [{subject: "system:serviceaccount:$API_NS:release-admin", role: TENANT_ADMIN, tenant: $RL_TENANT}]
  grpc:
    max-stream-duration: 40s
    rollout-poll-interval: 500ms
    served-check-interval: 1s
    release-gateway-url: http://gateway.$SYS.svc:8080
    releases-enabled: true
    tls: {certificate-file: /etc/control-api-tls/tls.crt, private-key-file: /etc/control-api-tls/tls.key}
EOF
  { grpc_tls_ca "$RL_SECRETS" && grpc_tls_cert "$RL_SECRETS" "control-api.$API_NS.svc"; } >>"$LOG" 2>&1 || die "the control API's certificate"
  k -n "$API_NS" create secret generic control-api-db --from-file=password="$RL_SECRETS/db" >>"$LOG" 2>&1 || die "the database's secret"
  k -n "$API_NS" create secret generic control-api-config --from-file=application.yaml="$RL_SECRETS/application.yaml" --from-file=jwks.json="$RL_SECRETS/jwks.json" >>"$LOG" 2>&1 || die "the control API's settings"
  k -n "$API_NS" create secret tls control-api-grpc-tls --cert="$RL_SECRETS/tls.crt" --key="$RL_SECRETS/tls.key" >>"$LOG" 2>&1 || die "the control API's TLS secret"
  api_manifest | k apply -f - >>"$LOG" 2>&1 || die "the control API"
  run k -n "$API_NS" rollout status deploy/postgres --timeout=300s || die "postgres rollout"
  run k -n "$API_NS" rollout status deploy/control-api --timeout=300s || die "control API rollout"
  # The bundle's own Role is the one right to read a Pod, so the phase also shows that no other is needed.
  hack/tenant/render.sh "$RL_TENANT" "$NS" --stdout | awk 'BEGIN{RS="---\n"; ORS="---\n"} /name: control-api-served-revision/' >"$OUT/pod-reader.yaml"
  [ "$(grep -c '^kind: Role' "$OUT/pod-reader.yaml")" = 2 ] || die "the tenant bundle no longer holds the control API's right to read Pods"
  run k apply -f "$OUT/pod-reader.yaml" || die "the right to read $NS's Pods"
  set -m
  (while :; do
    kubectl --context "$KCTX" -n "$API_NS" port-forward svc/control-api "$API_PORT:9090" >>"$LOG" 2>&1
    sleep 1
  done) &
  RL_FORWARDER=$!
  set +m
}

# odd_pod NAME REVISION puts a Ready replica behind the Service that was given REVISION, whatever the deployment serves.
odd_pod() {
  local selector
  selector=$(k -n "$NS" get service "$RL" -o json | jq -c .spec.selector) || die "read the Service"
  # The operator's own template, without the resources, so that it needs no place of its own on the node.
  # It has no drain either, because a drain has to be shorter than the Pod's one second of grace.
  k -n "$NS" get deploy "$RL" -o json | jq --arg n "$1" --arg r "$2" --arg key "$RL_MODEL_JSON" --argjson labels "$selector" '
    .spec.template as $t | {apiVersion: "v1", kind: "Pod",
      metadata: {name: $n, labels: $labels, annotations: ($t.metadata.annotations | .[$key] |= (fromjson | .revision = $r | tojson))},
      spec: ($t.spec | del(.containers[0].resources, .containers[0].lifecycle) | .terminationGracePeriodSeconds = 1)}' >"$EVIDENCE/$1.json" || die "write the Pod $1"
  run k -n "$NS" create -f "$EVIDENCE/$1.json" || die "create the Pod $1"
  wait_for "$1 behind the Service" behind_service "$1" || die "$1 behind the Service"
}
slices() { k -n "$NS" get endpointslices -l "kubernetes.io/service-name=$RL" -o json 2>>"$LOG"; }
behind_service() { slices | jq -e --arg p "$1" 'any(.items[].endpoints[]?; .targetRef.name == $p and .conditions.ready)' >/dev/null; }
left_service() { slices | jq -e --arg p "$1" 'all(.items[].endpoints[]?; .targetRef.name != $p)' >/dev/null; }
remove_pod() {
  run k -n "$NS" delete pod "$1" --wait=true --timeout=60s || die "delete the Pod $1"
  wait_for "$1 to leave the Service" left_service "$1" || die "$1 to leave the Service"
}
# settled: the rollout is done and the Service holds the operator's own two replicas and nothing on its way out.
settled() {
  ready "$RL" && [ "$(k -n "$NS" get pods -l "app.kubernetes.io/instance=$RL" -o name 2>>"$LOG" | wc -l)" = 2 ] &&
    [ "$(slices | jq '[.items[].endpoints[]? | select(.conditions.ready)] | length')" = 2 ]
}

release_phase() {
  local name verdict edited
  NS=$RL_TENANT
  EVIDENCE=$OUT/release
  mkdir -p "$EVIDENCE" || die "the evidence directory"
  # Three places: the surge engine beside the two that serve; the odd Pods ask for none.
  gpus 3
  run k create namespace "$NS" || die "namespace $NS"
  run k label namespace "$NS" "platform.lkhun9311.github.io/tenant=$RL_TENANT" || die "label $NS"
  release_platform
  cat <<EOF | k apply -f - >>"$LOG" 2>&1 || die "the tenant's policy and deployment"
apiVersion: platform.lkhun9311.github.io/v1
kind: GPUQuotaPolicy
metadata: {name: $RL_TENANT}
spec: {tenant: $RL_TENANT, targetNamespace: $NS, gpuClass: a10g, limits: {gpuCount: 4}, rateLimit: {requestsPerMinute: 6000, burst: 100}}
---
apiVersion: platform.lkhun9311.github.io/v1
kind: InferenceDeployment
metadata: {name: $RL, namespace: $NS, labels: {platform.lkhun9311.github.io/release-owner: control-api}}
spec:
  model: {name: qwen, storageUri: "$RL_URI"}
  image: $TRITON_IMAGE
  gpuCount: 1
  replicas: 2
  engine:
    rollout: Surge
    capacityPolicy: Wait
    triton: {profile: 26.10-vllm-a10g, modelRevision: $RL_BEFORE, defaultMaxTokens: 1024}
EOF
  wait_for "$RL to serve" settled || die "the deployment to release to serve"
  wait_for "the control API to answer" api_answers || die "the control API to answer"
  jq -n -c --arg before "$RL_BEFORE" --arg released "$RL_RELEASED" \
    '{before: $before, released: $released, replicas: 2, wrong: "rl-wrong", edited: "rl-edited"}' >"$EVIDENCE/case.json"

  log "== release"
  call "$RL_RELEASED" create "$NS" "$RL" r2 "$RL_URI" >"$EVIDENCE/release.jsonl"
  # A release that was refused leaves nothing to wait for, and the judgement says so from the answer.
  if ! jq -e 'has("current")' "$EVIDENCE/release.jsonl" >/dev/null 2>&1; then
    log "  the release was not made: $(head -c 400 "$EVIDENCE/release.jsonl")"
  else
    wait_for "the release to roll out" settled
    follow release-ready.jsonl

    odd_pod rl-wrong "$RL_BEFORE"
    follow release-mismatch.jsonl
    remove_pod rl-wrong

    # The object is made to say the released revision, after the engine has read the one before.
    odd_pod rl-edited "$RL_BEFORE"
    edited=$(k -n "$NS" get pod rl-edited -o json | jq -r --arg key "$RL_MODEL_JSON" --arg r "$RL_RELEASED" '.metadata.annotations[$key] | fromjson | .revision = $r | tojson')
    run k -n "$NS" annotate pod rl-edited --overwrite "$RL_MODEL_JSON=$edited" || die "edit the annotation"
    k -n "$NS" get pod rl-edited -o json --show-managed-fields >"$EVIDENCE/rl-edited-after.json" 2>>"$LOG"
    follow release-unverified.jsonl
    k -n "$NS" logs rl-edited >"$EVIDENCE/edited-engine.log" 2>>"$LOG"
    remove_pod rl-edited

    log "== rollback"
    call "" rollback "$NS" "$RL" >"$EVIDENCE/rollback.jsonl"
    if jq -e 'has("current")' "$EVIDENCE/rollback.jsonl" >/dev/null 2>&1; then
      wait_for "the rollback to roll out" settled
      odd_pod rl-wrong "$RL_RELEASED"
      follow rollback-mismatch.jsonl
      remove_pod rl-wrong
      follow rollback-ready.jsonl
    fi
  fi
  { status "$RL"; k -n "$NS" get pods -o json --show-managed-fields; } >"$EVIDENCE/objects.json" 2>>"$LOG"
  k -n "$API_NS" logs deploy/control-api >"$EVIDENCE/control-api.log" 2>&1
  k -n "$SYS" logs deploy/gateway >"$EVIDENCE/gateway.log" 2>&1

  python3 -I -B hack/triton-rollout/judge.py "$EVIDENCE" >"$EVIDENCE/verdicts.json" 2>>"$LOG"
  for name in release_ready release_mismatch release_unverified rollback; do
    # A judgement that did not run leaves no verdict, which is no result and not a pass.
    verdict=$(jq -r --arg n "$name" '.[$n].verdict // "no result"' "$EVIDENCE/verdicts.json" 2>>"$LOG")
    check "$name" "${verdict:-no result}" "$(jq -r --arg n "$name" '.[$n].why // ""' "$EVIDENCE/verdicts.json" 2>>"$LOG")"
  done
}
