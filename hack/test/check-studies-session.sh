#!/usr/bin/env bash
# shellcheck disable=SC2016 # the stub bodies are written literally; they expand when the stubs run
#
# Runs STUDY=kindstudies against stubs: its refusals come before anything is created, and whatever fails after that, the
# evidence written so far is kept and every volume of its claims is gone at the end.
#
# Run this test with bash hack/test/check-studies-session.sh.
set -uo pipefail
cd "$(dirname "$0")/../.." || exit 1

fails=0
ok() { echo "ok: $*"; }
bad() { echo "FAIL: $*"; fails=$((fails + 1)); }
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

# --- 1. what refuses before anything is built ------------------------------------------------------------------------
mkdir -p "$work/bin" "$work/repo/hack" "$work/ex"
cat >"$work/bin/stub" <<'EOF2'
#!/usr/bin/env bash
tool=$(basename "$0")
printf '%s %s\n' "$tool" "$*" >>"${STUB_CALLS:?the stub needs a call log}"
case "$tool $*" in
  "kubectl version"* | "helm version"* | "terraform version"* | "aws --version"*) echo stub ;;
  "aws configure export-credentials"*)
    printf '{"Version":"1","AccessKeyId":"ASIASTUB","SecretAccessKey":"stub-secret","SessionToken":"stub-token","Expiration":"%s"}\n' \
      "$(date -u -d "+${STUB_CRED_MINUTES:-1000} minutes" +%Y-%m-%dT%H:%M:%SZ)" ;;
  "aws sts get-caller-identity"*) echo 111122223333 ;;
  # The ECR mirror holds every image a session asks for (hack/test/check-node-mirror.sh has the mirror that does not).
  "aws ecr batch-get-image"*) echo '{"layers": []}' ;;
  "aws ecr describe-repositories"*) echo "${STUB_REPOS:-gpu-platform-e2e/controller gpu-platform-e2e/gateway gpu-platform-e2e/benchharness gpu-platform-e2e/control-api}" ;;
  "gh api repos/"*"/destroy.yml --jq .state"*) echo disabled_manually ;;
  "gh api --paginate "*) echo 0 ;;
  "docker login"*) cat >/dev/null ;;
  "aws ecr get-login-password"*) echo stub ;;
  # A kustomization that lists files gives those alone, as the real one does.
  "kubectl kustomize "*) if [[ -f "$2/kustomization.yaml" ]]; then cd "$2" && sed -n 's/^- //p' kustomization.yaml | while read -r f; do echo ---; cat "$f"; done; else cat "$2"/*.yaml; fi ;;
  "aws ec2 describe-spot-price-history"*"--instance-types t3.large"*) [[ "${STUB_SPOT:-}" != none ]] || exit 1
    echo "[[\"z1\",\"0.0163\"],[\"z2\",\"${STUB_SPOT:-0.0400}\"]]" ;;
  *) echo "stub $tool refuses $*" >&2; exit 1 ;;
esac
EOF2
chmod +x "$work/bin/stub"
for tool in aws terraform kubectl helm gh java docker; do ln -s stub "$work/bin/$tool"; done
cp hack/eks-gitops-session.sh "$work/repo/hack/"
mkdir -p "$work/repo/infra/aws/bootstrap" && cp infra/aws/bootstrap/variables.tf "$work/repo/infra/aws/bootstrap/"
cp -R hack/lib hack/meter-replicas "$work/repo/hack/"
find "$work/repo" -name __pycache__ -prune -exec rm -rf {} +
gt() { git -c user.name=t -c user.email=t@example.invalid -c init.defaultBranch=main "$@"; }
if ! { gt -C "$work/repo" init -q && gt -C "$work/repo" add -A && gt -C "$work/repo" commit -qm init; }; then
  echo "FAIL: could not make the session's repository"
  exit 1
fi

# What the session's Argo CD would deploy: a remote whose main branch declares the root and one Application that leaves
# what it deployed from the deploy branch.
# The clone follows main alone, as a single-branch clone does, so the deploy branch is read only if the gate fetches it by name.
mkdir -p "$work/remote/config/argocd" "$work/remote/config/crd"
cat >"$work/remote/config/argocd/applications.yaml" <<'EOF2'
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: gpu-platform-root
  namespace: argocd
  finalizers: [resources-finalizer.argocd.argoproj.io]
spec:
  source: {repoURL: "https://example.invalid/gpu-platform-control-plane.git", targetRevision: main, path: config/argocd}
  destination: {namespace: argocd}
  syncPolicy: {automated: {}}
---
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: gpu-platform-crds
  namespace: argocd
spec:
  source: {repoURL: "https://example.invalid/gpu-platform-control-plane.git", targetRevision: deploy, path: config/crd}
  destination: {namespace: gpu-platform-control-plane-system}
  syncPolicy: {automated: {}, syncOptions: [ServerSideApply=true]}
EOF2
echo "kind: CustomResourceDefinition" >"$work/remote/config/crd/definition.yaml"
if ! { gt -C "$work/remote" init -q && gt -C "$work/remote" add -A && gt -C "$work/remote" commit -qm init && gt -C "$work/remote" branch deploy &&
  gt -C "$work/repo" remote add origin https://example.invalid/gpu-platform-control-plane.git &&
  gt -C "$work/repo" config "url.$work/remote.insteadOf" https://example.invalid/gpu-platform-control-plane.git &&
  gt -C "$work/repo" config remote.origin.fetch "+refs/heads/main:refs/remotes/origin/main"; }; then
  echo "FAIL: could not make the remote that Argo CD deploys from"
  exit 1
fi
# own_root [FILE]: the session's repository holds the root that the remote's main declares, which the runbook applies
# first, and the file of the one other Application, which the runbook then waits for.
own_root() {
  mkdir -p "$work/repo/config/argocd"
  awk '/^---$/ { exit } { print }' "$work/remote/config/argocd/${1:-applications.yaml}" >"$work/repo/config/argocd/root.yaml"
  printf 'metadata:\n  name: gpu-platform-crds\n' >"$work/repo/config/argocd/crds.yaml"
  gt -C "$work/repo" add -A && gt -C "$work/repo" commit -q --allow-empty -m "the root"
}
own_root

# The least time is read from the library, so the two cannot come apart, and the figure the owner approves is pinned below.
# shellcheck source=hack/lib/studies-session.sh
. hack/lib/studies-session.sh
KILL_DESTROY_MINUTES=$(sed -n 's/^KILL_DESTROY_MINUTES=//p' hack/lib/session-teardown.sh)
studies_settings || { echo "FAIL: studies_settings"; exit 1; }
least=$STUDIES_MIN_TTL

# rehearsal RESULT [SOURCE]: the session's repository holds one committed record of a rehearsal, sealed as
# hack/meter-replicas/rehearse-eks-path.sh seals it, and nothing else under that directory.
# The stub renders a directory as the session's own calls will see it, so the record and the gate agree on the digest.
rehearsal() {
  local id seed dir="$work/repo/$STUDIES_REHEARSALS/t"
  id=${2:-$(cd "$work/repo" && studies_source_id)} || { echo "FAIL: studies_source_id: $id"; exit 1; }
  seed=$(cd "$work/repo" && PATH="$work/bin:$PATH" STUB_CALLS=/dev/null studies_seed_id fetch) || { echo "FAIL: studies_seed_id: $seed"; exit 1; }
  rm -rf "$work/repo/results"
  mkdir -p "$dir"
  printf 'source=%s\nseed=%s\nresult=%s\n' "$id" "$seed" "$1" >"$dir/rehearsal.txt"
  # Its cells are packed as the rehearsal packs them, so the record that the gate reads here has the committed form.
  mkdir -p "$dir/studies/1145/run/cells/steady" && echo row >"$dir/studies/1145/run/cells/steady/ledger.jsonl" && echo PASS >"$dir/studies/1145/run/verdict.txt" && echo '{"verdict": "PASS"}' >"$dir/studies/1145/run/verdict.json"
  studies_pack_cells "$dir" || { echo "FAIL: studies_pack_cells"; exit 1; }
  (cd "$dir" && find . -type f ! -path ./SHA256SUMS -print0 | sort -z | xargs -0 sha256sum >SHA256SUMS)
  gt -C "$work/repo" add -A && gt -C "$work/repo" commit -qm rehearsal
}
rehearsal PASS

# session NAME WANT [VAR=VALUE...]: the session refuses with WANT, creates nothing and arms nothing.
session() {
  local name=$1 want=$2 out rc calls watchdog
  shift 2
  calls="$work/calls"
  : >"$calls"
  rm -rf "$work/ex/run"
  out="$(env -i HOME="$work/blank" PATH="$work/bin:/usr/bin:/bin" STUB_CALLS="$calls" LAB_ACCOUNT=111122223333 STATE_BUCKET=stub-state STATE_KMS=stub-key \
    GPUAAS_LAB_ENV=/nonexistent SESSION_CONFIRM=yes AWS_PROFILE=stub EGRESS_CIDR=stub STUDY=kindstudies STUDIES_CONFIRM=2xt3.large-spot TTL_MINUTES="$least" EXDIR="$work/ex/run" "$@" \
    timeout 60 bash "$work/repo/hack/eks-gitops-session.sh" 2>&1)"
  rc=$?
  watchdog="$(cat "$work/ex/run/ttl.pid" 2>/dev/null || true)"
  if [[ "$watchdog" =~ ^[0-9]+$ ]]; then kill -- "-$watchdog" 2>/dev/null || kill "$watchdog" 2>/dev/null || true; fi
  if [[ -n "$watchdog" ]]; then
    bad "$name: armed a watchdog before refusing"
  elif ((rc == 0)); then
    bad "$name: exited successfully"
  elif [[ "$out" != *"$want"* ]]; then
    bad "$name: did not say '$want': $(grep -m1 FATAL <<<"$out")"
  elif grep -Eq '^terraform .*\b(init|apply|destroy)\b|^docker (build|push)|^aws ssm put-parameter\b|^aws ec2 delete|^kubectl .*\b(apply|create|delete)\b' "$calls"; then
    bad "$name: reached a call that changes something: $(grep -E 'init|apply|destroy|docker (build|push)|put-parameter|create|delete' "$calls" | head -1)"
  else
    ok "$name"
  fi
}
session "without the session's confirmation" "SESSION_CONFIRM=yes is required" SESSION_CONFIRM=
session "without the study's confirmation" "needs STUDIES_CONFIRM=2xt3.large-ondemand or -spot" STUDIES_CONFIRM=
session "with a yes that names no nodes" "needs STUDIES_CONFIRM=2xt3.large-ondemand or -spot" STUDIES_CONFIRM=yes
session "with a yes that does not say how they are bought" "needs STUDIES_CONFIRM=2xt3.large-ondemand or -spot" STUDIES_CONFIRM=2xt3.large
session "with a Spot price above the On-Demand price in one zone" "over the ceiling" STUB_SPOT=0.1041
session "with a Spot price that cannot be read" "could not read the t3.large Spot price" STUB_SPOT=none
session "with a choice of studies" "reads no STUDIES; 1136 1132 1150 are not built" STUDIES=1136
session "with a short TTL" "needs TTL_MINUTES of at least $least" TTL_MINUTES=$((least - 1))
session "with another checkout for the runbook" "refuses REPO: the runbook would apply the root of $work/remote" REPO="$work/remote"
session "with KEEP_UP" "refuses KEEP_UP=yes" KEEP_UP=yes
session "with a higher cost cap" "is not a lower one" STUDIES_COST_CAP=3.5
session "with a cap the deadlines exceed" "above the cap of" STUDIES_COST_CAP=1
session "with a TTL that costs more than the cap" "above the cap of" TTL_MINUTES=600
session "with a TTL that costs a fraction of a cent more than the cap" "above the cap of" TTL_MINUTES=297 STUDIES_COST_CAP=2.50
session "with a TTL that costs less than a millionth of a dollar more than the cap" "above the cap of" TTL_MINUTES=297 STUDIES_COST_CAP=2.501813
for v in CELLS=kill METER_CELLS=kill METER_LIMITS=x AFTER_SETUP=x; do
  session "with the rehearsal's ${v%%=*}" "refuses ${v%%=*}: it belongs to the kind rehearsal" "$v"
done
session "without one of the image repositories" "ECR repository gpu-platform-e2e/control-api is missing" STUB_REPOS="gpu-platform-e2e/controller gpu-platform-e2e/gateway gpu-platform-e2e/benchharness"
session "with a credential that ends first" "the credential expires in" STUB_CRED_MINUTES=$((least + 10))
echo x >"$work/repo/dirty"
session "with uncommitted changes" "the working tree has uncommitted changes"
rm "$work/repo/dirty"
# A paid run needs a rehearsal that started from what Argo CD leaves and passed for the same source.
# rehearsed NAME: studies_rehearsed refuses in the session's repository as it is now.
rehearsed() {
  local why
  if why=$(cd "$work/repo" && PATH="$work/bin:$PATH" STUB_CALLS=/dev/null studies_rehearsed); then bad "$1: taken as rehearsed: $why"; else ok "$1: not taken as rehearsed"; fi
}
gt -C "$work/repo" rm -rq results && gt -C "$work/repo" commit -qm "no rehearsal"
session "without a rehearsal" "no committed rehearsal passed for this source"
rehearsal FAIL
session "with a rehearsal that failed" "is of this source and did not pass"
rehearsal PASS 0000
rehearsed "a rehearsal of another source"
rehearsal FAIL
sed -i 's/^result=FAIL$/result=PASS/' "$work/repo/$STUDIES_REHEARSALS/t/rehearsal.txt"
gt -C "$work/repo" commit -qam "edited"
rehearsed "a record that was edited after it was sealed"
rehearsal PASS
packed="$work/repo/$STUDIES_REHEARSALS/t/studies/1145/run"
if [[ ! -e "$packed/cells" && "$(xz -dc "$packed/cells.tar.xz" | tar -t | grep -v '/$')" == cells/steady/ledger.jsonl && -f "$packed/verdict.txt" ]]; then
  ok "a record's cells are one archive that holds every file of them, and its verdict stays a plain file"
else
  bad "the cells were not packed into one archive beside the verdict: $(ls "$packed")"
fi
# An archive that is not the sealed one: the cells behind a verdict could be anything.
mkdir -p "$work/other/cells" && echo other >"$work/other/cells/ledger.jsonl" && tar -C "$work/other" -c cells | xz >"$packed/cells.tar.xz"
gt -C "$work/repo" commit -qam "another archive"
rehearsed "a record whose archive of cells was changed after it was sealed"
rehearsal PASS
gt -C "$work/repo" rm -q "$STUDIES_REHEARSALS/t/studies/1145/run/cells.tar.xz" && gt -C "$work/repo" commit -qm "no archive"
rehearsed "a record whose archive of cells is gone"
rehearsal PASS
sed -i '/cells.tar.xz/d' "$work/repo/$STUDIES_REHEARSALS/t/SHA256SUMS" && echo other | xz >"$packed/cells.tar.xz"
gt -C "$work/repo" commit -qam "a shorter seal"
rehearsed "a record whose seal leaves out the archive"
# The seal is made again each time, so only what the record holds can refuse it.
for change in "without its verdicts:rm verdict.txt verdict.json" "without the scorer's table:rm verdict.txt" \
  "without a verdict to read:rm verdict.json" "whose verdict is no result:sed -i s/PASS/NO_RESULT/ verdict.json" "without its cells:rm cells.tar.xz"; do
  rehearsal PASS
  # shellcheck disable=SC2086 # the command's own words
  (cd "$packed" && ${change#*:})
  (cd "$work/repo/$STUDIES_REHEARSALS/t" && find . -type f ! -path ./SHA256SUMS -print0 | sort -z | xargs -0 sha256sum >SHA256SUMS)
  gt -C "$work/repo" add -A && gt -C "$work/repo" commit -qm "${change%%:*}"
  rehearsed "a record sealed ${change%%:*}"
done
rehearsal PASS
: >"$work/repo/$STUDIES_REHEARSALS/t/SHA256SUMS"
gt -C "$work/repo" commit -qam "no seal"
rehearsed "a record whose seal names nothing"
rehearsal PASS
gt -C "$work/repo" rm -rq --cached results && gt -C "$work/repo" commit -qm "not committed"
rehearsed "a record that is not committed"
rehearsal PASS
echo "# a change after the rehearsal" >>"$work/repo/hack/meter-replicas/cells.sh"
gt -C "$work/repo" commit -qam "changed after the rehearsal"
session "with a script changed since the rehearsal" "no committed rehearsal passed for this source"
echo "the record says how" >"$work/repo/$STUDIES_REHEARSALS/README.md"
rehearsal PASS
gt -C "$work/repo" commit -q --allow-empty -m "a later commit that changes no rehearsed path"
if why=$(cd "$work/repo" && PATH="$work/bin:$PATH" STUB_CALLS=/dev/null studies_rehearsed); then ok "a rehearsal still counts after a commit that changes no rehearsed path"; else bad "a later commit undid the rehearsal: $why"; fi
# The images are built from the module files too, so a change of a dependency alone needs a new rehearsal.
echo "module example.invalid/changed" >"$work/repo/go.mod"
gt -C "$work/repo" add -A && gt -C "$work/repo" commit -qm "a dependency changed"
session "with a dependency changed since the rehearsal" "no committed rehearsal passed for this source"
rehearsal PASS
# What Argo CD leaves comes from other branches, which can move after a rehearsal without this commit changing.
echo "kind: CustomResourceDefinition # with a new field" >"$work/remote/config/crd/definition.yaml"
gt -C "$work/remote" checkout -q deploy && gt -C "$work/remote" commit -qam "the deploy branch moved" && gt -C "$work/remote" checkout -q main
session "with other definitions on the deploy branch since the rehearsal" "what Argo CD leaves has changed since"
rehearsal PASS
# How Argo CD applies the same definitions decides what stays and who owns it, so it is part of what was rehearsed.
apps="$work/remote/config/argocd/applications.yaml"
sed -i 's/syncOptions: \[ServerSideApply=true\]/syncOptions: [ServerSideApply=true, RespectIgnoreDifferences=true]/' "$apps"
gt -C "$work/remote" commit -qam "the sync options changed"
session "with other sync options for the same definitions since the rehearsal" "what Argo CD leaves has changed since"
for options in "client-side:CreateNamespace=true" "Force=true:ServerSideApply=true, Force=true"; do
  sed -i "s/syncOptions: \[.*\]/syncOptions: [${options#*:}]/" "$apps"
  gt -C "$work/remote" commit -qam "sync options ${options#*:}"
  session "with the sync options ${options#*:}" "gpu-platform-crds is applied in a way the rehearsal does not reproduce (${options%%:*})"
done
sed -i 's/syncOptions: \[.*\]/syncOptions: [ServerSideApply=true]/' "$apps"
gt -C "$work/remote" commit -qam "the sync options as rehearsed"
# Fields of an Application that change what it renders: nothing on the branch moves, so only the Application says so.
sed -i 's|, path: config/crd}|, path: config/crd, kustomize: {images: [a=b]}}|' "$apps"
gt -C "$work/remote" commit -qam "an image set in the Application"
session "with an image set in the Application" "gpu-platform-crds is applied in a way the rehearsal does not reproduce (source.kustomize)"
sed -i 's|, kustomize: {images: \[a=b\]}}|}|; s|path: config/argocd}|path: config/argocd, directory: {recurse: true}}|' "$apps"
gt -C "$work/remote" commit -qam "a root that reads more"
session "with a root that reads its directory in another way" "gpu-platform-root does not deploy config/argocd of main as it is"
sed -i 's|, directory: {recurse: true}}|}|; s|plane.git", targetRevision: deploy, path: config/crd|plane-chart", targetRevision: deploy, chart: crd|' "$apps"
gt -C "$work/remote" commit -qam "a chart that stays"
session "with a chart whose objects stay" "gpu-platform-crds leaves what it deployed and does not deploy a path of this repository"
sed -i 's|plane-chart", targetRevision: deploy, chart: crd|plane.git", targetRevision: deploy, path: config/crd|' "$apps"
# A file that the kustomization no longer lists is still there and declares nothing.
gt -C "$work/remote" mv config/argocd/applications.yaml config/argocd/root.yaml
sed -n '/^---$/,$p' "$work/remote/config/argocd/root.yaml" | sed 1d >"$work/remote/config/argocd/crds.yaml"
sed -i '/^---$/,$d' "$work/remote/config/argocd/root.yaml"
printf 'resources:\n- root.yaml\n- crds.yaml\n' >"$work/remote/config/argocd/kustomization.yaml"
gt -C "$work/remote" add -A && gt -C "$work/remote" commit -qm "one file each"
rehearsal PASS
sed -i '/crds.yaml/d' "$work/remote/config/argocd/kustomization.yaml"
gt -C "$work/remote" commit -qam "the kustomization drops the definitions"
session "with an Application that the kustomization no longer lists" "the runbook waits for those in the files: gpu-platform-crds"
echo "- crds.yaml" >>"$work/remote/config/argocd/kustomization.yaml"
gt -C "$work/remote" commit -qam "the definitions again"
# What the root deploys besides Applications stays when the session strips the root's finalizer.
printf 'apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: extra\n' >"$work/remote/config/argocd/extra.yaml"
echo "- extra.yaml" >>"$work/remote/config/argocd/kustomization.yaml"
gt -C "$work/remote" add -A && gt -C "$work/remote" commit -qm "an object of the root's own"
session "with an object that the root deploys by itself" "the root deploys ConfigMap extra by itself"
sed -i '/extra.yaml/d' "$work/remote/config/argocd/kustomization.yaml"
gt -C "$work/remote" rm -q config/argocd/extra.yaml && gt -C "$work/remote" commit -qam "no object of its own"
crds="$work/remote/config/argocd/crds.yaml"
sed -i 's|^  namespace: argocd$|&\n  finalizers: [resources-finalizer.argocd.argoproj.io/background]|' "$crds"
gt -C "$work/remote" commit -qam "a deletion in the background"
session "with an Application that deletes in the background" "gpu-platform-crds has the finalizer resources-finalizer.argocd.argoproj.io/background"
sed -i 's|^  finalizers: .*|  annotations: {argocd.argoproj.io/hook: PostSync}|' "$crds"
gt -C "$work/remote" commit -qam "an Application that is a hook"
session "with an Application that is a hook of the root" "gpu-platform-crds has the annotation argocd.argoproj.io/hook"
sed -i '/^  annotations: /d' "$crds"
sed -i 's/automated: {}, syncOptions/automated: {enabled: false}, syncOptions/' "$crds"
gt -C "$work/remote" commit -qam "automation switched off"
session "with an Application whose automation is switched off" "gpu-platform-crds has its automated sync switched off"
sed -i 's/automated: {enabled: false}, syncOptions/automated: {}, syncOptions/' "$crds"
sed -i '/root.yaml/d' "$work/remote/config/argocd/kustomization.yaml"
gt -C "$work/remote" commit -qam "no root"
session "with a main branch that no longer declares the root" "declares 0 Applications named gpu-platform-root"
sed -i 's/^resources:$/&\n- root.yaml/' "$work/remote/config/argocd/kustomization.yaml"
gt -C "$work/remote" commit -qam "the root again"
# One object can overrule how its Application is applied.
gt -C "$work/remote" checkout -q deploy
cp "$work/remote/config/crd/definition.yaml" "$work/definition.yaml"
printf 'metadata:\n  annotations:\n    argocd.argoproj.io/sync-options: ServerSideApply=false\n' >>"$work/remote/config/crd/definition.yaml"
gt -C "$work/remote" commit -qam "an object with its own options" && gt -C "$work/remote" checkout -q main
session "with an object that says itself how it is applied" "gpu-platform-crds deploys objects that say themselves how Argo CD applies them"
gt -C "$work/remote" checkout -q deploy && cp "$work/definition.yaml" "$work/remote/config/crd/definition.yaml"
gt -C "$work/remote" commit -qam "no options of its own" && gt -C "$work/remote" checkout -q main
gt -C "$work/repo" remote set-url origin "$work/no-such-remote"
session "with a remote that cannot be read" "what Argo CD would leave could not be read"
gt -C "$work/repo" remote set-url origin https://example.invalid/gpu-platform-control-plane.git
rehearsal PASS
# A repository with a similar name is another one, and its branch is not the one that was read here.
sed -i 's|/gpu-platform-control-plane.git|/fork/gpu-platform-control-plane.git|' "$work/remote/config/argocd/crds.yaml"
gt -C "$work/remote" commit -qam "definitions from a fork"
session "with definitions from another repository of the same name" "gpu-platform-crds leaves what it deployed and does not deploy a path of this repository"
sed -i 's|https://example.invalid/fork/|ssh://git@example.invalid/|' "$work/remote/config/argocd/crds.yaml"
gt -C "$work/remote" commit -qam "the same repository over ssh"
if why=$(cd "$work/repo" && PATH="$work/bin:$PATH" STUB_CALLS=/dev/null studies_seed_id fetch); then ok "the same repository written as an ssh URL is this one"; else bad "an ssh URL of this repository was refused: $why"; fi
sed -i 's|ssh://git@example.invalid/|https://example.invalid/|' "$work/remote/config/argocd/crds.yaml"
gt -C "$work/remote" commit -qam "over https again"
# The runbook applies this commit's root before Argo CD reads main's.
sed -i 's/automated: {}/automated: {prune: true}/' "$work/repo/config/argocd/root.yaml"
gt -C "$work/repo" commit -qam "another root"
session "with a root of its own that main does not declare" "config/argocd/root.yaml here is not the gpu-platform-root of origin/main"
own_root root.yaml
# Two Applications of one branch: a second fetch could read a later commit than the first.
sed -i 's/targetRevision: deploy/targetRevision: main/' "$work/remote/config/argocd/crds.yaml"
gt -C "$work/remote" commit -qam "the definitions from main"
if why=$(cd "$work/repo" && export PATH="$work/bin:$PATH" STUB_CALLS=/dev/null && : >"$work/fetches" &&
  git() { if [[ "$1" == fetch ]]; then echo "$*" >>"$work/fetches"; fi; command git "$@"; } && studies_seed_id fetch "$work/revs") &&
  [[ "$(wc -l <"$work/fetches")" == 1 && "$(cut -f1 "$work/revs")" == main ]]; then
  ok "a branch that the root and an Application share is read once"
else
  bad "main was read $(wc -l <"$work/fetches") times: $why"
fi
sed -i 's/targetRevision: main/targetRevision: deploy/' "$work/remote/config/argocd/crds.yaml"
gt -C "$work/remote" commit -qam "the definitions from the deploy branch"
rehearsal PASS
# What the cluster holds decides at the handover, wherever the branches are by then.
# live_seed MAIN DEPLOY [CHANGE]: the digest read from live Applications at those commits, after a jq CHANGE to them.
live_seed() {
  local at_main=$1 at_deploy=$2 change=${3:-.}
  kc() {
    cat "$work/remote/config/argocd/root.yaml" <(echo ---) "$work/remote/config/argocd/crds.yaml" | python3 -I -c 'import json, sys, yaml; json.dump({"items": list(yaml.safe_load_all(sys.stdin))}, sys.stdout)' |
      jq -c --arg m "$at_main" --arg d "$at_deploy" "def app(n): .items[] | select(.metadata.name == n); def root: app(\"gpu-platform-root\"); def crds: app(\"gpu-platform-crds\");
        (root.status) = {sync: {status: \"Synced\", revision: \$m}} | (crds.status) = {sync: {status: \"Synced\", revision: \$d}} | $change"
  }
  (cd "$work/repo" && PATH="$work/bin:$PATH" STUB_CALLS=/dev/null studies_seed_id live)
}
# live_refused NAME WANT CHANGE: the live Applications after CHANGE have no digest, and the reason says WANT.
live_refused() {
  local got
  if got=$(live_seed "$main_at" "$deploy_at" "$3"); then bad "$1: taken: $got"; elif [[ "$got" == *"$2"* ]]; then ok "$1: refused"; else bad "$1: did not say '$2': $got"; fi
}
main_at=$(git -C "$work/remote" rev-parse main) deploy_at=$(git -C "$work/remote" rev-parse deploy)
older=$(git -C "$work/remote" rev-parse "deploy^{/the deploy branch moved}~1")
want=$(cd "$work/repo" && PATH="$work/bin:$PATH" STUB_CALLS=/dev/null studies_seed_id fetch)
got=$(live_seed "$main_at" "$deploy_at"); [[ "$got" == "$want" ]] && ok "a cluster at the rehearsed commits has the rehearsed digest" || bad "live digest '$got', want '$want'"
got=$(live_seed "$main_at" "$older"); [[ "$got" != "$want" && "$got" =~ ^[0-9a-f]{64}$ ]] && ok "a cluster that holds an older commit has another digest, though the branch is where it was" || bad "an older live commit gave '$got'"
live_refused "an Application that is not synced" "not one commit each" '(crds.status.sync.status) = "OutOfSync"'
# What the commit renders is not what is there when the live Application is another one than the commit declares.
live_refused "an Application that deploys another path" "gpu-platform-crds differs in source" '(crds.spec.source.path) = "config/other"'
live_refused "an Application that deploys another repository" "gpu-platform-crds differs in source" '(crds.spec.source.repoURL) = "https://example.invalid/fork.git"'
live_refused "an Application that is applied in another way" "gpu-platform-crds differs in syncPolicy" '(crds.spec.syncPolicy.syncOptions) = []'
live_refused "an Application whose automation was switched off" "gpu-platform-crds differs in syncPolicy" '(crds.spec.syncPolicy.automated) = {enabled: false}'
live_refused "an Application that sets images" "gpu-platform-crds differs in source" '(crds.spec.source.kustomize) = {images: ["a=b"]}'
live_refused "an Application that names a renderer with an empty block" "gpu-platform-crds differs in source" '(crds.spec.source.directory) = {}'
live_refused "an Application that says itself how it is deleted" "gpu-platform-crds differs in annotations" '(crds.metadata.annotations) = {"argocd.argoproj.io/sync-options": "Delete=false"}'
live_refused "an Application that takes along what it deployed" "gpu-platform-crds differs in finalizers" '(crds.metadata.finalizers) = ["resources-finalizer.argocd.argoproj.io"]'
live_refused "a root that no longer syncs by itself" "gpu-platform-root differs in syncPolicy" 'del(root.spec.syncPolicy.automated)'
live_refused "an Application that the root no longer declares" "other is not declared" '.items += [crds | .metadata.name = "other"]'
live_refused "an Application that is missing" "gpu-platform-crds is not there" 'del(crds)'
# Argo CD leaves empty fields out when it writes an Application back, and an operator's list can come back in another order.
got=$(live_seed "$main_at" "$deploy_at" '(crds.metadata.annotations) = {"argocd.argoproj.io/tracking-id": "x"} | (crds.spec.ignoreDifferences) = [] | (root.spec.syncPolicy.syncOptions) = [] | (crds.spec.syncPolicy.automated.prune) = false')
[[ "$got" == "$want" ]] && ok "fields that are empty change nothing" || bad "empty fields gave '$got', want '$want'"
# A root whose own declaration does not sync by itself is refused before anything is bought.
for f in "$work/remote/config/argocd/root.yaml" "$work/repo/config/argocd/root.yaml"; do sed -i 's/syncPolicy: {automated: {}}/syncPolicy: {}/' "$f"; done
gt -C "$work/remote" commit -qam "a manual root" && gt -C "$work/repo" commit -qam "a manual root"
session "with a root that does not sync by itself" "gpu-platform-root does not sync by itself"
for f in "$work/remote/config/argocd/root.yaml" "$work/repo/config/argocd/root.yaml"; do sed -i 's/syncPolicy: {}/syncPolicy: {automated: {}}/' "$f"; done
gt -C "$work/remote" commit -qam "an automated root" && gt -C "$work/repo" commit -qam "an automated root"
rehearsal PASS
# The control: with every gate passed the session goes on to its images, whose script this copy does not hold.
session "with everything in order, up to the images" "the images were not built or pushed"
if grep -q '^docker login' "$work/calls" && grep -q 'cpu_node_count=2 -var=node_instance_type=t3.large -var=cpu_capacity_type=SPOT' "$work/ex/run/session.log"; then
  ok "the gates passed, and two t3.large on Spot are planned"
else
  bad "the control did not pass the gates: $(grep FATAL "$work/ex/run/session.log")"
fi

session "On-Demand with everything in order, and no Spot price asked for" "the images were not built or pushed" STUDIES_CONFIRM=2xt3.large-ondemand STUB_SPOT=none
if grep -q -- '-var=cpu_capacity_type=ON_DEMAND' "$work/ex/run/session.log" && ! grep -q spot-price "$work/calls"; then
  ok "and two On-Demand nodes are planned"
else
  bad "the On-Demand control did not plan On-Demand nodes: $(grep FATAL "$work/ex/run/session.log")"
fi

# --- 2. the images come from the commit, before the cluster -----------------------------------------------------------
# prepare [VAR=VALUE...]: studies_prepare in a small repository, with docker and the image script replaced.
prepare() {
  rm -rf "$work/p"
  mkdir -p "$work/p/repo/hack/eks-integration" "$work/p/ex"
  printf 'echo "IMAGES_COMMIT=$(git rev-parse HEAD)" >"$1"; echo "images $(cat mark)" >>"$ORDER"; exit "${IMAGES_RC:-0}"\n' >"$work/p/repo/hack/eks-integration/images.sh"
  echo committed >"$work/p/repo/mark"
  gt -C "$work/p/repo" init -q && gt -C "$work/p/repo" add -A && gt -C "$work/p/repo" commit -qm init
  echo changed >"$work/p/repo/mark"
  : >"$work/order"
  env ORDER="$work/order" LIB="$PWD/hack/lib/studies-session.sh" REPO="$work/p/repo" STUDIES_DIR="$work/p/ex/studies" "$@" bash -uc '
. "$LIB"
cd "$REPO"
LAB_ACCOUNT=1 REGION=r STUDIES_SRC=$STUDIES_DIR/source
timeout() { shift 3; "$@"; }
aws() { echo token; }
docker() { cat >/dev/null; echo "docker $1" >>"$ORDER"; [[ "${NO_DOCKER:-}" != "$1" ]]; }
studies_prepare </dev/null' >"$work/said" 2>&1
  prepared=$?
}
prepare
# shellcheck source=/dev/null
if ((prepared == 0)) && [[ "$(paste -sd' ' "$work/order")" == "docker login images committed docker build docker push" ]] &&
  (. "$work/p/ex/studies/images.env" && [[ "$IMAGES_COMMIT" == "$(git -C "$work/p/ex/studies/source" rev-parse HEAD)" && "$CONTROLLER_IMAGE" == *"/gpu-platform-e2e/controller:studies-"* ]]); then
  ok "the images are built from the commit in a copy of its own, and the operator's is recorded with them"
else
  bad "the images were not prepared from the commit: $prepared, $(paste -sd' ' "$work/order"), $(cat "$work/said")"
fi
for v in IMAGES_RC=1 NO_DOCKER=login NO_DOCKER=build NO_DOCKER=push; do
  prepare "$v"
  if ((prepared != 0)); then ok "$v ends the preparation"; else bad "$v did not end the preparation"; fi
done
first=$(grep -n 'studies_prepare' hack/eks-gitops-session.sh | cut -d: -f1)
kill_at=$(grep -n '^KILL_AT=' hack/eks-gitops-session.sh | cut -d: -f1)
if [[ -n "$first" && "$first" -lt "$kill_at" ]]; then ok "the images come before the kill switch starts to count"; else bad "the images are not prepared before the cluster ($first, $kill_at)"; fi

# --- 3. the run and its teardown on a cluster of files ----------------------------------------------------------------
# A volume is a file that holds its namespace, its state, the time it was made, its PersistentVolume and its cluster's tag.
# The session's own block and claim-volumes.sh run as they are, and time passes only when something sleeps.
{
  sed -n '/^e2e_wait() {/,/^}/p' hack/eks-gitops-session.sh
  echo 'block() {'
  awk '/^# --- STUDY=kindstudies: the studies that have run only on kind/ { on = 1 } on { print } on && /^fi$/ { exit }' hack/eks-gitops-session.sh
  echo '}'
} >"$work/session-part.sh"
grep -q 'studies_release' "$work/session-part.sh" || bad "the session's block was not found"

# run [VAR=VALUE...]: the block, then the cluster goes, then the sweep.
# The calls in order are in $work/order.
run() {
  rm -rf "$work/c"
  mkdir -p "$work/c/ex/studies/source/hack/meter-replicas" "$work/c/vol" "$work/c/ns" "$work/c/sc"
  : >"$work/order"
  echo 0 >"$work/c/clock"
  # Another session's volume with the same tag, older than this session: it must outlive everything here.
  echo "billing available 2020-01-01T00:00:00 pv-old other" >"$work/c/vol/vol-0dd"
  cat >"$work/c/ex/studies/source/hack/meter-replicas/run-eks.sh" <<'EOF2'
trap 'echo told >>"$OUT/told"' TERM
echo "study" >>"$ORDER"
mkdir -p "$OUT/cells/steady" && echo steady >"$OUT/cells/steady/evidence"
for i in 1 2 3; do echo "gpu-platform-control-plane-system in-use $(date -u +%Y-%m-%dT%H:%M:%S) pv-a$i ${VOLUME_TAG:-c}" >"$C/vol/vol-a$i"; done
# Another cluster of this account makes a claim in a namespace of the same name while this session runs.
[[ -z "${FOREIGN:-}" ]] || echo "billing available 2099-01-01T00:00:00 pv-foreign ${FOREIGN}" >"$C/vol/vol-0ee"
touch "$C/ns/gpu-platform-control-plane-system" "$C/ns/billing"
# A volume that a cell deleted with its claim is on the study's list only.
printf 'vol-dead\tpv-dead\n' >"$OUT/volumes.tsv"
[[ -z "${HANG:-}" ]] || for _ in $(seq "$HANG"); do sleep 1; done
[[ -z "${KILL_SESSION:-}" ]] || { kill -"$KILL_SESSION" "$SESSION_PID"; sleep 1; }
echo "prediction 1: holds: x" >"$OUT/verdict.txt"
[[ -z "${NO_SEAL:-}" ]] || mkdir "$STUDIES_DIR/1145/SHA256SUMS"
exit "${STUDY_RC:-0}"
EOF2
  env ORDER="$work/order" LIBS="$PWD/hack/lib" PART="$work/session-part.sh" C="$work/c" "$@" bash -uc '
set -e
export SESSION_PID=$$
. "$LIBS/claim-volumes.sh"; . "$LIBS/studies-session.sh"; . "$PART"
CLUSTER=c REGION=r STUDY=kindstudies EXDIR=$C/ex failures=${FAILURES:-0}
STUDIES_DIR=$EXDIR/studies STUDIES_SRC=$EXDIR/studies/source
log() { echo "log $*" >>"$C/said"; }; ok() { echo "ok $*" >>"$C/said"; }; bad() { echo "bad $*" >>"$C/said"; failures=$((failures + 1)); }
sleep() { echo $(($(<"$C/clock") + $1)) >"$C/clock"; }
date() { if [[ "$*" == +%s ]]; then echo $((1000000 + $(<"$C/clock"))); else command date "$@"; fi; }
KILL_AT=$((1000000 + ${LEFT:-20000}))
study_1145_seconds() { echo "${BUDGET:-60}"; }
studies_rehearsed() {
  echo asked >>"$C/asked"
  [[ -z "${MOVED:-}" ]] || { echo "what Argo CD leaves has changed since"; return 1; }
  (($(wc -l <"$C/asked") > ${NO_FETCH:-0})) || { echo "what Argo CD would leave could not be read: could not fetch main from origin"; return 1; }
  echo rehearsed
}
e2e_clear_gitops() { echo clear-gitops >>"$ORDER"; [[ -z "${NO_CLEAR:-}" ]]; }
clear_kueue_and_operator() { echo clear-kueue >>"$ORDER"; [[ -z "${NO_KUEUE:-}" ]]; }
pvs() { local f; for f in "$C"/vol/*; do [[ -e "$f" ]] || continue; case "$(cat "$f")" in *in-use*) echo "${f##*/} $(cut -d" " -f4 "$f")" ;; esac; done; }
kc() {
  local n f
  case "$*" in
    "-n kube-system get deployment ebs-csi-controller -o json") [[ -z "${NO_DRIVER:-}" ]] || { echo "not there"; return 1; }
      echo "{\"spec\":{\"template\":{\"spec\":{\"containers\":[{\"name\":\"ebs-plugin\",\"args\":[\"controller\"${DRIVER_ID-,\"--k8s-tag-cluster-id=c\"}]}]}}}}" ;;
    "get nodes -o json") printf "%s" "${NODES:-$(node n1 a) $(node n2 a)}" | jq -s "{items: .}" ;;
    "get csinodes -o json") for n in ${DRIVERS-n1 n2}; do echo "{\"metadata\":{\"name\":\"$n\"},\"spec\":{\"drivers\":[{\"name\":\"ebs.csi.aws.com\"}]}}"; done | jq -s "{items: .}" ;;
    "get storageclass -o json") [[ -z "${NO_CLASSES:-}" ]] || { echo "server is down"; return 1; }; cat "$C"/sc/* 2>/dev/null | jq -s "{items: .}" ;;
    "apply -f -") f=$(cat)
      if [[ "$f" == *"kind: StorageClass"* ]]; then echo class >>"$ORDER"; class studies-gp3 WaitForFirstConsumer Delete >"$C/sc/studies-gp3"
      else echo probe >>"$ORDER"; touch "$C/ns/studies-probe"; [[ -n "${PROBE_NONE:-}" ]] || echo "studies-probe in-use $(command date -u +%Y-%m-%dT%H:%M:%S) pv-b0 ${VOLUME_TAG:-c}" >"$C/vol/vol-b0"; fi ;;
    "-n studies-probe get pod probe "*) echo "${PROBE:-Succeeded}" ;;
    "get pv -o json") [[ -z "${NO_PV:-}" ]] || { echo "timed out" >&2; return 1; }
      pvs | jq -R "split(\" \") | {metadata: {name: .[1]}, spec: {csi: {driver: \"ebs.csi.aws.com\", volumeHandle: .[0]}}}" | jq -s "{items: .}" ;;
    "delete namespace "*) shift 2
      for n in "$@"; do
        [[ "$n" != --* && -e "$C/ns/$n" ]] || continue
        echo "delete $n" >>"$ORDER"
        [[ "$n" == "${NS_STUCK:-}" ]] || rm -f "$C/ns/$n"
        for f in "$C"/vol/vol-[ab]*; do [[ -z "${STUCK:-}" && -e "$f" && "$(cat "$f")" == "$n "* ]] && rm -f "$f"; done
      done; return 0 ;;
    "get namespace "*) shift 2; for n in "$@"; do [[ ! -e "$C/ns/$n" ]] || echo "namespace/$n"; done ;;
    "delete storageclass "*) rm -f "$C/sc/$3" ;;
  esac
}
node() { echo "{\"metadata\":{\"name\":\"$1\",\"labels\":{\"topology.kubernetes.io/zone\":\"$2\"}},\"spec\":{},\"status\":{\"conditions\":[{\"type\":\"Ready\",\"status\":\"True\"}]}}"; }
class() { echo "{\"metadata\":{\"name\":\"$1\",\"annotations\":{\"storageclass.kubernetes.io/is-default-class\":\"true\"}},\"provisioner\":\"ebs.csi.aws.com\",\"volumeBindingMode\":\"$2\",\"reclaimPolicy\":\"$3\"}"; }
aws() {
  local f id ns n state made pv tag
  case "$1 $2" in
    "ec2 describe-volumes")
      if [[ "$*" == *--volume-ids* ]]; then
        id=$(sed "s/.*--volume-ids \([^ ]*\).*/\1/" <<<"$*")
        [[ -e "$C/vol/$id" ]] || { echo "InvalidVolume.NotFound"; return 1; }
        cut -d" " -f2 "$C/vol/$id"
      else
        [[ -z "${NO_SCAN:-}" ]] || { echo "throttled"; return 1; }
        ns=$(sed "s/.*Values=\([^ ]*\).*/\1/" <<<"$*")
        for f in "$C"/vol/*; do
          [[ -e "$f" ]] || continue
          read -r n state made pv tag <"$f"
          [[ ",$ns," == *",$n,"* ]] || continue
          case "$*" in
            *"--output json"*) jq -cn --arg v "${f##*/}" --arg s "$state" --arg m "$made" --arg n "$n" --arg p "$pv" --arg t "$tag" "{VolumeId: \$v, State: \$s, CreateTime: \$m,
              Tags: ([{Key: \"kubernetes.io/created-for/pvc/namespace\", Value: \$n}, {Key: \"ebs.csi.aws.com/cluster\", Value: \"true\"}, {Key: \"CSIVolumeName\", Value: \$p}] +
                if \$t == \"none\" then [] else [{Key: (\"kubernetes.io/cluster/\" + \$t), Value: \"owned\"}] end)}" ;;
            *State*) printf "%s\t%s\t%s\n" "${f##*/}" "$made" "$state" ;;
            *) printf "%s\t%s\n" "${f##*/}" "$made" ;;
          esac
        done | if [[ "$*" == *"--output json"* ]]; then jq -s "{Volumes: .}"; else cat; fi
      fi ;;
    "ec2 delete-volume") echo "delete-volume ${*: -1}" >>"$ORDER"; [[ -n "${NO_DELETE:-}" ]] || rm -f "$C/vol/${*: -1}" ;;
  esac
}
case "${CLASS:-}" in
  "") ;;
  two) class x WaitForFirstConsumer Delete >"$C/sc/x"; class y WaitForFirstConsumer Delete >"$C/sc/y" ;;
  *) class x "${CLASS%:*}" "${CLASS#*:}" >"$C/sc/x" ;;
esac
case "${NODE_CASE:-}" in zones) NODES="$(node n1 a) $(node n2 b)" ;; one) NODES="$(node n1 a)" ;; esac
[[ -z "${NO_ID_FILE:-}" ]] || mkdir -p "$STUDIES_DIR/cluster-id.part"
block
echo destroy >>"$ORDER"
[[ -z "${LOSE_RECORD:-}" ]] || rm -f "$STUDIES_DIR/owned.tsv"
[[ -z "${OTHER_PV:-}" ]] || sed -i "s/pv-a2/pv-x/" "$C/vol/vol-a2"
[[ -z "${LOSE_ID:-}" ]] || rm -f "$STUDIES_DIR/cluster-id"
[[ -z "${CUT_ID:-}" ]] || : >"$STUDIES_DIR/cluster-id"
for f in "$C"/vol/*; do sed -i s/in-use/available/ "$f"; done
studies_sweep || true
echo "failures $failures" >>"$ORDER"' >"$work/out" 2>&1
  ran=$?
}
order() { paste -sd' ' "$work/order"; }
left() { (cd "$work/c/vol" && ls) | grep -v '^vol-0dd$' | paste -sd' '; }
# clean NAME: no volume of the studies is left, and the other session's still is.
clean() {
  if [[ -n "$(left)" ]]; then
    bad "$1: left volumes $(left)"
  elif [[ ! -e "$work/c/vol/vol-0dd" ]]; then
    bad "$1: deleted a volume that is not its own"
  else
    ok "$1: and every volume of its claims is gone, and another session's is not touched"
  fi
}
expect() {
  if [[ "$(order)" == "$2" ]]; then ok "$1"; else bad "$1: want '$2', got '$(order)'; $(tail -n 2 "$work/out")"; fi
  clean "$1"
}
says() { if grep -q -- "$2" "$work/c/said"; then ok "$1"; else bad "$1: nothing said '$2': $(paste -sd'|' "$work/c/said")"; fi; }
kept() {
  if [[ -s "$work/c/ex/studies/1145/run/cells/steady/evidence" ]] && (cd "$work/c/ex/studies/1145" && sha256sum --quiet -c SHA256SUMS) 2>/dev/null; then
    ok "$1: the evidence so far is kept and sealed"
  else
    bad "$1: the evidence was not kept"
  fi
}

start="class probe delete studies-probe clear-gitops study"
gone="delete gpu-platform-control-plane-system delete billing"
run
expect "a run in order" "$start $gone clear-kueue destroy failures 0"
kept "a run in order"
says "the volumes are shown one by one" "ok study 1145: volume vol-a3 "
if grep -q '^vol-dead' "$work/c/ex/studies/volumes-deleted.tsv"; then ok "a volume that a cell deleted is accounted for too"; else bad "a volume that a cell deleted is not accounted for"; fi
if [[ ! -e "$work/c/sc/studies-gp3" ]]; then ok "the class it made is gone"; else bad "the class it made was left"; fi
run CLASS=WaitForFirstConsumer:Delete
expect "a default class that is already there is used" "probe delete studies-probe clear-gitops study $gone clear-kueue destroy failures 0"

# Each reason for which the cluster cannot give a volume that follows a Pod ends the session before the stack is made.
storage() {
  local name=$1 want=$2 calls=$3
  shift 3
  run "$@"
  expect "$name" "${calls:+$calls }destroy failures 1"
  says "$name" "$want"
}
storage "one node" "1 Ready nodes with the EBS driver share a zone" "" NODE_CASE=one
storage "two nodes in two zones" "1 Ready nodes with the EBS driver share a zone" "" NODE_CASE=zones
storage "a node without the driver" "1 Ready nodes with the EBS driver share a zone" "" DRIVERS=n1
run NO_ID_FILE=1
expect "a driver ID that cannot be written down" "destroy failures 2"
says "a driver ID that cannot be written down" "cluster ID could not be written down"
if [[ ! -e "$work/c/ex/studies/cluster-id" ]]; then ok "and no empty one is left to be believed"; else bad "an ID that was not written whole was left"; fi
run NO_SEAL=1
expect "a study whose seal cannot be written" "$start $gone clear-kueue destroy failures 1"
says "a study whose seal cannot be written" "bad study 1145: its evidence could not be sealed"
run NO_DRIVER=1
expect "a driver whose settings cannot be read" "destroy failures 2"
says "a driver whose settings cannot be read" "the EBS driver's settings could not be read"
storage "two default classes" "2 default StorageClasses" "" CLASS=two
storage "a default class that keeps its volumes" "another reclaimPolicy" "" CLASS=WaitForFirstConsumer:Retain
storage "a default class that binds before a Pod is placed" "another volumeBindingMode" "" CLASS=Immediate:Delete
storage "classes that cannot be read" "could not be read" "" NO_CLASSES=1
storage "a volume that is never made" "a claim got no volume" "class probe delete studies-probe" PROBE=Pending PROBE_NONE=1
storage "a volume the probe cannot write to" "a claim got no volume" "class probe delete studies-probe" PROBE=Failed

run FAILURES=1
expect "a failed baseline starts nothing" "destroy failures 2"
# The branches can move while the cluster starts, and a fetch can fail once without meaning that.
run MOVED=1
expect "a branch that moved after the cluster was built" "class probe delete studies-probe destroy failures 1"
says "a branch that moved after the cluster was built" "bad kindstudies: what Argo CD leaves has changed since; nothing is measured"
run NO_FETCH=3
expect "a remote that cannot be read before the handover" "class probe delete studies-probe destroy failures 1"
run NO_FETCH=2 NO_CLEAR=1
expect "a remote that is read at the third try" "class probe delete studies-probe clear-gitops destroy failures 1"
run NO_CLEAR=1
expect "GitOps that does not clear" "class probe delete studies-probe clear-gitops destroy failures 1"
run LEFT=1300
expect "too little time before the kill switch" "class probe delete studies-probe clear-gitops destroy failures 2"
says "too little time before the kill switch" "study 1145 is not started"
for rc in 1:FAIL 2:"NO RESULT"; do
  run STUDY_RC="${rc%%:*}"
  expect "a study that ends in ${rc#*:}" "$start $gone clear-kueue destroy failures 1"
  says "a study that ends in ${rc#*:}" "bad study 1145: ${rc#*:}"
  kept "a study that ends in ${rc#*:}"
done
run BUDGET=2 HANG=4
expect "a study over its time" "$start $gone clear-kueue destroy failures 1"
says "a study over its time" "bad study 1145: stopped at its 2 s"
kept "a study over its time"
if [[ -s "$work/c/ex/studies/1145/run/told" ]]; then ok "the runner itself is told to stop, so it can still score what it has"; else bad "the runner was not told to stop"; fi
run KILL_SESSION=TERM
if ((ran == 143)); then ok "a session told to stop ends as stopped"; else bad "a session told to stop ended with $ran"; fi
expect "a session told to stop in the middle of a study releases its volumes first" "$start $gone"
run NO_KUEUE=1
expect "a Kueue that does not clear" "$start $gone clear-kueue destroy failures 2"
says "a Kueue that does not clear" "no study runs after 1145"

# The volumes are gone and a namespace is not, which is still a stack that did not clear.
run NS_STUCK=billing
expect "a namespace that stays" "$start $gone delete billing destroy failures 3"
says "a namespace that stays" "bad study 1145: a namespace it made is still there after 300 s"
says "a namespace that stays and its volumes" "ok study 1145: volume vol-a3 "

# The driver never deletes the volumes, so they outlive the cluster and the sweep has to.
sweeps="delete-volume vol-a1 delete-volume vol-a2 delete-volume vol-a3 delete-volume vol-b0"
run STUCK=1
expect "volumes that the driver leaves" "$start $gone destroy $sweeps failures 3"
says "volumes that the driver leaves" "is still 'in-use' after 300s"
says "volumes that the driver leaves" "ok kindstudies: no volume of the studies' claims is left"
run STUCK=1 NO_DELETE=1
says "volumes that cannot be deleted are named" "bad kindstudies: these volumes of the claims are still there: vol-a1"
# Names such as billing are not unique in an account, so only what this cluster itself held may be deleted.
# survives NAME VOLUME...: the sweep deleted none of them and named each for a person.
survives() {
  local name=$1 v
  shift
  for v in "$@"; do
    if [[ ! -e "$work/c/vol/$v" ]] || grep -q "delete-volume $v" "$work/order"; then
      bad "$name: $v was deleted"
    elif ! grep "^bad kindstudies: " "$work/c/said" | grep -q "$v"; then
      bad "$name: $v is not named for a person: $(tail -n 1 "$work/c/said")"
    else
      ok "$name: $v is kept and named"
    fi
  done
}
run FOREIGN=other
survives "another cluster's newer volume of a namespace with the same name" vol-0ee
want_deleted() { if [[ "$(grep -c '^delete-volume' "$work/order")" == "$2" ]]; then ok "$1"; else bad "$1: $(order)"; fi; }
run FOREIGN=c STUCK=1
survives "a volume of a cluster with the same name that this one never held" vol-0ee
want_deleted "and the session's own are still deleted beside it" 4
run STUCK=1 VOLUME_TAG=other
survives "a recorded volume without the tag that the driver writes" vol-a1 vol-a2 vol-a3 vol-b0
run STUCK=1 OTHER_PV=1
survives "a recorded volume that carries another PersistentVolume's name" vol-a2
run STUCK=1 VOLUME_TAG=other DRIVER_ID=',"--k8s-tag-cluster-id","c"'
survives "a volume without the tag of a driver whose flag and ID are two words" vol-a1 vol-a2 vol-a3 vol-b0
for id in ',"--k8s-tag-cluster-id=c","--k8s-tag-cluster-id=d"' ',"--k8s-tag-cluster-id"' ',"--k8s-tag-cluster-id","--v=2"' ',"--k8s-tag-cluster-id=$(ID)"'; do
  run DRIVER_ID="$id"
  says "a driver whose ID cannot be told is refused: $id" "the EBS driver.s settings could not be read"
done
run STUCK=1 VOLUME_TAG=none DRIVER_ID=
expect "a driver that writes no tag of its cluster" "$start $gone destroy $sweeps failures 3"
run STUCK=1 LOSE_RECORD=1
survives "a lost record" vol-a1 vol-b0
says "a lost record is said loudly" "bad kindstudies: NOTHING was deleted"
run STUCK=1 CUT_ID=1 VOLUME_TAG=none
survives "a note of the driver's tag that was cut" vol-a1 vol-b0
run STUCK=1 LOSE_ID=1
survives "a lost note of the driver's tag" vol-a1 vol-b0
run STUCK=1 NO_PV=1
survives "volumes that were never read from the cluster" vol-a1 vol-b0
run NO_SCAN=1
says "a region that cannot be read is not called clean" "bad kindstudies: the volumes left by the claims could not be listed"

# The sweep comes after the destroy and before the census that counts what is left.
sweep=$(grep -n 'studies_sweep || true' hack/eks-gitops-session.sh | cut -d: -f1)
census=$(grep -n 'teardown_residue' hack/eks-gitops-session.sh | tail -n 1 | cut -d: -f1)
if [[ -n "$sweep" && "$sweep" -lt "$census" ]]; then ok "the volumes are swept before the region is counted"; else bad "the sweep does not come before the census ($sweep, $census)"; fi

# --- 4. a move of one replica, and a cell that ends at its limit ---------------------------------------------------------
{
  for f in until_true fact node_of moved_look other_node_ready only_the_volume_held up_cs reopen_node fault_move cell_kill note_volumes note_nodes one_cell bounded_cell; do
    if [[ "$f" == fact ]]; then file=hack/billing-e2e-kind.sh; else file=hack/meter-replicas/cells.sh; fi
    awk -v f="$f() {" 'index($0, f) == 1 { on = 1 } on { print } on && ($0 == "}" || /}$/ && index($0, f) == 1) { exit }' "$file"
  done
} >"$work/cells-part.sh"
# cells BODY [VAR=VALUE...]: BODY with cells.sh's functions and a cluster of two nodes; the cluster's calls are in $work/order.
cells() {
  local body=$1
  shift
  rm -rf "$work/m"
  mkdir -p "$work/m/cells/move-1" "$work/m/bin"
  printf '#!/bin/sh\necho partial\n' >"$work/m/bin/kubectl"
  chmod +x "$work/m/bin/kubectl"
  : >"$work/order"
  env ORDER="$work/order" PART="$work/cells-part.sh" OUT="$work/m" PATH="$work/m/bin:$PATH" BODY="$body" "$@" bash -uc '
set -o pipefail
. "$PART"
CD=$OUT/cells/move-1 LOG=$OUT/log NS=ns CLIENT_NS=cl KCTX=c TARGET=existing CELL_PID="" METER_LIMITS=$(printf "move-1 %s\nafter 5" "${LIMIT:-20}") MOVE_WAIT_S=${MOVE_WAIT:-2}
echo "{}" >"$CD/fault.json"
log() { echo "$*" >>"$OUT/log"; }
clock() { date +%s.%N; }
run() { "$@"; }
fault_begin() { echo begin >>"$ORDER"; fact before "$(replicas)"; }
fault_end() { echo end >>"$ORDER"; fact after "${1:-$(replicas)}"; }
replicas() { local u=old up=true; [[ -z "${BLIND:-}" ]] || return 1; [[ -z "${UNREAD:-}" || ! -e "$OUT/deleted" ]] || return 1; [[ ! -e "$OUT/deleted" || -n "${LOST:-}" ]] || u=new
  [[ ! -e "$OUT/deleted" || -z "${ONCE:-}" ]] || { [[ ! -e "$OUT/looked" ]] || return 1; : >"$OUT/looked"; }
  [[ ! -e "$OUT/deleted" || "${PLACED:-}" != new && -z "${WAITS:-}${UNDECIDED:-}" ]] || { u=${SAW:-new}; up=false; }
  [[ ! -e "$OUT/deleted" || -z "${FLASH:-}" ]] || { [[ ! -e "$OUT/looked" ]] || up=false; [[ -e "$OUT/looked" ]] || { : >"$OUT/looked"; FIRST=false; }; }; echo "[{\"name\":\"gateway-0\",\"uid\":\"a\",\"ready\":${FIRST:-true}},{\"name\":\"gateway-1\",\"uid\":\"$u\",\"volume\":\"pv-1\",\"ready\":$up},{\"name\":\"gateway-2\",\"uid\":\"b\",\"ready\":true}]"; }
k() {
  case "$*" in
    *"get pod gateway-1 -o jsonpath"*) echo n1 ;;
    cordon* | uncordon*) echo "$*" >>"$ORDER" ;;
    *"delete pod"*) echo delete >>"$ORDER"; touch "$OUT/deleted" ;;
    *"get pod gateway-1 --ignore-not-found -o json"*) [[ -z "${NO_POD:-}" ]] || return 1
      [[ -z "${PLACED:-}" ]] || echo "{\"metadata\":{\"uid\":\"$PLACED\"},\"spec\":{\"nodeName\":\"${ON:-n2}\"},\"status\":{\"conditions\":[{\"type\":\"PodScheduled\",\"status\":\"True\"}],\"containerStatuses\":[${RAN:-}]}}"
      [[ -z "${UNDECIDED:-}" ]] || echo "{\"metadata\":{\"uid\":\"new\"},\"status\":{}}"
      [[ -z "${WAITS:-}" ]] || echo "{\"metadata\":{\"uid\":\"new\"},\"status\":{\"conditions\":[{\"type\":\"PodScheduled\",\"status\":\"False\",\"message\":\"$WAITS\"}]}}" ;;
    "get nodes -o json"*) [[ -z "${NO_NODES:-}" ]] || return 1
      [[ -z "${BOUNDED:-}" || "$*" == *" --request-timeout=15s" ]] || return 1
      sleep "${NODES_S:-0}"
      echo "{\"items\":[{\"metadata\":{\"name\":\"n1\"},\"spec\":{\"unschedulable\":true},\"status\":{\"conditions\":[{\"type\":\"Ready\",\"status\":\"True\"}]}},{\"metadata\":{\"name\":\"n2\"},\"spec\":{},\"status\":{\"conditions\":[{\"type\":\"Ready\",\"status\":\"${OTHER:-True}\"}]}}]}" ;;
    "get volumeattachments -o json") [[ -z "${NO_HELD:-}" ]] || return 1
      echo "{\"items\":[{\"spec\":{\"source\":{\"persistentVolumeName\":\"pv-1\"},\"nodeName\":\"${HELD_ON:-n1}\"},\"status\":{\"attached\":${ATTACHED:-true}}}]}" ;;
    "get pv -o json"*) [[ -z "${BOUNDED:-}" || "$*" == *" --request-timeout=15s" ]] || return 1
      echo "{\"items\":[{\"metadata\":{\"name\":\"pv-1\"},\"spec\":{\"csi\":{\"driver\":\"ebs.csi.aws.com\",\"volumeHandle\":\"vol-1\"}}}]}" ;;
  esac
}
eval "$BODY"' >"$work/out" 2>&1
  cells=$?
}
fault() { jq -c "$1" "$work/m/cells/move-1/fault.json"; }
want() { if [[ "$2" == "$3" ]]; then ok "$1"; else bad "$1: want '$3', got '$2'; $(tail -n 2 "$work/out")"; fi; }
cells fault_move
want "a move closes the node, deletes the replica and opens the node again" "$(order)" "cordon n1 begin delete end uncordon n1"
want "a move says that the replica came back" "$(fault '[.target, .closed, .returned, .waited_s]')" '["gateway-1","n1",true,null]'
move='one_cell() { fault_move; }; bounded_cell move-1'
cells "$move" LOST=1
want "a replica that does not come back leaves its node open again" "$cells $(order)" "1 cordon n1 begin delete uncordon n1"
# The time is measured, so it is not the limit itself; once in many runs it is exactly that, and a second run is not.
[[ "$(fault '.waited_s == 2')" != true ]] || cells "$move" LOST=1
want "and says how long was waited and that the other node was ready" "$(fault '[.returned, .waited_s >= 2 and .waited_s < 10, .waited_s != 2, .other_ready]')" '[false,true,true,true]'
cells "$move" LOST=1 OTHER=False
want "or that no other node could" "$(fault .other_ready)" false
cells "$move" LOST=1
want "a Pod that is not there says nothing about room" "$(fault .only_volume_held)" null
want "and that its deletion was asked for" "$(fault '.deletion_asked | type')" '"number"'
cells "$move" LOST=1 PLACED=old
want "nor does the old Pod that has not gone" "$(fault .only_volume_held)" null
cells "$move" LOST=1 UNDECIDED=1
want "nor does one the scheduler has not decided on" "$(fault .only_volume_held)" null
cells "$move" LOST=1 PLACED=new
want "a new Pod that was placed, with its volume still on the closed node, was held by nothing but its volume" "$(fault .only_volume_held)" true
cells "$move" LOST=1 PLACED=new HELD_ON=n2 ATTACHED=false
want "so was one whose volume is on its way" "$(fault .only_volume_held)" true
cells "$move" LOST=1 PLACED=new HELD_ON=n2
want "one that has its volume and is not ready was held by something else" "$(fault .only_volume_held)" false
for ran in '{"restartCount":0,"state":{"running":{}}}' '{"restartCount":1,"state":{"waiting":{}}}' '{"restartCount":0,"state":{"waiting":{}},"lastState":{"terminated":{}}}'; do
  cells "$move" LOST=1 PLACED=new HELD_ON=n2 ATTACHED=false RAN="$ran"
  want "and one whose container had started, whatever its attachment says now: $ran" "$(fault .only_volume_held)" false
done
cells "$move" LOST=1 PLACED=new HELD_ON=n2 ATTACHED=false RAN='{"restartCount":0,"state":{"waiting":{"reason":"ImagePullBackOff"}}}'
want "and one whose image could not be pulled" "$(fault .only_volume_held)" false
cells "$move" LOST=1 PLACED=new RAN='{"restartCount":0,"state":{"waiting":{"reason":"ContainerCreating"}}}'
want "while one that still waits to be set up was held by its volume" "$(fault .only_volume_held)" true
cells "$move" LOST=1 PLACED=new ON=n1
want "and one that was given the closed node was not sent to the other one" "$(fault .only_volume_held)" false
cells "$move" FLASH=1
want "a replica that was ready and is not any more did not stay away" "$cells $(fault '[.returned, .waited_s]') $(fault '.after[] | select(.name == "gateway-1") | [.uid, .ready]')" '1 [null,null] ["new",true]'
cells "$move" LOST=1 PLACED=new SAW=another
want "a Pod that is not the one the last look saw says nothing" "$(fault .only_volume_held)" null
cells "$move" LOST=1 PLACED=new NO_HELD=1
want "and where the volumes could not be read nothing says so" "$(fault .only_volume_held)" null
cells "$move" LOST=1 WAITS="0/2 nodes are available: 1 Insufficient cpu, 1 node(s) were unschedulable."
want "a replica that finds no room on the other node was held by more than its volume" "$(fault .only_volume_held)" false
for why in "1 node(s) had untolerated taint {a: b}" "1 node(s) didn't match pod topology spread constraints" "1 node(s) had volume node affinity conflict, 1 Insufficient cpu"; do
  cells "$move" LOST=1 WAITS="0/2 nodes are available: 1 node(s) were unschedulable, $why. preemption: none."
  want "so was one that met: $why" "$(fault .only_volume_held)" false
done
cells "$move" LOST=1 WAITS="0/2 nodes are available: 2 node(s) were unschedulable."
want "and one that found every node closed" "$(fault .only_volume_held)" false
cells "$move" LOST=1 WAITS="the scheduler says something else"
want "and one whose reason is not known" "$(fault .only_volume_held)" false
for why in "had volume node affinity conflict" "didn't match PersistentVolume's node affinity"; do
  cells "$move" LOST=1 WAITS="0/2 nodes are available: 1 node(s) were unschedulable, 1 node(s) $why. preemption: 0/2 nodes are available: 2 Preemption is not helpful for scheduling."
  want "one that waits for its volume alone was not: $why" "$(fault .only_volume_held)" true
done
cells "$move" LOST=1 NO_POD=1
want "and one that could not be read says neither" "$(fault .only_volume_held)" null
cells "$move" FIRST=false
want "a replica that came back while another one is missing is not one that did not come back" "$cells $(fault '[.returned, .waited_s, .other_ready]')" '1 [null,null,null]'
want "and what it showed is kept" "$(order) $(fault '.after[] | select(.name == "gateway-1") | .uid')" 'cordon n1 begin delete end uncordon n1 "new"'
cells "$move" FIRST=false ONCE=1 MOVE_WAIT=0
want "also when no later read of the cluster works" "$(fault '.after[] | select(.name == "gateway-1") | .uid')" '"new"'
cells "$move" UNREAD=1
want "a cluster that cannot be read is not a replica that did not come back" "$cells $(fault '[.returned, .waited_s, .other_ready]')" '1 [null,null,null]'
want "and its node is opened again too" "$(order)" "cordon n1 begin delete uncordon n1"
cells "$move" BLIND=1
want "a replica that cannot be read beforehand is not deleted, and its node is opened again" "$cells $(order) $(fault .deletion_asked)" "1 cordon n1 begin uncordon n1 null"
cells "$move" LOST=1 NO_NODES=1
want "nodes that cannot be read say nothing about the other node" "$(fault '[.returned, .other_ready]')" '[false,null]'
cells 'cell_open() { :; }; watch_start() { :; }; load_start() { :; }; clocks() { echo "clocks $1" >>"$ORDER"; }; METER_C=1 LONG_MODEL=m BEFORE_S=0
fault_move_1() { echo fault >>"$ORDER"; return 1; }; one_cell move-1'
want "a cell whose fault did not complete still compares the clocks at its end" "$cells $(order)" "1 clocks open fault clocks close"
# The background sleep stands for a load or a reader that a cell leaves behind, and it does not listen when it is told to end.
hang='one_cell() { (trap "" TERM; exec sleep 987) & echo $! >"$OUT/child"; k cordon n1; echo n1 >"$OUT/closed-node"; echo half >"$CD/half"; sleep 986; }; bounded_cell move-1'
cells "$hang" LIMIT=2
want "a cell at its limit ends and its node is opened" "$cells $(order)" "1 cordon n1 uncordon n1"
if [[ -s "$work/m/child" ]] && ! kill -0 "$(<"$work/m/child")" 2>/dev/null; then ok "and what it had started ends with it"; else bad "a cell at its limit left a process"; fi
if (cd "$work/m/cells/move-1" && sha256sum --quiet -c SHA256SUMS && grep -q ' ./half$' SHA256SUMS && [[ "$(<client-partial.jsonl)" == partial ]]) && [[ "$(cut -f1,4 "$work/m/cells.tsv")" == $'move-1\tlimit' && "$(<"$work/m/volumes.tsv")" == $'vol-1\tpv-1' ]]; then
  ok "and its files, its client's partial record and its volumes are kept and sealed"
else
  bad "a cell at its limit did not keep what it had: $(cat "$work/m/cells.tsv")"
fi
# Both looks are outside the cell's own time limit, so a read without one of its own could hold the session.
cells 'one_cell() { :; }; bounded_cell move-1' BOUNDED=1
want "a cell keeps the nodes as they were before it and after it" \
  "$cells $(jq -c '[.[] | [.name, .open]]' "$work/m/cells/move-1/nodes-open.json" "$work/m/cells/move-1/nodes-close.json" | paste -sd' ') $(grep -c nodes- "$work/m/cells/move-1/SHA256SUMS") $(cut -f1 "$work/m/volumes.tsv")" \
  '0 [["n1",false],["n2",true]] [["n1",false],["n2",true]] 2 vol-1'
cells 'sort() { return 1; }; one_cell() { :; }; bounded_cell move-1'
want "a cell whose files could not be sealed has not ended well" "$cells $(cut -f4 "$work/m/cells.tsv")" "1 unsealed"
cells 'one_cell() { mkdir "$CD/SHA256SUMS"; }; bounded_cell move-1'
want "nor has one whose seal could not be written" "$cells $(cut -f4 "$work/m/cells.tsv")" "1 unsealed"
cells 'one_cell() { echo ran >>"$ORDER"; }; bounded_cell move-1' DEADLINE=$(($(date +%s) + 10))
want "a cell that cannot end in time is not started" "$cells $(order)" "1 "
cells 'one_cell() { echo ran >>"$ORDER"; }; bounded_cell move-1' DEADLINE=$(($(date +%s) + 60))
want "and one that can is" "$cells $(order)" "0 ran"

cells 'one_cell() { echo ran >>"$ORDER"; }; bounded_cell move-1' DEADLINE=$(($(date +%s) + 22)) NODES_S=4
want "nor is one whose first look at the nodes took the time that was left" "$cells $(order)" "1 "

# runner NAME WANT [VAR=VALUE...]: run-eks.sh refuses with WANT and exit 2 before it reaches a cluster.
runner() {
  local name=$1 want=$2 out rc=0
  shift 2
  out=$(env -u CELLS CONTEXT=c IMAGES_ENV=/dev/null DEADLINE=1 OUT="$work/none" "$@" bash "$work/repo/hack/meter-replicas/run-eks.sh" 2>&1) || rc=$?
  if ((rc == 2)) && [[ "$out" == *"$want"* && ! -e "$work/none" ]]; then ok "$name"; else bad "$name: exit $rc, $(head -c 300 <<<"$out")"; fi
}
runner "the runner refuses a kind cluster" "is a kind cluster" CONTEXT=kind-x
runner "the runner refuses to go without a deadline" "DEADLINE is not set" DEADLINE=
runner "the runner refuses a part of the cells" "every registered cell runs" CELLS=kill
echo "# a local edit" >>"$work/repo/hack/meter-replicas/cells.sh"
runner "the runner refuses a tree that is no commit" "uncommitted changes"
git -C "$work/repo" checkout -q -- hack

# --- 5. what the session's clear leaves for a study's own Kueue ----------------------------------------------------------
# The paid run of 2026-12-29 ended at a server-side apply that met another branch's object under Argo CD's field manager.
# Kueue's roles are in no namespace, so they go only when the clear deletes them by name.
sed -n '/^e2e_wait() {/,/^}/p; /^clear_kueue_and_operator() {/,/^}/p' hack/eks-gitops-session.sh >"$work/clear-part.sh"
grep -q '^clear_kueue_and_operator() {' "$work/clear-part.sh" || bad "the session's clear was not found"
# cleared [VAR=VALUE...]: clear_kueue_and_operator against a cluster that holds Kueue's roles; its calls are in $work/calls.
cleared() {
  : >"$work/calls"
  env CALLS="$work/calls" PART="$work/clear-part.sh" "$@" bash -uc '
. "$PART"
log() { :; }; sleep() { :; }
kc() {
  echo "$*" >>"$CALLS"
  case "$*" in
    "get clusterroles,clusterrolebindings -l app.kubernetes.io/name=kueue -o name") [[ -z "${NO_ROLES:-}" ]] || return 1
      printf "%s\n" clusterrole.rbac.authorization.k8s.io/kueue-manager-role clusterrolebinding.rbac.authorization.k8s.io/kueue-manager-rolebinding ;;
    "-n kube-system get rolebindings -l app.kubernetes.io/name=kueue -o name") echo rolebinding.rbac.authorization.k8s.io/kueue-visibility-server-auth-reader ;;
  esac
}
clear_kueue_and_operator /dev/null'
}
if cleared && grep -qx 'delete clusterrole.rbac.authorization.k8s.io/kueue-manager-role --ignore-not-found' "$work/calls" &&
  grep -qx 'delete clusterrolebinding.rbac.authorization.k8s.io/kueue-manager-rolebinding --ignore-not-found' "$work/calls" &&
  grep -qx -- '-n kube-system delete rolebinding.rbac.authorization.k8s.io/kueue-visibility-server-auth-reader --ignore-not-found' "$work/calls"; then
  ok "the clear deletes Kueue's roles and bindings, which no namespace takes with it"
else
  bad "the clear left Kueue's roles: $(paste -sd'|' "$work/calls")"
fi
if cleared NO_ROLES=1; then bad "roles that could not be listed were read as none"; else ok "roles that cannot be listed fail the clear"; fi

# --- 6. what the owner approves: the registered time and the bounded cost ----------------------------------------------
got="$least $(printf '%.2f' "$(studies_cost $((least + KILL_DESTROY_MINUTES)))")"
if [[ "$got" == "296 2.50" ]]; then
  ok "the least time and the bounded cost are the registered ones"
else
  bad "the least time and the bounded cost are $got, and the registration says 296 minutes and 2.50 dollars"
fi

if ((fails)); then
  echo "$fails check(s) failed"
  exit 1
fi
echo "every check of STUDY=kindstudies passed"
