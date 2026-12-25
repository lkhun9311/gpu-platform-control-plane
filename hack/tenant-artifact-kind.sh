#!/usr/bin/env bash
# Shows on kind that the object store itself refuses one tenant the model of another, and that no tenant's engine holds the credential (issue #972).
#
# The cluster is hack/lib/delegated-kind.sh's: the operator under its own role and two tenants in the shipped bundle.
# Beside them runs an S3-compatible store that enforces policies (config/model-store/kind/), with one user for each tenant's model reader, held to config/model-store/reader-policy.json.tmpl.
# The platform's own init container (cmd/modelfetch) downloads each model.
# The engine is hack/tenant-artifact/engine, which plays a tenant's image: it prints the files it was given and every credential it can find.
# Each check lands in summary.json as pass or fail beside the facts it was decided on:
#   policy         the API server finds nothing in the admission policy that the kind's schema does not have
#   own            each tenant's engine becomes Ready on its own model, with the bytes that were stored, on a mount it cannot write; it finds no credential, and the store refuses what it asks for itself
#   admission      the second layer: a deployment of tenant A that names tenant B's model is refused by the policy
#   store          with the policy's binding removed the same deployment is admitted, the store answers A's credential 403 AccessDenied, the object says so, and the engine never starts, while tenant B's engine has that very model; with A's keys listing the bucket, listing B's prefix, writing and removing are refused as well, and so is a request without keys
#   widened        the check before it can fail: with A's policy widened to the whole bucket the same deployment gets B's model, and once it is narrow again it is refused again
#   pinned         a file replaced in the store after its digest was put in the spec does not reach the engine
#   others         an engine that asks for no download runs as before, with neither the init container nor the reader's identity
#   letgo          deployments that break the admission policy are deleted with it in place, in the foreground, in the background and orphaning, by themselves and through an owner; nothing is left in deletion
#
# It costs nothing: no GPU, no cloud, and the model is a small file of random bytes.
# The store on kind stands for S3 in one thing, that it enforces this policy document; IAM, STS and the token of the Pod are not tried here.
#
#   OUT=dir      where logs and objects go; it must be empty or absent
#   KEEP=1       leaves the cluster up
#   MEM_GB=12    refuses to start with less memory available
#
# Exit 0 is every check passing, 1 a check that failed, 2 a setup failure.
set -uo pipefail
# shellcheck source=hack/lib/kind-owned.sh
. "$(dirname "$0")/lib/kind-owned.sh" || exit 2
cd "$(dirname "$0")/.." || exit 2
# shellcheck source=hack/gie-epp/versions.env
. hack/gie-epp/versions.env

NAME=tenant-artifact
# shellcheck source=hack/lib/delegated-kind.sh
. hack/lib/delegated-kind.sh || exit 2
POLICY=tenant-artifact-prefix
BUCKET=models
MODEL=chat/r1
INTERNAL=http://store.model-store.svc.cluster.local:9000
# mc, MinIO's client; no tag of it is worth more than its digest.
MC_IMAGE="cgr.dev/chainguard/minio-client@sha256:8e650b42b87a4a9e36bb20df23773d800380a9e71ae5e093d2c0fc351b55083b"

begin
log "== images, built from this commit"
images
image model-fetch ./cmd/modelfetch model-fetch '["/model-fetch"]'
# It asks for an object that is there, so what it is refused is the object and not a wrong name.
image artifact-engine ./hack/tenant-artifact/engine engine "[\"/engine\",\"--object=$INTERNAL/$BUCKET/$A/$MODEL/weights\"]"
log "== cluster, platform, policies"
cluster operator gateway stub artifact-engine model-fetch
platform
run k -n "$SYS" patch "$OP" --type=json -p "[{\"op\":\"add\",\"path\":\"/spec/template/spec/containers/0/args/-\",\"value\":\"--model-fetch-image=model-fetch:$TAG\"}]" || die "the downloader's image"
run k -n "$SYS" rollout status "$OP" --timeout=180s || die "operator rollout"
kubectl kustomize config/policy >"$WORK/policy.yaml" || die "render config/policy"
run k apply -f "$WORK/policy.yaml" || die "policies"
types='{}'
end=$(($(date +%s) + 60))
until types=$(k get validatingadmissionpolicy "$POLICY" -o json | jq -c '{checked: (.status.typeChecking != null and .status.observedGeneration == .metadata.generation), warnings: (.status.typeChecking.expressionWarnings // [])}') &&
  [ "$(jq .checked <<<"$types")" = true ]; do
  [ "$(date +%s)" -lt "$end" ] || break
  sleep 1
done
r=fail
[ "$(jq '.checked and .warnings == []' <<<"$types")" = true ] && r=pass
check policy "$r" "$types"

log "== the store, two models and one reader for each tenant"
# The keys live for this run only and never on a command line, which any user of the machine can read.
umask 077
secret() { head -c 24 /dev/urandom | base64 | tr -d '/+=\n'; }
ROOT_KEY=$(secret)
k create namespace model-store --dry-run=client -o yaml | k apply -f - >>"$LOG" 2>&1 || die "namespace model-store"
printf 'MINIO_ROOT_USER=root-user\nMINIO_ROOT_PASSWORD=%s\n' "$ROOT_KEY" >"$WORK/root.env"
run k -n model-store create secret generic root --from-env-file="$WORK/root.env" || die "root keys"
run k apply -f config/model-store/kind/store.yaml || die "store"
run k -n model-store rollout status deploy/store --timeout=180s || die "store rollout"
# mc and curl reach the store through a port of the node, on the address only this machine can reach.
# A port-forward ended with the first connection that closed early, and with it every later answer.
run k -n model-store patch service store --type=json -p '[{"op":"replace","path":"/spec/type","value":"NodePort"}]' || die "a port of the node"
PORT=$(k -n model-store get service store -o jsonpath='{.spec.ports[0].nodePort}')
STORE="$(docker inspect "$CLUSTER-control-plane" --format '{{.NetworkSettings.Networks.kind.IPAddress}}'):$PORT"
[[ $STORE =~ ^[0-9.]+:[0-9]+$ ]] || die "the store's address on the node"
# mc ARGS... as the user in MC_HOST_store, which the caller exports.
mc() {
  docker run --rm --network host --tmpfs /tmp:mode=1777 -e MC_CONFIG_DIR=/tmp/mc -e MC_HOST_store -v "$WORK/store:/w:ro" "$MC_IMAGE" "$@"
}
mkdir -p "$WORK/store"
chmod 755 "$WORK/store"
export MC_HOST_store="http://root-user:$ROOT_KEY@$STORE"
mc mb "store/$BUCKET" >>"$LOG" 2>&1 || die "bucket"
declare -A SUM PIN READER_KEY
for t in "$A" "$B"; do
  mkdir -p "$WORK/store/$t/tokenizer"
  head -c 1048576 /dev/urandom >"$WORK/store/$t/weights"
  echo "{\"tenant\": \"$t\"}" >"$WORK/store/$t/tokenizer/config.json"
  (cd "$WORK/store/$t" && sha256sum weights tokenizer/config.json >SHA256SUMS) || die "the manifest of $t"
  chmod -R a+rX "$WORK/store/$t"
  SUM[$t]=$(sha256sum "$WORK/store/$t/weights" | cut -d' ' -f1)
  PIN[$t]=$(sha256sum "$WORK/store/$t/SHA256SUMS" | cut -d' ' -f1)
  mc cp -r "/w/$t/" "store/$BUCKET/$t/$MODEL/" >>"$LOG" 2>&1 || die "store the model of $t"
  hack/tenant/model-reader.sh policy "$t" "$BUCKET" >"$WORK/store/$t.json" || die "policy of $t"
  chmod 644 "$WORK/store/$t.json"
  cp "$WORK/store/$t.json" "$OUT/results/reader-policy-$t.json"
  READER_KEY[$t]=$(secret)
  # mc reads the key from its input when it is not given as an argument.
  printf '%s\n%s\n' "reader-$t" "${READER_KEY[$t]}" | docker run -i --rm --network host --tmpfs /tmp:mode=1777 -e MC_CONFIG_DIR=/tmp/mc -e MC_HOST_store "$MC_IMAGE" admin user add store >>"$LOG" 2>&1 || die "user of $t"
  mc admin policy create store "read-$t" "/w/$t.json" >>"$LOG" 2>&1 || die "store the policy of $t"
  mc admin policy attach store "read-$t" --user "reader-$t" >>"$LOG" 2>&1 || die "attach the policy of $t"
  printf 'AWS_ACCESS_KEY_ID=reader-%s\nAWS_SECRET_ACCESS_KEY=%s\nAWS_REGION=us-east-1\nAWS_ENDPOINT_URL_S3=%s\n' "$t" "${READER_KEY[$t]}" "$INTERNAL" >"$WORK/$t.env"
  run k -n "$t" create secret generic model-reader --from-env-file="$WORK/$t.env" || die "keys of $t"
  sed "s/__NAMESPACE__/$t/" config/model-store/kind/tenant-egress.yaml.tmpl | k apply -f - >>"$LOG" 2>&1 || die "egress of $t"
done
address() { echo "s3://$BUCKET/$1/$MODEL"; }

# engine NAMESPACE NAME TENANT prints a deployment in NAMESPACE that asks for TENANT's model.
engine() {
  cat <<YAML
apiVersion: platform.lkhun9311.github.io/v1
kind: InferenceDeployment
metadata: {name: $2, namespace: $1}
spec: {model: {name: $2, storageUri: "$(address "$3")", manifestSHA256: "${PIN[$3]}"}, image: "artifact-engine:$TAG", gpuCount: 0, replicas: 1, port: 8080}
YAML
}
# newest NAMESPACE NAME SINCE prints the newest engine Pod of a deployment that is not the Pod SINCE, or null.
newest() {
  k -n "$1" get pods -l "app.kubernetes.io/instance=$2" -o json 2>>"$LOG" | jq -c --arg not "$3" '[.items[] | select(.metadata.uid != $not and .metadata.deletionTimestamp == null)] | sort_by(.metadata.creationTimestamp) | last'
}
# outcome NAMESPACE NAME SINCE SECONDS waits until the newest Pod's download has ended either way and the object says so, and prints both sides.
# started is whether the engine's container ever ran, and engine is the line it printed.
outcome() {
  local end=$(($(date +%s) + $4)) pod o='null' line infd
  while [ "$(date +%s)" -lt "$end" ]; do
    pod=$(newest "$1" "$2" "$3")
    if [ -n "$pod" ] && [ "$pod" != null ]; then
      infd=$(k -n "$1" get inferencedeployment "$2" -o json 2>>"$LOG")
      line=$(k -n "$1" logs "$(jq -r .metadata.name <<<"$pod")" -c server 2>/dev/null | grep -m1 '"files"')
      o=$(jq -cn --argjson p "$pod" --argjson d "${infd:-null}" --argjson e "${line:-null}" '
        ($p.status.initContainerStatuses // [] | map(select(.name == "model-fetch")) | first) as $i | ($p.status.containerStatuses // [] | first) as $c
        | {download: (($i.state.terminated // $i.lastState.terminated) as $t | if $t then {exitCode: $t.exitCode, message: $t.message} else null end),
           started: (($c.started // false) or ($c.restartCount // 0) > 0 or $c.state.running != null), engine: $e,
           object: {phase: $d.status.phase, readyReplicas: ($d.status.readyReplicas // 0), available: ($d.status.conditions // [] | map(select(.type == "Available")) | first | {status, reason, message})}}')
      [ "$(jq '(.engine != null and .object.available.status == "True") or ((.download.exitCode // 0) != 0 and (.object.available.reason | startswith("ModelFetch")))' <<<"$o")" = true ] && { echo "$o"; return 0; }
    fi
    sleep 1
  done
  echo "$o"
  return 1
}
# has TENANT is the test that an outcome is a running engine with TENANT's model.
has() { jq --arg sum "${SUM[$1]}" '.object.phase == "Ready" and .engine.files.weights == $sum and (.engine.files | keys) == ["tokenizer/config.json", "weights"]'; }

log "== each tenant's own"
r=pass
facts='{}'
for t in "$A" "$B"; do
  engine "$t" chat "$t" | k apply -f - >>"$LOG" 2>&1 || die "$t's own deployment"
done
for t in "$A" "$B"; do
  o=$(outcome "$t" chat none 120) || r=fail
  p=$(newest "$t" chat none | jq -c '{serviceAccount: .spec.serviceAccountName, initImage: .status.initContainerStatuses[0].imageID, engineImage: .status.containerStatuses[0].imageID,
    engineMounts: [.spec.containers[0].volumeMounts[] | {mountPath, readOnly}], engineEnvFrom: (.spec.containers[0].envFrom // [])}')
  [ "$(has "$t" <<<"$o")" = true ] || r=fail
  [ "$(jq '.engine | .variables == [] and .tokens == [] and (.writeError | contains("read-only file system")) and .storeStatus == 403 and .storeCode == "AccessDenied"' <<<"$o")" = true ] || r=fail
  [ "$(jq '.serviceAccount == "model-reader" and .engineEnvFrom == [] and .engineMounts == [{mountPath: "/model", readOnly: true}]' <<<"$p")" = true ] || r=fail
  facts=$(jq -c --arg t "$t" --arg sum "${SUM[$t]}" --argjson o "$o" --argjson p "$p" '. + {($t): {stored: $sum, outcome: $o, pod: $p}}' <<<"$facts")
done
# The same image, handed the credentials by an administrator, has to find them; otherwise finding none above would mean nothing.
k -n "$A" create -f - >>"$LOG" 2>&1 <<YAML || die "the engine that is handed the credentials"
apiVersion: v1
kind: Pod
metadata: {name: handed, namespace: $A}
spec:
  serviceAccountName: model-reader
  automountServiceAccountToken: true
  containers: [{name: server, image: "artifact-engine:$TAG", args: ["--model-path=/etc/passwd"], envFrom: [{secretRef: {name: model-reader}}]}]
YAML
run k -n "$A" wait pod/handed --for=condition=Ready --timeout=60s || die "the engine that is handed the credentials did not start"
handed=null
for _ in $(seq 1 30); do
  line=$(k -n "$A" logs handed 2>/dev/null | grep -m1 '"files"') && { handed=$(jq -c '{variables, tokens}' <<<"$line"); break; }
  sleep 1
done
run k -n "$A" delete pod handed --timeout=60s || die "remove the engine that is handed the credentials"
[ "$(jq '(.variables | index("AWS_SECRET_ACCESS_KEY")) != null and (.tokens | any(endswith("/token")))' <<<"$handed")" = true ] || r=fail
check own "$r" "$(jq -c --argjson h "$handed" '. + {sameImageHandedTheCredentials: $h}' <<<"$facts")"

log "== tenant A names tenant B's model, with the admission policy"
enforced() {
  local end=$(($(date +%s) + 60))
  until [[ "$(engine "$A" probe "$B" | k create --dry-run=server -f - 2>&1)" == *"ValidatingAdmissionPolicy '$POLICY'"* ]]; do
    [ "$(date +%s)" -lt "$end" ] || die "the policy was not enforced within a minute"
    sleep 1
  done
}
enforced
r=fail
out=$(engine "$A" crossing "$B" | k create -f - 2>&1) || r=pass
[[ $out == *"ValidatingAdmissionPolicy '$POLICY'"* ]] || r=fail
check admission "$r" "$(jq -cn --arg m "$(tail -1 <<<"$out" | sed 's/.*denied request: //')" '{message: $m}')"

log "== the same without it: the store decides"
unenforced() {
  local end
  run k delete validatingadmissionpolicybinding "$POLICY" || die "remove the binding"
  end=$(($(date +%s) + 60))
  until engine "$A" probe "$B" | k create --dry-run=server -f - >>"$LOG" 2>&1; do
    [ "$(date +%s)" -lt "$end" ] || die "the policy was still enforced a minute after its binding went"
    sleep 1
  done
}
unenforced
engine "$A" crossing "$B" | k create -f - >>"$LOG" 2>&1 || die "the crossing deployment without the policy"
# crossing SINCE decides whether the store kept tenant B's model from tenant A's deployment, and leaves what happened in $s.
crossing() {
  s=$(outcome "$A" crossing "$1" 120) || return 1
  [ "$(jq --arg want "the store answered 403 AccessDenied for $(address "$B")/SHA256SUMS" '.download == {exitCode: 3, message: $want} and .started == false and .engine == null
    and .object.phase == "Degraded" and .object.readyReplicas == 0 and .object.available == {status: "False", reason: "ModelFetchRefused", message: $want}' <<<"$s")" = true ]
}
r=pass
crossing none || r=fail
refusal=$s
control=$(outcome "$B" chat none 30)
[ "$(has "$B" <<<"$control")" = true ] || r=fail
# denied ARGS... is whether tenant A's keys are refused by the store and not by anything else.
# mc has two wordings for the store's AccessDenied, one for listings and one for objects.
denied() {
  local said
  if ! said=$(mc "$@" 2>&1) && [[ $said == *"Access Denied"* || $said == *"Insufficient permissions to access this path"* ]]; then echo true; return; fi
  echo "not refused: mc $*: $said" >>"$LOG"
  echo false
}
export MC_HOST_store="http://reader-$A:${READER_KEY[$A]}@$STORE"
keys=$(jq -cn --argjson own "$(mc ls "store/$BUCKET/$A/" >>"$LOG" 2>&1 && echo true || echo false)" --argjson root "$(denied ls "store/$BUCKET/")" \
  --argjson other "$(denied ls "store/$BUCKET/$B/")" --argjson write "$(denied cp "/w/$A/weights" "store/$BUCKET/$A/chat/r2/weights")" \
  --argjson remove "$(denied rm "store/$BUCKET/$A/$MODEL/weights")" '{listsItsOwn: $own, refused: {listTheBucket: $root, listTheOther: $other, write: $write, remove: $remove}}')
export MC_HOST_store="http://root-user:$ROOT_KEY@$STORE"
[ "$(jq '.listsItsOwn and (.refused | all)' <<<"$keys")" = true ] || r=fail
# What the store holds afterwards is the last word on the two writes.
held=$(mc ls -r --json "store/$BUCKET/" 2>>"$LOG" | jq -r .key | sort | tr '\n' ' ')
want=
for t in "$A" "$B"; do for f in SHA256SUMS tokenizer/config.json weights; do want+="$t/$MODEL/$f "; done; done
[ "$held" = "$want" ] || r=fail
anonymous=$(curl -s -o /dev/null -w '%{http_code}' "http://$STORE/$BUCKET/$B/$MODEL/weights")
[ "$anonymous" = 403 ] || r=fail
check store "$r" "$(jq -cn --argjson a "$refusal" --argjson b "$control" --argjson k "$keys" --argjson anon "$anonymous" --arg held "$held" \
  '{tenantAsDeployment: $a, tenantBsOnTheSameModel: $b, tenantAsKeys: $k, heldAfterwards: $held, withoutKeys: $anon}')"

log "== the same with tenant A's policy widened to the bucket"
jq --arg all "arn:aws:s3:::$BUCKET/*" '.Statement[0].Resource = [$all]' "$WORK/store/$A.json" >"$WORK/store/wide.json" || die "widen"
chmod 644 "$WORK/store/wide.json"
# put FILE replaces tenant A's policy and the engine Pod that asked under the old one, whose UID it leaves in $was.
put() {
  mc admin policy detach store "read-$A" --user "reader-$A" >>"$LOG" 2>&1 || die "detach"
  mc admin policy create store "read-$A" "/w/$1" >>"$LOG" 2>&1 || die "replace the policy"
  mc admin policy attach store "read-$A" --user "reader-$A" >>"$LOG" 2>&1 || die "attach"
  was=$(k -n "$A" get pods -l app.kubernetes.io/instance=crossing -o json | jq -r '[.items[] | select(.metadata.deletionTimestamp == null)] | if length == 1 then .[0].metadata.uid else empty end')
  [ -n "$was" ] || die "tell the old engine from the new"
  run k -n "$A" delete pod -l app.kubernetes.io/instance=crossing --timeout=60s || die "a new engine"
}
put wide.json
r=fail
# The same function that passed above has to fail now, or it would pass whatever the store did.
crossing "$was" || r=pass
[ "$(has "$B" <<<"$s")" = true ] || r=fail
widened=$s
put "$A.json"
crossing "$was" || r=fail
check widened "$r" "$(jq -cn --argjson w "$widened" --argjson n "$s" '{widened: $w, narrowAgain: $n}')"

log "== a model replaced behind its digest"
mc cp "/w/$B/weights" "store/$BUCKET/$A/$MODEL/weights" >>"$LOG" 2>&1 || die "replace a file"
was=$(newest "$A" chat none | jq -r .metadata.uid)
run k -n "$A" delete pod -l "$CHAT_PODS" --timeout=60s || die "a new engine"
r=pass
s=$(outcome "$A" chat "$was" 120) || r=fail
[ "$(jq --arg uri "$(address "$A")/weights" '.download.exitCode == 1 and .started == false and .object.available.reason == "ModelFetchFailed" and (.object.available.message | startswith($uri + " has SHA-256"))' <<<"$s")" = true ] || r=fail
check pinned "$r" "$s"

log "== an engine that needs no store"
infd "$A" plain 1 Service
r=fail
run k -n "$A" wait inferencedeployment/plain --for=jsonpath='{.status.phase}'=Ready --timeout=120s && r=pass
p=$(k -n "$A" get pods -l app.kubernetes.io/instance=plain -o json | jq -c '.items[0].spec | {serviceAccount: (.serviceAccountName // "default"), initContainers: (.initContainers // [])}')
[ "$p" = '{"serviceAccount":"default","initContainers":[]}' ] || r=fail
check others "$r" "$p"

log "== every kind of delete, with the policy in place"
# owned NAME OWNER is a deployment that breaks the policy and that a ConfigMap owns.
owned() {
  run k -n "$A" create configmap "$2" || die "owner $2"
  engine "$A" "$1" "$B" | k create --dry-run=client -o json -f - | jq --argjson o "$(k -n "$A" get configmap "$2" -o json | jq -c '[{apiVersion, kind, name: .metadata.name, uid: .metadata.uid, blockOwnerDeletion: true}]')" \
    '.metadata.ownerReferences = $o' | k create -f - >>"$LOG" 2>&1 || die "$1"
}
modes="foreground background orphan"
for m in $modes; do
  engine "$A" "itself-$m" "$B" | k create -f - >>"$LOG" 2>&1 || die "itself-$m"
  owned "owned-$m" "owner-$m"
done
run k apply -f "$WORK/policy.yaml" || die "policies again"
enforced
# The operator is stopped, because it makes a deployment's children again while the garbage collector deletes them in the foreground, and that alone keeps the deployment in deletion.
k -n "$SYS" logs "$OP" >"$OUT/operator.log" 2>&1
run k -n "$SYS" scale "$OP" --replicas=0 || die "stop the operator"
run k -n "$SYS" wait --for=delete pod -l control-plane=controller-manager --timeout=90s || die "the operator did not stop"
r=pass
for m in $modes; do
  run k -n "$A" delete inferencedeployment "itself-$m" "--cascade=$m" --timeout=60s || r=fail
  run k -n "$A" delete configmap "owner-$m" "--cascade=$m" --timeout=60s || r=fail
done
run k -n "$A" wait --for=delete inferencedeployment/owned-foreground inferencedeployment/owned-background --timeout=60s || r=fail
orphan=$(k -n "$A" get inferencedeployment owned-orphan -o json | jq -c '.metadata.ownerReferences // []')
[ "$orphan" = '[]' ] || r=fail
run k -n "$A" delete inferencedeployment --all --timeout=60s || r=fail
left=$(k -n "$A" get inferencedeployments -o json | jq -c '[.items[].metadata.name]')
[ "$left" = '[]' ] || r=fail
check letgo "$r" "$(jq -cn --argjson o "${orphan:-null}" --argjson l "${left:-null}" '{ownersLeftAfterOrphan: $o, left: $l}')"

jq -s --arg commit "$(cat "$OUT/commit.txt")" --arg cluster "$CLUSTER" \
  '{commit: $commit, cluster: $cluster, checks: ., verdict: (if length == 8 and all(.result == "pass") then "pass" else "fail" end)}' "$OUT/checks.jsonl" >"$OUT/summary.json"
log "verdict $(jq -r .verdict "$OUT/summary.json")"
[ "$(jq -r .verdict "$OUT/summary.json")" = pass ] || exit 1
