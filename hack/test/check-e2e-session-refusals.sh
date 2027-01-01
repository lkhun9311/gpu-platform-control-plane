#!/usr/bin/env bash
#
# Runs hack/eks-gitops-session.sh with STUDY=e2e against stub tools, to show what the mode refuses before anything is
# built: a combination with SERVE or KEEP_UP, a TTL short of its waits, a credential that expires first, a dirty tree,
# and missing ECR repositories; and that with all of them in place it goes on to the nightly destroy check.
# OTEL_LOAD=yes is checked the same way: alone, malformed, with a TTL short of its added waits, and over an occupied
# record directory.
#
#   bash hack/test/check-e2e-session-refusals.sh
#
# Every stub fails except the calls named below, so a session that passed every check stops at its first real call
# rather than reach AWS; the test tells the cases apart by the session's own messages.
# The last case runs a copy with the e2e clause removed from the destroy-window guard and checks this test notices.
set -uo pipefail
self="$(readlink -f "$0")"
cd "$(dirname "$0")/../.." || exit 1
# TRAIN makes the session enter a delegated cgroup scope before any check, and under env -i it cannot reach the user
# manager to make one, so the test enters a scope here, as check-train-session-refusals.sh does, and the session
# finds itself already in one.
# shellcheck source=hack/lib/phase-supervisor.sh
. hack/lib/phase-supervisor.sh
phase_supervisor_enter bash "$self" "$@" || exit 1

fails=0
ok() { echo "ok: $*"; }
bad() { echo "FAIL: $*"; fails=$((fails + 1)); }
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
mkdir -p "$work/bin" "$work/home"
cat >"$work/bin/stub" <<'EOF'
#!/usr/bin/env bash
case "$(basename "$0") $*" in
  "kubectl version"* | "helm version"* | "terraform version"* | "aws --version"*) echo stub ;;
  # The credential's expiry, STUB_CRED_MINUTES from now; the default outlives any session here.
  "aws configure export-credentials"*)
    printf '{"Version": 1, "Expiration": "%s"}\n' "$(date -u -d "+${STUB_CRED_MINUTES:-900} minutes" +%Y-%m-%dT%H:%M:%SZ)" ;;
  # The repositories STUB_ECR names, or a refusal when it is unset.
  "aws ecr describe-repositories"*)
    [[ -n "${STUB_ECR:-}" ]] || { echo "stub aws refuses ecr" >&2; exit 1; }
    echo "$STUB_ECR" ;;
  *) echo "stub $(basename "$0") refuses $*" >&2; exit 1 ;;
esac
EOF
chmod +x "$work/bin/stub"
for t in aws terraform kubectl helm gh docker kustomize; do ln -s stub "$work/bin/$t"; done
# git is the real one: the mode reads the tree's state from it.
ln -s "$(command -v git)" "$work/bin/git"

# The session runs from a copy holding only what it sources, committed so its tree is clean.
make_repo() {
  local repo="$1"
  mkdir -p "$repo/hack/lib" "$repo/hack/eks-serve/holdcap-study"
  cp hack/eks-gitops-session.sh "$repo/hack/"
  cp hack/lib/lab-env.sh hack/lib/session-teardown.sh hack/lib/session-lease.sh hack/lib/claim-volumes.sh hack/lib/restart-session.sh hack/lib/phase-supervisor.sh \
    hack/lib/train-session.sh hack/lib/gpu-ttl.sh hack/lib/boundary-gates.sh "$repo/hack/lib/"
  # The lab's coordinates come from outside the repository, so the session's HOME holds a lab file of documented fakes.
  mkdir -p "$work/home/.config/gpuaas" &&
    printf '%s\n' LAB_ACCOUNT=111122223333 STATE_BUCKET=gpu-platform-tfstate-111122223333 \
      STATE_KMS=arn:aws:kms:ap-northeast-2:111122223333:key/00000000-0000-0000-0000-000000000000 >"$work/home/.config/gpuaas/lab.env" &&
    chmod 600 "$work/home/.config/gpuaas/lab.env" || return 1
  cp hack/eks-serve/holdcap-study/lib.sh "$repo/hack/eks-serve/holdcap-study/"
  printf 'ex/\n' >"$repo/.gitignore"
  git -C "$repo" init -q && git -C "$repo" add -A &&
    git -C "$repo" -c user.name=t -c user.email=t@example.invalid commit -qm init
}
repo="$work/repo"
make_repo "$repo"

ALL="gpu-platform-e2e/controller gpu-platform-e2e/gateway gpu-platform-e2e/benchharness gpu-platform-e2e/control-api"

# session <ttl minutes> [VAR=value...]: runs the session with STUDY=e2e until it stops, and prints what it said.
# HOME is a scratch directory and the environment is emptied, so no profile or token of this machine's reaches a tool.
session() {
  local ttl="$1"
  shift
  env -i HOME="$work/home" PATH="$work/bin:/usr/bin:/bin" STUB_CRED_MINUTES="${STUB_CRED_MINUTES:-900}" SESSION_CONFIRM=yes AWS_PROFILE=stub \
    EGRESS_CIDR=192.0.2.1/32 STUDY=e2e TTL_MINUTES="$ttl" EXDIR="$REPO/ex/s-$ttl-$RANDOM" "$@" \
    timeout 60 bash "$REPO/hack/eks-gitops-session.sh" 2>&1
}
REPO="$repo"

out="$(session 70)"
if grep -q "STUDY=e2e needs TTL_MINUTES of at least 85" <<<"$out"; then
  ok "a 70-minute TTL is refused: the default 2,100s harness budget and 3,000s of waits need 85"
else
  bad "a 70-minute TTL was not refused: $(grep -m1 FATAL <<<"$out")"
fi
out="$(session 85 E2E_BUDGET=4000)"
if grep -q "STUDY=e2e needs TTL_MINUTES of at least 117" <<<"$out"; then
  ok "a larger E2E_BUDGET raises the TTL it needs"
else
  bad "E2E_BUDGET=4000 did not raise the TTL needed: $(grep -m1 FATAL <<<"$out")"
fi
out="$(session 85 E2E_BUDGET=soon)"
if grep -q "E2E_BUDGET must be a whole number" <<<"$out"; then
  ok "a budget that is not a number is refused"
else
  bad "E2E_BUDGET=soon was not refused: $(grep -m1 FATAL <<<"$out")"
fi
out="$(session 200 SERVE=yes)"
if grep -q "STUDY=e2e runs on the CPU node and buys nothing" <<<"$out"; then
  ok "SERVE=yes with STUDY=e2e is refused"
else
  bad "SERVE=yes with STUDY=e2e was not refused: $(grep -m1 FATAL <<<"$out")"
fi
out="$(session 200 TRAIN=ddp)"
# TRAIN's own check refuses any STUDY first; either refusal stops the session before anything is built.
if grep -qE "STUDY=e2e runs on the CPU node and buys nothing|TRAIN=ddp with SERVE or STUDY would buy GPUs" <<<"$out"; then
  ok "TRAIN=ddp with STUDY=e2e is refused"
else
  bad "TRAIN=ddp with STUDY=e2e was not refused: $(grep -m1 FATAL <<<"$out")"
fi
out="$(session 85 KEEP_UP=yes)"
if grep -q "STUDY=e2e refuses KEEP_UP=yes" <<<"$out"; then
  ok "KEEP_UP=yes with STUDY=e2e is refused"
else
  bad "KEEP_UP=yes with STUDY=e2e was not refused: $(grep -m1 FATAL <<<"$out")"
fi
# The watchdog's destroy runs with this machine's credential: 85 minutes plus the 40-minute destroy allowance.
out="$(STUB_CRED_MINUTES=100 session 85)"
if grep -q "FATAL: STUDY=e2e: the credential expires in" <<<"$out"; then
  ok "a credential that expires before the watchdog's destroy is refused"
else
  bad "a 100-minute credential was accepted for an 85-minute session: $(grep -m1 FATAL <<<"$out")"
fi
echo dirty >"$repo/untracked.txt"
out="$(session 85)"
rm -f "$repo/untracked.txt"
if grep -q "STUDY=e2e: the working tree has uncommitted changes" <<<"$out"; then
  ok "a dirty tree is refused before anything is built"
else
  bad "a dirty tree was not refused: $(grep -m1 FATAL <<<"$out")"
fi
out="$(session 85)"
if grep -q "STUDY=e2e could not read its ECR repositories" <<<"$out"; then
  ok "repositories the registry does not answer for are refused"
else
  bad "an ECR refusal did not stop the session: $(grep -m1 FATAL <<<"$out")"
fi
out="$(session 85 STUB_ECR="${ALL% *}")"
if grep -q "STUDY=e2e: ECR repository gpu-platform-e2e/control-api is missing" <<<"$out"; then
  ok "a missing fourth repository is named"
else
  bad "three of four repositories were accepted: $(grep -m1 FATAL <<<"$out")"
fi
out="$(session 85 STUB_ECR="$ALL")"
if grep -q "could not read the nightly destroy workflow's state" <<<"$out" && ! grep -q "FATAL: STUDY=e2e" <<<"$out"; then
  ok "with every check met the mode goes on to the nightly destroy check, where the stub gh stops it"
else
  bad "with every check met the session stopped elsewhere: $(grep -m1 FATAL <<<"$out")"
fi
# OTEL_LOAD=yes adds its 1,800 s budget and 1,900 s of waits to the 2,100 s harness and 3,000 s of waits: 147 minutes.
out="$(session 146 OTEL_LOAD=yes STUB_ECR="$ALL")"
if grep -q "STUDY=e2e needs TTL_MINUTES of at least 147" <<<"$out"; then
  ok "OTEL_LOAD=yes raises the TTL STUDY=e2e needs to 147 minutes"
else
  bad "OTEL_LOAD=yes did not raise the TTL needed to 147: $(grep -m1 FATAL <<<"$out")"
fi
out="$(session 147 OTEL_LOAD=yes STUB_ECR="$ALL")"
if grep -q "could not read the nightly destroy workflow's state" <<<"$out" && ! grep -qE "FATAL: (STUDY=e2e|OTEL)" <<<"$out"; then
  ok "with OTEL_LOAD=yes and 147 minutes the mode goes on to the nightly destroy check"
else
  bad "with OTEL_LOAD=yes and 147 minutes the session stopped elsewhere: $(grep -m1 FATAL <<<"$out")"
fi
out="$(session 200 OTEL_LOAD=maybe)"
if grep -q "OTEL_LOAD must be yes or unset" <<<"$out"; then
  ok "OTEL_LOAD=maybe is refused"
else
  bad "OTEL_LOAD=maybe was not refused: $(grep -m1 FATAL <<<"$out")"
fi
out="$(session 200 OTEL_LOAD=yes OTEL_BUDGET=soon)"
if grep -q "OTEL_BUDGET must be a whole number" <<<"$out"; then
  ok "an OTEL_BUDGET that is not a number is refused"
else
  bad "OTEL_BUDGET=soon was not refused: $(grep -m1 FATAL <<<"$out")"
fi
occupied="$repo/ex/occupied"
mkdir -p "$occupied/otel" && echo old >"$occupied/otel/verdict.json"
out="$(env -i HOME="$work/home" PATH="$work/bin:/usr/bin:/bin" STUB_CRED_MINUTES=900 SESSION_CONFIRM=yes AWS_PROFILE=stub \
  EGRESS_CIDR=192.0.2.1/32 STUDY=e2e TTL_MINUTES=200 EXDIR="$occupied" OTEL_LOAD=yes \
  timeout 60 bash "$repo/hack/eks-gitops-session.sh" 2>&1)"
if grep -q "OTEL_LOAD=yes needs an empty .*/otel" <<<"$out"; then
  ok "an otel record directory holding an earlier run's files is refused"
else
  bad "an occupied otel record directory was not refused: $(grep -m1 FATAL <<<"$out")"
fi
out="$(env -i HOME="$work/home" PATH="$work/bin:/usr/bin:/bin" STUB_CRED_MINUTES=900 SESSION_CONFIRM=yes AWS_PROFILE=stub \
  EGRESS_CIDR=192.0.2.1/32 TTL_MINUTES=200 EXDIR="$repo/ex/alone" OTEL_LOAD=yes \
  timeout 60 bash "$repo/hack/eks-gitops-session.sh" 2>&1)"
if grep -q "OTEL_LOAD=yes runs with the end-to-end harness's images, so it needs STUDY=e2e" <<<"$out"; then
  ok "OTEL_LOAD=yes without STUDY=e2e is refused"
else
  bad "OTEL_LOAD=yes without STUDY=e2e was not refused: $(grep -m1 FATAL <<<"$out")"
fi

out="$(env -i HOME="$work/home" PATH="$work/bin:/usr/bin:/bin" SESSION_CONFIRM=yes AWS_PROFILE=stub \
  EGRESS_CIDR=192.0.2.1/32 STUDY=nope EXDIR="$repo/ex/nope" timeout 60 bash "$repo/hack/eks-gitops-session.sh" 2>&1)"
if grep -q "(holdcap, prefixroute, gpucase, release, failover, observe, e2e, sched, late, wronganswers, kindstudies)" <<<"$out"; then
  ok "an unknown study's refusal names e2e among the studies"
else
  bad "an unknown study's refusal does not name e2e: $(grep -m1 FATAL <<<"$out")"
fi

# The mutation: without e2e in the destroy-window guard, the session goes past it to the account check, and the last
# full case above would fail on it.
mutant="$work/mutant"
make_repo "$mutant"
sed -i 's/ || "\$STUDY" == e2e ]]; then/ ]]; then/' "$mutant/hack/eks-gitops-session.sh"
if cmp -s "$repo/hack/eks-gitops-session.sh" "$mutant/hack/eks-gitops-session.sh"; then
  bad "the mutation changed nothing; the guard's text has moved"
else
  git -C "$mutant" -c user.name=t -c user.email=t@example.invalid commit -qam mutate
  REPO="$mutant"
  out="$(session 85 STUB_ECR="$ALL")"
  REPO="$repo"
  if ! grep -q "could not read the nightly destroy workflow's state" <<<"$out"; then
    ok "the mutant without e2e in the destroy guard is caught: $(grep -m1 -o 'FATAL: .*' <<<"$out" | cut -c1-80)"
  else
    bad "the mutant without e2e in the destroy guard still reached the destroy check"
  fi
fi

if ((fails)); then
  echo "$fails check(s) failed"
  exit 1
fi
echo "all checks passed"
