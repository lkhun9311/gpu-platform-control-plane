#!/usr/bin/env bash
# Checks what Git would install as the metered platform, without a cluster, and that each rule of the check can fail.
#
#   bash hack/test/check-platform-metered.sh
#   KUSTOMIZE=/path/to/kustomize bash hack/test/check-platform-metered.sh
#
# It renders config/platform-metered, its kind form and both Argo CD roots, and hands them to
# hack/platform-metered/render.py, which names the rules: no secret value, the Secrets an install has to make, a sync
# wave on every object, a store before what names it, pinned images, and two roots that differ in the gateway and the HoldCap engines only.
# Then every rule is broken once in a copy of the tree, and the check must refuse the copy for that rule.
# A rule that stopped refusing its own breakage is a failure here, because it would pass a real one too.
set -uo pipefail
cd "$(dirname "$0")/../.." || exit 1
REPO=$PWD
fails=0
ok() { echo "ok: $*"; }
bad() { echo "FAIL: $*"; fails=$((fails + 1)); }

if [ -n "${KUSTOMIZE:-}" ]; then render=("$KUSTOMIZE" build)
elif [ -x "$REPO/bin/kustomize" ]; then render=("$REPO/bin/kustomize" build)
elif command -v kubectl >/dev/null; then render=(kubectl kustomize)
else echo "FAIL: no kustomize and no kubectl, so nothing was rendered and nothing was checked"; exit 1
fi
W=$(mktemp -d) || { echo "FAIL: no scratch directory"; exit 1; }
[ -n "$W" ] || { echo "FAIL: no scratch directory"; exit 1; }
trap 'rm -rf "$W"' EXIT

# judge ROOT OUT: renders the four directories under ROOT and runs every rule on them.
# It prints each rule's lines and returns 1 when any refused, and 2 when a directory did not render.
judge() {
  local root=$1 out=$2 d rc=0
  mkdir -p "$out" || return 2
  for d in platform-metered platform-metered-kind argocd argocd-metered; do
    "${render[@]}" "$root/config/$d" >"$out/$d.yaml" 2>"$out/$d.err" ||
      { echo "RENDER $d: $(tail -3 "$out/$d.err" | tr '\n' ' ')"; return 2; }
  done
  python3 -I -B "$root/hack/platform-metered/render.py" check "$out/platform-metered.yaml" || rc=1
  python3 -I -B "$root/hack/platform-metered/render.py" check "$out/platform-metered-kind.yaml" --kind || rc=1
  python3 -I -B "$root/hack/platform-metered/render.py" same "$out/platform-metered.yaml" "$out/platform-metered-kind.yaml" || rc=1
  python3 -I -B "$root/hack/platform-metered/render.py" roots "$out/argocd.yaml" "$out/argocd-metered.yaml" || rc=1
  return "$rc"
}

# --- the tree as it is.
out=$(judge "$REPO" "$W/real")
rc=$?
if [ "$rc" = 0 ] && [ "$(grep -c '^ok: ' <<<"$out")" = 4 ]; then
  ok "the overlay, its kind form and both roots keep every rule"
else
  bad "the tree as it is (exit $rc):"
  printf '%s\n' "$out"
fi
# The base on main and dev holds placeholders, and a render that lost them would pass as pinned by any digest.
if [ "$(grep -c 'image: pinned-on-deploy-branch\.invalid/gpu-platform-.*@sha256:0\{64\}$' "$W/real/platform-metered.yaml")" = 3 ]; then
  ok "the gateway, the control API and billing are the three placeholders a deploy pin fills"
else
  bad "the base does not render three placeholder images: $(grep 'image:' "$W/real/platform-metered.yaml" | tr '\n' ';')"
fi
# The default root must still deploy the single gateway from config/gateway and nothing of this change.
if grep -q 'path: config/gateway$' "$W/real/argocd.yaml" && ! grep -q 'metered' "$W/real/argocd.yaml"; then
  ok "config/argocd still deploys config/gateway and names nothing metered"
else
  bad "config/argocd changed: it must deploy config/gateway and name nothing metered"
fi

# The class the claims name has to be the one the root's storage Application deploys.
class=$(sed -n 's/^STORAGE_CLASS = "\(.*\)"$/\1/p' hack/platform-metered/render.py)
if [ -n "$class" ] && grep -qxF "  name: $class" config/storage/storageclass.yaml && grep -q 'path: config/storage$' "$W/real/argocd-metered.yaml"; then
  ok "the metered root deploys the StorageClass $class that the claims name"
else
  bad "the claims name the StorageClass '$class', which config/storage does not declare or the metered root does not deploy"
fi

# --- each rule, broken once in a copy.
# broken NAME RULE: the copy in $W/m must be refused, and a line of the refusal must start with RULE.
broken() {
  local name=$1 rule=$2 got rc
  got=$(judge "$W/m" "$W/out-$name")
  rc=$?
  if [ "$rc" = 1 ] && grep -q "^FAIL $rule: " <<<"$got"; then
    ok "broken once ($name): refused by the rule $rule"
  else
    bad "broken once ($name): expected a refusal by $rule, got exit $rc: $(tr '\n' ';' <<<"$got" | cut -c1-400)"
  fi
}
# fresh: a new copy of the directories the renders read.
fresh() {
  rm -rf "$W/m"
  mkdir -p "$W/m/services/control-api" "$W/m/hack" || return 1
  cp -r "$REPO/config" "$W/m/config" && cp -r "$REPO/services/control-api/deploy" "$W/m/services/control-api/deploy" &&
    cp -r "$REPO/hack/platform-metered" "$W/m/hack/platform-metered"
}
# edit FILE OLD NEW: replaces OLD, which must be there exactly once, so a mutation cannot silently change nothing.
edit() {
  python3 -I -B - "$W/m/$1" "$2" "$3" <<'PY'
import sys
path, old, new = sys.argv[1:]
text = open(path, encoding="utf-8").read()
if text.count(old) != 1:
    sys.exit("mutation: %r is in %s %d times, not once" % (old, path, text.count(old)))
open(path, "w", encoding="utf-8").write(text.replace(old, new))
PY
}
PM=config/platform-metered/kustomization.yaml

fresh && printf '%s\n' 'apiVersion: v1' 'kind: Secret' 'metadata:' '  name: control-api-db' '  namespace: control-api' \
  '  annotations: {argocd.argoproj.io/sync-wave: "-1"}' 'stringData: {password: example}' >"$W/m/config/platform-metered/db.yaml" &&
  edit "$PM" '- redis.yaml' $'- redis.yaml\n- db.yaml' && broken a-secret-in-git secret-object

fresh && edit services/control-api/deploy/kind.yaml $'            - name: POSTGRES_PASSWORD\n              valueFrom:\n                secretKeyRef: {name: control-api-db, key: password}' \
  '            - {name: POSTGRES_PASSWORD, value: example}' && broken a-literal-password secret-value

fresh && edit config/gateway-ha-metered/statefulset-patch.yaml 'secretName: gateway-usage-token' 'secretName: another-token' &&
  broken a-secret-nobody-makes secret-list

fresh && edit "$PM" 'kind: Deployment|Service|PersistentVolumeClaim|NetworkPolicy' 'kind: Deployment|Service|PersistentVolumeClaim' &&
  broken an-object-with-no-wave wave

fresh && edit "$PM" $'    name: postgres|billing-postgres|gateway-redis\n  patch: |-\n    apiVersion: v1\n    kind: any\n    metadata:\n      name: any\n      annotations:\n        argocd.argoproj.io/sync-wave: "-1"' \
  $'    name: postgres|billing-postgres|gateway-redis\n  patch: |-\n    apiVersion: v1\n    kind: any\n    metadata:\n      name: any\n      annotations:\n        argocd.argoproj.io/sync-wave: "0"' &&
  broken the-databases-beside-their-readers order

fresh && edit "$PM" $'- name: postgres\n  digest: sha256:f2f98726820d0342055351c6e9d36e705f5bfffb3dd53ff556325114b08afb6d' $'- name: postgres\n  newTag: 16-alpine' &&
  broken a-database-by-tag image

fresh && edit config/platform-metered-kind/kustomization.yaml $'  newName: gateway\n  newTag: platform-metered' $'  newName: gateway\n  newTag: latest' &&
  broken the-kind-gateway-as-latest image

fresh && printf '%s\n' 'apiVersion: apps/v1' 'kind: Deployment' 'metadata:' '  name: gateway-single' '  namespace: gpu-platform-control-plane-system' \
  '  annotations: {argocd.argoproj.io/sync-wave: "1"}' 'spec:' \
  '  selector: {matchLabels: {app.kubernetes.io/name: gpu-platform-control-plane, app.kubernetes.io/component: gateway}}' \
  '  template:' '    metadata: {labels: {app.kubernetes.io/name: gpu-platform-control-plane, app.kubernetes.io/component: gateway}}' \
  '    spec: {containers: [{name: gateway, image: "registry.invalid/gateway@sha256:'"$(printf 'a%.0s' {1..64})"'"}]}' \
  >"$W/m/config/platform-metered/single.yaml" && edit "$PM" '- redis.yaml' $'- redis.yaml\n- single.yaml' && broken a-gateway-with-no-ledger unmetered

fresh && printf '%s\n' 'patches:' '- target: {kind: StatefulSet, name: gateway}' '  patch: |-' '    - op: replace' '      path: /spec/replicas' '      value: 1' \
  >>"$W/m/config/platform-metered-kind/kustomization.yaml" && broken a-kind-form-that-differs same

fresh && edit config/argocd-metered/kustomization.yaml $'- patch: |-\n    $patch: delete\n    apiVersion: argoproj.io/v1alpha1\n    kind: Application\n    metadata:\n      name: gpu-platform-gateway\n      namespace: argocd\n' '' &&
  broken both-gateways-under-one-root roots

fresh && edit "$PM" $'      path: /spec/volumeClaimTemplates/0/spec/storageClassName\n      value: queuelab-gp3' $'      path: /spec/volumeClaimTemplates/0/spec/storageClassName\n      value: gp2' &&
  broken a-ledger-on-a-class-nobody-declares storage

fresh && edit config/argocd/gateway.yaml 'path: config/gateway' 'path: config/platform-metered' && broken the-default-root-changed roots

fresh && edit config/argocd-metered/platform.yaml 'path: config/platform-metered' 'path: config/gateway-ha-metered' && broken the-platform-without-its-stores roots

# A directory that does not render must stop the check as an error and never as a pass.
fresh && echo 'resources: [missing.yaml]' >"$W/m/config/platform-metered/kustomization.yaml"
got=$(judge "$W/m" "$W/out-unrendered")
rc=$?
if [ "$rc" = 2 ] && grep -q '^RENDER platform-metered' <<<"$got"; then
  ok "an overlay that does not render is an error, not a pass"
else
  bad "an overlay that does not render gave exit $rc: ${got:0:300}"
fi

if [ "$fails" != 0 ]; then echo "check-platform-metered: FAILED ($fails)"; exit 1; fi
echo "check-platform-metered: every rule holds and every rule can fail"
