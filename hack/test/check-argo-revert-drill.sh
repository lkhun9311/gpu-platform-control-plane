#!/usr/bin/env bash
# Checks hack/argo-revert-drill.sh with no cluster, no image and no network:
#   1. `judge` passes a complete run and fails each broken assertion, naming it, so a run that missed one cannot read as PASS;
#   2. every refusal stops before anything is built, created or written, with kind, docker, kubectl, helm, kustomize
#      and curl stubbed;
#   3. a setup failure after the cluster exists removes this run's node, registry and git server containers, and nothing
#      else, whether the git server cannot be reached from the node or does not serve the repository;
#   4. a step whose Application holds an error condition, or that does not converge in time, stops the drill with the
#      Application's own message, and the teardown still runs.
# The drill runs in a committed copy of the files it reads, so its dirty-tree refusal is under this check's control.
set -euo pipefail
REPO=$(cd "$(dirname "$0")/../.." && pwd)
TMP=$(mktemp -d)
LISTENER=""
cleanup() {
  if [ -n "$LISTENER" ]; then kill "$LISTENER" 2>/dev/null || true; fi
  rm -rf "$TMP"
}
trap cleanup EXIT
fail=0
ok() { echo "ok: $*"; }
bad() { echo "FAIL: $*"; fail=1; }
DRILL=$REPO/hack/argo-revert-drill.sh

# --- 1. judge ------------------------------------------------------------------------------------------------------
# fixture DIR [step.column=value | images.X=value | history=a,b,...]...: a passing run, with each override applied.
fixture() {
  python3 - "$@" <<'PY'
import os
import sys

d, overrides = sys.argv[1], sys.argv[2:]
os.makedirs(d, exist_ok=True)
x, y = "sha256:" + "a" * 64, "sha256:" + "b" * 64
ca, cb, cr = "1" * 40, "2" * 40, "3" * 40
cols = ("step clock_from commit parent pinned_in_git expected_digest app_revision app_sync app_health op_phase "
        "op_revision gateway_pods pod running_digest seen_s synced_s converged_s smoke_readyz smoke_chat "
        "smoke_challenge smoke_attempts app_condition").split()
steps = []
for step, c, parent, dg in (("A", ca, "0" * 40, x), ("B", cb, ca, y), ("revert", cr, cb, x)):
    steps.append(dict(zip(cols, [step, "push", c, parent, dg, dg, c, "Synced", "Healthy", "Succeeded", c, "1",
                                 "gateway-1", dg, "1.0", "2.0", "30.5", "200", "401", "yes", "1", "-"])))
images = {"X": x, "Y": y}
history = [ca, cb, cb, cr]
for o in overrides:
    key, _, val = o.partition("=")
    if key == "history":
        history = [v for v in val.split(",") if v]
    elif key.startswith("images."):
        images[key[7:]] = val
    elif key == "drop":
        steps = [s for s in steps if s["step"] != val]
    else:
        step, _, col = key.partition(".")
        for s in steps:
            if s["step"] == step:
                s[col] = val
with open(os.path.join(d, "images.tsv"), "w") as f:
    f.write("image\tdigest\treference\tsource\n")
    for k, v in images.items():
        f.write(f"{k}\t{v}\tref\tsrc\n")
with open(os.path.join(d, "steps.tsv"), "w") as f:
    f.write("\t".join(cols) + "\n")
    for s in steps:
        f.write("\t".join(s[c] for c in cols) + "\n")
with open(os.path.join(d, "history.tsv"), "w") as f:
    f.write("id\trevision\tdeployed_at\n")
    for i, r in enumerate(history):
        f.write(f"{i}\t{r}\t2026-01-01T00:00:00Z\n")
PY
}

n=0
# judge_case NAME WANT_RC WANT_TEXT [overrides...]
judge_case() {
  local name=$1 want_rc=$2 want=$3 d out rc
  shift 3
  n=$((n + 1))
  d=$TMP/judge-$n
  fixture "$d" "$@"
  rc=0
  out=$(bash "$DRILL" judge "$d" 2>&1) || rc=$?
  if [ "$rc" = "$want_rc" ] && grep -qF -- "$want" <<<"$out"; then
    ok "judge: $name"
  else
    bad "judge: $name: rc $rc, want $want_rc and '$want': $(tr '\n' ';' <<<"$out")"
  fi
}

judge_case "a complete run passes" 0 "verdict: PASS"
judge_case "a final digest that is Y fails" 1 "the final running digest" revert.running_digest="sha256:$(printf 'b%.0s' {1..64})"
judge_case "X equal to Y fails" 1 "are not two different sha256 digests" images.Y="sha256:$(printf 'a%.0s' {1..64})"
judge_case "a smoke request not answered fails" 1 "B: smoke /readyz answered '503'" B.smoke_readyz=503
judge_case "a missing Bearer challenge fails" 1 "A: smoke chat answered '401' with challenge 'no'" A.smoke_challenge=no
judge_case "an Application on the wrong revision fails" 1 "revert: Application revision" revert.app_revision="$(printf '2%.0s' {1..40})"
judge_case "an unhealthy Application fails" 1 "A: health 'Degraded'" A.app_health=Degraded
judge_case "a revert that does not pin X fails" 1 "revert: pinned in git" revert.pinned_in_git="sha256:$(printf 'b%.0s' {1..64})"
judge_case "two gateway Pods fail" 1 "B: 2 gateway Pods" B.gateway_pods=2
judge_case "a step that timed out fails" 1 "revert: did not converge" revert.converged_s=timeout
judge_case "a failed step names the Application's condition" 1 "Application condition 'ComparisonError: dial tcp'" \
  revert.converged_s=error "revert.app_condition=ComparisonError: dial tcp"
judge_case "a revert not on top of B fails" 1 "history is not linear" revert.parent="$(printf '1%.0s' {1..40})"
judge_case "a missing step fails" 1 "the steps are ['A', 'B']" drop=revert
judge_case "a history without the revert fails" 1 "sync history is" history="$(printf '1%.0s' {1..40}),$(printf '2%.0s' {1..40})"
rc=0
out=$(bash "$DRILL" judge "$TMP/no-such-run" 2>&1) || rc=$?
if [ "$rc" = 2 ]; then ok "judge: a missing directory is a usage error"; else bad "judge: missing directory: rc $rc: $out"; fi
mkdir -p "$TMP/empty-run"
rc=0
out=$(bash "$DRILL" judge "$TMP/empty-run" 2>&1) || rc=$?
if [ "$rc" = 1 ] && grep -qF "cannot be judged" <<<"$out"; then ok "judge: a run with no files fails"
else bad "judge: empty run: rc $rc: $out"; fi

# --- 2 and 3. the run, against stubs --------------------------------------------------------------------------------
R=$TMP/repo
mkdir -p "$R"
(cd "$REPO" && cp --parents -r hack/argo-revert-drill.sh hack/lib/kind-owned.sh infra/aws/argo-bootstrap/variables.tf \
  config/gateway config/argocd/gateway.yaml Dockerfile.gateway "$R")
git -C "$R" init -q
git -C "$R" -c user.name=t -c user.email=t@t add -A
git -C "$R" -c user.name=t -c user.email=t@t -c core.hooksPath=/dev/null commit -qm copy

STUBS=$TMP/stubs
mkdir -p "$STUBS"
# kind lists the clusters whose node files are in $NODES, and create adds a node unless the name is taken.
cat >"$STUBS/kind" <<'EOF'
#!/usr/bin/env bash
echo "kind $*" >>"$CALLS"
name=; prev=; for a in "$@"; do [ "$prev" = --name ] && name=$a; prev=$a; done
case "$1 $2" in
  "get clusters") if [ -z "$(ls -A "$NODES")" ]; then echo "No kind clusters found." >&2; else cat "$NODES"/* | sort -u; fi ;;
  "create cluster") grep -qx -- "$name" "$NODES"/* 2>/dev/null && exit 1; echo "$name" >"$NODES/id-$name-1" ;;
esac
exit 0
EOF
# docker answers for kind's nodes in $NODES and for containers it ran in $REGS; everything else succeeds silently.
cat >"$STUBS/docker" <<'EOF'
#!/usr/bin/env bash
echo "docker $*" >>"$CALLS"
case "$1" in
  ps)
    for a in "$@"; do
      case $a in
        label=io.x-k8s.kind.cluster=*) w=${a#label=io.x-k8s.kind.cluster=}
          for f in "$NODES"/*; do [ -f "$f" ] && [ "$(cat "$f")" = "$w" ] && basename "$f"; done ;;
        label=*) for f in "$REGS"/*; do [ -f "$f" ] && grep -qxF "label=${a#label=}" "$f" && sed -n 's/^id=//p' "$f"; done ;;
        name=*) w=${a#name=^/}; w=${w%\$}; [ -f "$REGS/$w" ] && sed -n 's/^id=//p' "$REGS/$w" ;;
      esac
    done ;;
  run)
    name=; label=; prev=
    for a in "$@"; do [ "$prev" = --name ] && name=$a; [ "$prev" = --label ] && label=$a; prev=$a; done
    # A run with no name is the one-off ls-remote container, which LSREMOTE_RC=1 makes fail as a server that does not serve.
    [ -z "$name" ] && exit "${LSREMOTE_RC:-0}"
    printf 'id=reg-%s\nlabel=%s\n' "$name" "$label" >"$REGS/$name"
    echo "reg-$name" ;;
  inspect) echo 172.18.0.9 ;;
  exec) case " $* " in *"/dev/tcp/"*) [ "${NODE_TCP_FAIL:-0}" = 1 ] && exit 1 ;; esac ;;
  rm)
    id=${!#}
    f=$(grep -lx "id=$id" "$REGS"/* 2>/dev/null | head -1)
    if [ -n "$f" ]; then rm -f "$f"; elif [ -f "$NODES/$id" ]; then rm -f "$NODES/$id"; else exit 1; fi ;;
  network) echo "172.18.0.1 " ;;
esac
exit 0
EOF
# kubectl answers every Application read with $APP_JSON and lists no gateway Pod, so step A can never converge.
cat >"$STUBS/kubectl" <<'EOF'
#!/usr/bin/env bash
echo "kubectl $*" >>"$CALLS"
case " $* " in
  *" get application "*) cat "$APP_JSON" ;;
  *" get pods "*) echo '{"items":[]}' ;;
  *" get statefulset "*) echo statefulset.apps/argo-cd-application-controller ;;
esac
exit 0
EOF
# The registry answers each tag's manifest with a digest, a's for X and b's for Y.
cat >"$STUBS/curl" <<'EOF'
#!/usr/bin/env bash
echo "curl $*" >>"$CALLS"
case " $* " in
  *"/manifests/x-"*) printf 'Docker-Content-Digest: sha256:%s\r\n' "$(printf 'a%.0s' {1..64})" ;;
  *"/manifests/y-"*) printf 'Docker-Content-Digest: sha256:%s\r\n' "$(printf 'b%.0s' {1..64})" ;;
esac
exit 0
EOF
# kustomize edit writes the image it was given into the kustomization, so each pin commit changes the file.
cat >"$STUBS/kustomize" <<'EOF'
#!/usr/bin/env bash
echo "kustomize $*" >>"$CALLS"
[ "$1 $2 $3" = "edit set image" ] && echo "# $4" >>kustomization.yaml
exit 0
EOF
printf '%s\n' '#!/usr/bin/env bash' 'echo "helm $*" >>"$CALLS"' 'exit 0' >"$STUBS/helm"
chmod +x "$STUBS"/*
NOHELM=$TMP/stubs-nohelm
mkdir -p "$NOHELM"
cp "$STUBS"/* "$NOHELM/"
rm "$NOHELM/helm"
# Only the system directories follow the stubs, so a real kind, kubectl or helm installed elsewhere is never reached.
BASEPATH=/usr/bin:/bin:/usr/sbin:/sbin

free_port() { python3 -c 'import socket; s = socket.socket(); s.bind(("127.0.0.1", 0)); print(s.getsockname()[1])'; }
REG_PORT=$(free_port)
APP_JSON=$TMP/application.json

# reset leaves someone else's two-node platform cluster and nothing of this run's.
reset() {
  CALLS=$TMP/calls NODES=$TMP/nodes REGS=$TMP/regs RTMP=$TMP/rtmp
  rm -rf "$NODES" "$REGS" "$RTMP" "$TMP/out"
  mkdir -p "$NODES" "$REGS" "$RTMP"
  : >"$CALLS"
  echo '{}' >"$APP_JSON"
  echo platform >"$NODES/theirs-1"
  echo platform >"$NODES/theirs-2"
}
# drill PATHDIR [VAR=value]* [-- ARG*]: runs the copy's drill with the stubs, and sets rc and out.
drill() {
  local pathdir=$1 envs=() args=()
  shift
  while [ $# -gt 0 ]; do
    if [ "$1" = -- ]; then shift; args=("$@"); break; fi
    envs+=("$1")
    shift
  done
  rc=0
  out=$(cd "$R" && env PATH="$pathdir:$BASEPATH" CALLS="$CALLS" NODES="$NODES" REGS="$REGS" TMPDIR="$RTMP" APP_JSON="$APP_JSON" \
    HOME="$TMP/home" KUBECONFIG="$TMP/kubeconfig" CLUSTER=drilltest OUT="$TMP/out" MIN_AVAIL_GIB=0 \
    REG_PORT="$REG_PORT" "${envs[@]}" timeout -k 5 60 bash hack/argo-revert-drill.sh "${args[@]}" 2>&1) || rc=$?
}
platform_nodes() { grep -lx platform "$NODES"/* 2>/dev/null | wc -l; }
# refused NAME WANT_TEXT: the run exited 2 with WANT_TEXT, before building, creating, removing or writing anything.
refused() {
  local name=$1 want=$2 acted
  acted=$(grep -E '^(kind create|kind delete|docker (build|run|rm|update|exec|push))' "$CALLS" || true)
  if [ "$rc" = 2 ] && grep -qF -- "$want" <<<"$out" && [ -z "$acted" ] && [ ! -e "$TMP/out" ] \
    && [ "$(platform_nodes)" = 2 ] && [ -z "$(ls -A "$RTMP")" ]; then
    ok "refused: $name"
  else
    bad "refused: $name: rc $rc, acted [$(tr '\n' ';' <<<"$acted")], out dir $([ -e "$TMP/out" ] && echo made || echo absent): $(tail -3 <<<"$out" | tr '\n' ';')"
  fi
}

reset; drill "$STUBS" -- extra
refused "an unknown argument" "usage:"

if PATH="$NOHELM:$BASEPATH" command -v helm >/dev/null; then
  bad "refused: a missing tool: helm is installed under $BASEPATH, so this case cannot remove it"
else
  reset; drill "$NOHELM"
  refused "a missing tool" "missing tool helm"
fi

reset; echo drilltest >"$NODES/theirs-3"; drill "$STUBS"
refused "a cluster name that is taken" "a kind cluster named drilltest already exists"
rm -f "$NODES/theirs-3"

reset; printf 'id=someone\nlabel=x\n' >"$REGS/drilltest-registry"; drill "$STUBS"
refused "a registry container name that is taken" "a container named drilltest-registry already exists"
[ -f "$REGS/drilltest-registry" ] && ok "the existing registry container is kept" || bad "the existing registry container was removed"

reset; printf 'id=someone\nlabel=x\n' >"$REGS/drilltest-git"; drill "$STUBS"
refused "a git server container name that is taken" "a container named drilltest-git already exists"
[ -f "$REGS/drilltest-git" ] && ok "the existing git server container is kept" || bad "the existing git server container was removed"

python3 -c 'import socket, sys, time
s = socket.socket(); s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1); s.bind(("127.0.0.1", int(sys.argv[1]))); s.listen(1)
time.sleep(120)' "$REG_PORT" &
LISTENER=$!
for _ in $(seq 1 50); do ss -ltnH | awk '{ print $4 }' | grep -qE "[:.]$REG_PORT\$" && break; sleep 0.1; done
reset; drill "$STUBS"
refused "a registry port already listening" "port $REG_PORT is already listening"
kill "$LISTENER" 2>/dev/null || true
wait "$LISTENER" 2>/dev/null || true
LISTENER=""

reset; drill "$STUBS" MIN_AVAIL_GIB=100000
refused "too little available memory" "below MIN_AVAIL_GIB=100000"

reset; drill "$STUBS" REFRESH=sometimes
refused "an unknown REFRESH" "REFRESH=sometimes"

reset; drill "$STUBS" STEP_TIMEOUT=10m
refused "a STEP_TIMEOUT that is not seconds" "STEP_TIMEOUT=10m is not a whole number"

# The chart version is moved out of reach and committed, so only the unreadable version is wrong with the copy.
reset
cp "$R/infra/aws/argo-bootstrap/variables.tf" "$TMP/variables.tf"
sed -i 's/default     = "7.7.0"/default     = var.elsewhere/' "$R/infra/aws/argo-bootstrap/variables.tf"
if grep -q 'var.elsewhere' "$R/infra/aws/argo-bootstrap/variables.tf"; then
  git -C "$R" -c user.name=t -c user.email=t@t -c core.hooksPath=/dev/null commit -qam "unreadable chart version"
  drill "$STUBS"
  refused "an unreadable chart version" "could not read argocd_chart_version"
  git -C "$R" -c user.name=t -c user.email=t@t -c core.hooksPath=/dev/null revert --no-edit HEAD >/dev/null
else
  bad "refused: an unreadable chart version: the edit did not apply to variables.tf, so the case would test nothing"
fi

reset; echo "# drift" >>"$R/config/gateway/deployment.yaml"; drill "$STUBS"
refused "an uncommitted change to the gateway manifests" "uncommitted changes under the paths"
git -C "$R" checkout -q -- config/gateway/deployment.yaml

reset; mkdir -p "$TMP/out"; echo earlier >"$TMP/out/log.txt"; drill "$STUBS"
if [ "$rc" = 2 ] && grep -qF "already holds files" <<<"$out" && [ "$(cat "$TMP/out/log.txt")" = earlier ] \
  && ! grep -qE '^(kind create|docker (build|run))' "$CALLS"; then
  ok "refused: a run directory that already holds files, and its files are untouched"
else
  bad "refused: a non-empty run directory: rc $rc: $(tail -3 <<<"$out" | tr '\n' ';')"
fi

# torn_down NAME: the run made its node, registry and git server, and removed exactly those, by ID.
torn_down() {
  local name=$1 removed
  removed=$(grep -cE '^docker rm -f -v (reg-drilltest-registry|reg-drilltest-git|id-drilltest-1)$' "$CALLS" || true)
  if grep -q '^kind create cluster --name drilltest' "$CALLS" && grep -q '^docker run -d .*--name drilltest-git' "$CALLS" \
    && [ "$removed" = 3 ] && ! grep -q '^kind delete' "$CALLS" && [ "$(platform_nodes)" = 2 ] \
    && [ -z "$(ls -A "$REGS")" ] && [ -z "$(ls -A "$RTMP")" ]; then
    ok "$name: the node, registry and git server this run made are removed by ID, and nothing else is"
  else
    bad "$name: $removed of 3 removals, platform nodes $(platform_nodes), containers left [$(ls -A "$REGS" | tr '\n' ' ')], tmp left [$(ls -A "$RTMP" | tr '\n' ' ')]"
  fi
}

# Case 3: the node cannot reach the git server, which is how the daemon on the host failed.
reset; drill "$STUBS" NODE_TCP_FAIL=1
if [ "$rc" = 2 ] && grep -qF "SETUP FAILED at: the node cannot reach the git server at 172.18.0.9:9418" <<<"$out"; then
  ok "an unreachable git server is a setup failure named before Argo CD is installed"
else
  bad "unreachable git server: rc $rc: $(tail -3 <<<"$out" | tr '\n' ';')"
fi
if ! grep -q '^helm .* install ' "$CALLS"; then ok "Argo CD is not installed when the git server cannot be reached"
else bad "helm ran after the git check failed"; fi
torn_down "an unreachable git server"
if grep -q '^verdict: SETUP-FAILED at the node cannot reach' "$TMP/out/verdict.txt" 2>/dev/null && grep -q 'setup failed' "$TMP/out/README.md" 2>/dev/null; then
  ok "a setup failure writes its verdict and a README that says nothing was shown"
else
  bad "a setup failure's verdict or README is missing or wrong"
fi

reset; drill "$STUBS" LSREMOTE_RC=1
if [ "$rc" = 2 ] && grep -qF "SETUP FAILED at: the git server does not serve git://172.18.0.9/drill.git" <<<"$out"; then
  ok "a git server that does not serve the repository is a setup failure"
else
  bad "a git server that does not serve: rc $rc: $(tail -3 <<<"$out" | tr '\n' ';')"
fi
torn_down "a git server that does not serve"

# Case 4: the Application holds the error the host daemon produced, and the step ends after ERROR_GRACE, not STEP_TIMEOUT.
reset
echo '{"status":{"sync":{"status":"Unknown"},"health":{"status":"Healthy"},"conditions":[{"type":"ComparisonError","message":"failed to generate manifest: dial tcp 172.18.0.1:9419: connect: connection timed out"}]}}' >"$APP_JSON"
start=$SECONDS
drill "$STUBS" ERROR_GRACE=2 STEP_TIMEOUT=50
took=$((SECONDS - start))
if [ "$rc" = 1 ] && grep -qF "A FAILED: the Application held an error condition for 2s: ComparisonError: failed to generate manifest: dial tcp" <<<"$out" \
  && grep -qF "stopped after 0 of 3 steps" <<<"$out" && [ "$took" -lt 30 ] \
  && awk -F'\t' 'NR == 2 && $1 == "A" && $17 == "error" && $22 ~ /^ComparisonError: / { found = 1 } END { exit !found }' "$TMP/out/steps.tsv"; then
  ok "an Application error condition fails step A within ERROR_GRACE, with its message in the output and in steps.tsv"
else
  bad "error condition: rc $rc after ${took}s: $(grep -E 'FAILED|stopped' <<<"$out" | tr '\n' ';')"
fi
if grep -q '^verdict: FAIL' "$TMP/out/verdict.txt" 2>/dev/null; then ok "the failed step's run is judged FAIL"
else bad "the failed step's run was not judged FAIL"; fi
torn_down "a step that failed on an error condition"

# A step with no error that never converges stops at STEP_TIMEOUT and still says what the Application reported.
reset
echo '{"status":{"sync":{"status":"OutOfSync"},"health":{"status":"Progressing"}}}' >"$APP_JSON"
drill "$STUBS" ERROR_GRACE=60 STEP_TIMEOUT=3
if [ "$rc" = 1 ] && grep -qF "A FAILED: no convergence within 3s; sync OutOfSync, health Progressing, condition: -" <<<"$out"; then
  ok "a step that does not converge fails at STEP_TIMEOUT and names the Application's state"
else
  bad "timeout: rc $rc: $(grep -E 'FAILED|stopped' <<<"$out" | tr '\n' ';')"
fi
torn_down "a step that timed out"
if ! grep -rqs 'client-key-data\|client-certificate-data' "$TMP/out"; then ok "the run directory holds no kubeconfig credentials"
else bad "the run directory holds kubeconfig credentials"; fi

if [ "$fail" != 0 ]; then echo "check-argo-revert-drill: FAILED"; exit 1; fi
echo "check-argo-revert-drill: all cases passed"
