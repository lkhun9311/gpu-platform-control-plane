#!/usr/bin/env bash
# check-deploy-launch-gate.sh — a paid study starts only when the deploy branch runs the code it was launched from.
#
# WHY THIS EXISTS
#
# Argo CD deploys the operator, the gateway and the CRDs from the deploy branch, which CI moves about an hour after a
# promotion to main.
# The session only warned when that branch was behind main, and the pool runner's own check that the CRD has
# spec.routing ran after the cards were billing, so a launch soon after a promotion bought cards for a cluster that
# ran the build before.
# hack/lib/deploy-pin.sh's deploy_launch_gate decides it from Git before anything is bought, and the session calls it
# for STUDY=prefixroute and gpucase.
#
# WHAT IT REFUSES
#
#   - origin with no deploy branch, or one whose operator or gateway pin is not a real digest, such as a branch seeded at
#     main with its placeholders
#   - a deploy branch whose history does not hold main's tip, or whose newest recorded build was rolled back
#   - a deploy branch whose images and CRDs come from other source than the launching checkout's
#   - a deployed InferenceDeployment CRD without spec.routing
#
# WHAT IT DOES NOT ESTABLISH
#
# That Argo CD has synced what the branch holds; the session's GitOps baseline waits for Synced and Healthy.
# That the images the pins name exist; CI records a pin only after it pushed the image.
set -uo pipefail

cd "$(dirname "$0")/../.." || exit 1

failures=0
say() { echo; echo "== $*"; }
ok() { echo "   ok: $*"; }
bad() {
	echo "   FAIL: $*" >&2
	failures=$((failures + 1))
}

LIB="$PWD/hack/lib/deploy-pin.sh"
CRD=config/crd/bases/platform.lkhun9311.github.io_inferencedeployments.yaml
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT
g() { git -c user.name=t -c user.email=t@example.test -c init.defaultBranch=main "$@"; }

# A repository with main's placeholders, a CRD with or without spec.routing, and one Go file standing for the images'
# source; origin is a bare copy of it.
R="$WORK/repo"
mkdir -p "$R/config/manager" "$R/config/gateway" "$R/config/crd/bases" "$R/internal" "$R/docs"
for c in manager:operator gateway:gateway; do
	printf 'images:\n- digest: sha256:%064d\n  name: x\n  newName: pinned-on-deploy-branch.invalid/gpu-platform-%s\n' 0 "${c#*:}" \
		>"$R/config/${c%%:*}/kustomization.yaml"
done
crd() {
	local extra=""
	[[ "$1" == with ]] && extra=$'              routing:\n                type: object\n'
	printf 'spec:\n  versions:\n  - name: v1alpha1\n    schema:\n      openAPIV3Schema:\n        properties:\n          spec:\n            properties:\n              replicas:\n                type: integer\n%s' "$extra" >"$R/$CRD"
}
crd with
echo 'package internal' >"$R/internal/a.go"
g -C "$R" init -q && g -C "$R" add -A && g -C "$R" commit -qm one || exit 1
g clone -q --bare "$R" "$WORK/origin.git" && g -C "$R" remote add origin "$WORK/origin.git" && g -C "$R" fetch -q origin || exit 1

# record MAIN: what CI does after a promotion: main merged into deploy, then a commit that only fills in the pins.
record() {
	local main="$1" n
	# Each build has its own digest, as each image push does.
	RECORDS=$((RECORDS + 1))
	n=$(git -C "$R" rev-parse --short "$main")
	if git -C "$R" rev-parse -q --verify refs/heads/deploy >/dev/null; then
		g -C "$R" checkout -q deploy && g -C "$R" merge -q --no-ff -m "merge $n" "$main"
	else
		g -C "$R" checkout -q -b deploy "$main"
	fi
	for c in manager:operator gateway:gateway; do
		printf 'images:\n- digest: sha256:%064d\n  name: x\n  newName: registry.example/gpu-platform-%s\n' "$RECORDS" "${c#*:}" \
			>"$R/config/${c%%:*}/kustomization.yaml"
	done
	g -C "$R" commit -qam "chore: pin operator and gateway images built from $(git -C "$R" rev-parse "$main")"
	g -C "$R" push -q -f origin deploy && g -C "$R" checkout -q main
}

RECORDS=0

# gate REV: deploy_launch_gate for REV in the repository, its status and output on two lines.
gate() {
	local out rc
	out="$(cd "$R" && bash -c '. "$1"; deploy_launch_gate "$2"' _ "$LIB" "$1" 2>&1)"
	rc=$?
	printf '%s\n%s\n' "$rc" "$out"
}
expect() {
	local name="$1" want_rc="$2" want="$3" res
	res="$(gate "$4")"
	if [[ "$(head -1 <<<"$res")" == "$want_rc" && "$res" == *"$want"* ]]; then
		ok "$name: $(tail -n +2 <<<"$res" | tail -1 | cut -c1-150)"
	else
		bad "$name: wanted $want_rc with '$want': $(tail -n +2 <<<"$res" | head -3)"
	fi
}

say "no deploy branch"
g -C "$R" push -q origin main
expect "origin has no deploy branch" 1 "origin has no deploy branch" main

say "a deploy branch seeded at main, before CI recorded any build"
# Its tree is main's, so its history holds main and its sources match, but both images are the .invalid placeholders.
# Mutation that turns it red: drop the gate's read of the deploy branch's two pins.
g -C "$R" push -q origin main:refs/heads/deploy
expect "a seeded branch with placeholder pins" 1 "the placeholder main and dev carry" main
g -C "$R" push -q origin :refs/heads/deploy
# Only the gateway left as the placeholder, in a commit recorded as a build, so the history checks pass and a gate that
# reads the operator pin alone stays green here.
g -C "$R" checkout -q -b half main &&
	printf 'images:\n- digest: sha256:%064d\n  name: x\n  newName: registry.example/gpu-platform-operator\n' 9 >"$R/config/manager/kustomization.yaml" &&
	g -C "$R" commit -qam "chore: pin operator and gateway images built from $(git -C "$R" rev-parse main)" &&
	g -C "$R" push -q origin half:refs/heads/deploy && g -C "$R" checkout -q main
expect "a gateway pin still the placeholder" 1 "pins no deployable image in config/gateway/kustomization.yaml" main
g -C "$R" push -q origin :refs/heads/deploy && g -C "$R" branch -q -D half

say "a deploy branch that records main's tip"
record main
expect "main itself" 0 "deploys main's" main
g -C "$R" checkout -q -b docs-only main && echo note >"$R/docs/n.md" && g -C "$R" add -A && g -C "$R" commit -qm docs
expect "a docs-only commit above main" 0 "deploys main's" docs-only
g -C "$R" checkout -q main

say "main moved, and CI has not recorded it yet"
echo 'package internal // two' >"$R/internal/a.go" && g -C "$R" commit -qam two && g -C "$R" push -q origin main
expect "the deploy branch is behind main" 1 "does NOT include main's" main

say "recorded, but the launch is from source the images were not built from"
record main
g -C "$R" checkout -q -b dev main && echo 'package internal // three' >"$R/internal/a.go" && g -C "$R" commit -qam three
expect "a launch from a dev commit ahead of main" 1 "not built from this checkout's source" dev
g -C "$R" checkout -q main
expect "main after the record" 0 "deploys main's" main

say "CI recorded a rebuild that this checkout has not fetched"
# ls-remote names the new tip without its objects, so the gate must fetch before it reads the pins there.
# Mutation that turns it red: read the deploy branch's pins before the fetch.
C="$WORK/ci" && g clone -q "$WORK/origin.git" "$C" && g -C "$C" checkout -q deploy &&
	sed -i "s/sha256:[0-9]*/sha256:$(printf '%064d' 77)/" "$C/config/manager/kustomization.yaml" "$C/config/gateway/kustomization.yaml" &&
	g -C "$C" commit -qam "chore: pin operator and gateway images built from $(git -C "$R" rev-parse main)" && g -C "$C" push -q origin deploy
git -C "$R" cat-file -e "$(git -C "$C" rev-parse deploy)" 2>/dev/null && bad "the checkout already holds the CI commit, so this case tests nothing"
expect "a rebuild recorded elsewhere" 0 "deploys main's" main

say "the deployed CRD has no spec.routing"
crd without && g -C "$R" commit -qam "drop routing" && g -C "$R" push -q origin main && record main
expect "a CRD without spec.routing" 1 "has no spec.routing" main

say "a recorded build that was rolled back by hand"
crd with && g -C "$R" commit -qam "routing back" && g -C "$R" push -q origin main && record main
g -C "$R" checkout -q deploy && sed -i "s/sha256:[0-9]*/sha256:$(printf '%064d' 2)/" "$R/config/manager/kustomization.yaml" &&
	g -C "$R" commit -qam "a pin changed by hand" && g -C "$R" push -q origin deploy && g -C "$R" checkout -q main
expect "a deploy tip that is not the newest recorded build" 1 "rolled back or changed by hand" main

say "the deploy branch moves between the gate and the purchase"
# The gate passes minutes before the cards are bought, and Argo CD follows the branch, not the commit the gate read.
# So the session re-reads the branch just before each purchase and refuses when it no longer points at the gated commit.
# Mutation that turns it red: compare with whatever the branch points at now instead of the gated commit.
still() { (cd "$R" && bash -c '. "$1"; deploy_still_at "$2"' _ "$LIB" "$1" 2>&1); }
record main
res="$(gate main)"
gated="$(sed -nE 's/^the deploy branch at ([0-9a-f]{40}) deploys .*/\1/p' <<<"$res")"
[[ -n "$gated" ]] && ok "the gate names the commit it passed: $gated" || bad "the gate's success line names no commit: $res"
out="$(still "$gated")" && [[ "$out" == *"still points at $gated"* ]] && ok "unchanged: $out" || bad "an unchanged branch was refused: $out"
record main
out="$(still "$gated")" && bad "a branch that moved was accepted: $out" ||
	{ [[ "$out" == *"moved from $gated"* ]] && ok "moved: $out" || bad "the refusal does not say it moved: $out"; }
g -C "$R" remote set-url origin "$WORK/no-such-origin.git"
out="$(still "$gated")" && bad "an unreadable origin was accepted: $out" ||
	{ [[ "$out" == *"could not read"* ]] && ok "unreadable: $out" || bad "the refusal does not say origin was unreadable: $out"; }
g -C "$R" remote set-url origin "$WORK/origin.git"

say "the session re-reads the branch before every GPU purchase"
# Every deadline the session arms precedes a scale-up, so each must follow a re-read of the branch.
# Mutation that turns it red: drop one of the session's deploy_recheck calls.
SESSION="$PWD/hack/eks-gitops-session.sh"
missing="$(awk '/deploy_recheck \|\|/ { last = NR } /if ! ttl_arm "\$CLUSTER"/ { n++; if (!last || NR - last > 12) print NR } END { if (!n) print "none" }' "$SESSION")"
[[ -z "$missing" ]] && ok "each ttl_arm follows a deploy_recheck" || bad "ttl_arm without a re-read of the deploy branch before it, at line(s): $missing"
grep -q 'DEPLOY_GATED_SHA="$(sed -nE' "$SESSION" && ok "the session keeps the commit the gate passed" ||
	bad "the session does not keep the commit the gate passed"

echo
if ((failures)); then
	echo "check-deploy-launch-gate: $failures failure(s)"
	exit 1
fi
echo "check-deploy-launch-gate: every check passed"
