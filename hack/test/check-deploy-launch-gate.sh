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
# The session builds the harness from the working tree, and the gate compares HEAD's commit, so an uncommitted change to
# the images' source would replay with code the gate never compared.
# Mutation that turns it red: drop the gate's check of the working tree.
echo 'package internal // edited' >"$R/internal/a.go"
expect "an uncommitted change to the images' source" 1 "uncommitted changes to the images' source or CRDs" HEAD
g -C "$R" checkout -q -- internal/a.go
# go build compiles an untracked file in a package directory too, so an untracked source file is refused like an edit.
# Mutation that turns it red: compare tracked files only.
echo 'package internal // new' >"$R/internal/b.go"
expect "an untracked file in the images' source" 1 "uncommitted changes to the images' source or CRDs" HEAD
rm -f "$R/internal/b.go"
expect "a clean working tree" 0 "deploys main's" HEAD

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

say "the cluster runs the gated commit before a GPU is bought"
# The branch staying put says what Argo CD should run, not what it runs: an Application can be OutOfSync, Degraded, or
# synced at an older commit, and a Pod of the previous build can still be serving.
# The session's GitOps baseline only warns about those, so deploy_cluster_runs decides them for the gated studies.
# Mutations that turn it red: drop the revision comparison; drop the gateway's image comparison; judge Ready Pods only.
record main
sha="$(git -C "$R" rev-parse deploy)"
cat >"$WORK/cluster.py" <<'PY'
import json, sys
sha, digest, edits = sys.argv[1], "sha256:%064d" % int(sys.argv[2]), sys.argv[3:]
if "unreadable" in edits:
    print('error: You must be logged in to the server (Unauthorized)')
    sys.exit(0)
apps = {n: {"sync": "Synced", "health": "Healthy", "revision": sha}
        for n in ("gpu-platform-root", "gpu-platform-crds", "gpu-platform-operator", "gpu-platform-gateway")}
pods = [("gateway", "gateway", {"app.kubernetes.io/component": "gateway"}, digest, "True"),
        ("operator", "manager", {"control-plane": "controller-manager"}, digest, "True")]
for e in edits:
    kind, rest = e.split(":", 1)
    if kind == "drop":
        del apps[rest]
    elif kind == "app":
        name, kv = rest.split(":", 1)
        k, v = kv.split("=", 1)
        apps[name][k] = v
    elif kind in ("pod", "extra"):
        which, kv = rest.split(":", 1)
        k, v = kv.split("=", 1)
        i = [p[0] for p in pods].index(which)
        p = list(pods[i])
        if k == "old":
            p[3], p[4] = "sha256:%064d" % int(v), "False"
        elif k == "digest":
            p[3] = "sha256:%064d" % int(v)
        else:
            p[4] = v
        if kind == "pod":
            pods[i] = tuple(p)
        else:
            pods.append(tuple(p))
items = [{"metadata": {"name": n}, "status": {"sync": {"status": a["sync"], "revision": a["revision"]},
          "health": {"status": a["health"]}}} for n, a in apps.items()]
pod_items = [{"metadata": {"name": f"{w}-{i}", "labels": labels},
              "status": {"phase": "Running",
                         "conditions": [{"type": "Ready", "status": ready}],
                         "containerStatuses": [{"name": c, "imageID": f"registry.example/gpu-platform-{w}@{d}"}]}}
             for i, (w, c, labels, d, ready) in enumerate(pods)]
print(json.dumps({"items": items}))
print("---")
print(json.dumps({"items": pod_items}))
PY
# judge NAME WANT_RC WANT [EDITS...]: deploy_cluster_runs for the deploy tip on a cluster the edits describe.
judge() {
	local name="$1" want_rc="$2" want="$3" out rc
	shift 3
	out="$(python3 "$WORK/cluster.py" "$sha" "$RECORDS" "$@" |
		(cd "$R" && bash -c '. "$1"; deploy_cluster_runs "$2"' _ "$LIB" "$sha") 2>&1)"
	rc=$?
	if [[ "$rc" == "$want_rc" && "$out" == *"$want"* ]]; then
		ok "$name: $(tail -1 <<<"$out" | cut -c1-150)"
	else
		bad "$name: wanted $want_rc with '$want', got $rc: $(head -3 <<<"$out")"
	fi
}
# The runner's Python may be older than 3.12, which first accepted an f-string whose expression reuses its own quote.
# Mutation that turns it red: write a double-quoted string inside one of the judge's f-strings.
nested="$(awk '/^deploy_cluster_runs\(\)/,/^}/' "$LIB" | grep -nE 'f"[^"]*\{[^}]*"' || true)"
[[ -z "$nested" ]] && ok "no f-string in the judge reuses its own quote" || bad "an f-string Python 3.11 cannot parse: $nested"
judge "synced at the gated commit and running its images" 0 "runs the images $sha pins"
judge "the gateway Application synced at another commit" 1 "gpu-platform-gateway is Synced/Healthy at aaaa" \
	app:gpu-platform-gateway:revision=aaaaaaaabbbbbbbbccccccccddddddddeeeeeeee
judge "the operator Application OutOfSync" 1 "gpu-platform-operator is OutOfSync/Healthy" app:gpu-platform-operator:sync=OutOfSync
judge "the CRD Application Degraded" 1 "gpu-platform-crds is Synced/Degraded" app:gpu-platform-crds:health=Degraded
judge "the CRD Application missing" 1 "gpu-platform-crds is absent" drop:gpu-platform-crds
judge "the gateway running the previous build" 1 "gateway-0 runs registry.example/gpu-platform-gateway@sha256:$(printf '%064d' 3)" pod:gateway:digest=3
judge "the operator running the previous build" 1 "operator-1 runs" pod:operator:digest=3
judge "a gateway Pod of the previous build beside the new one" 1 "gateway-2 runs" extra:gateway:digest=3
judge "a gateway Pod of the previous build, no longer Ready, beside the new one" 1 "gateway-2 runs" extra:gateway:old=3
judge "no Ready operator Pod" 1 "no Ready manager container" pod:operator:ready=False
judge "a cluster that could not be read" 1 "could not read" unreadable

say "the session waits for the cluster, bounded, and reads it again at each purchase"
# The wait is bounded because the cluster bills while it waits; the purchase's own read does not wait, because the
# deadline it arms was sized before it.
# Mutations that turn it red: return before the deadline is checked; drop the call from deploy_recheck or prefix_run.
stub="$WORK/stubbin"
mkdir -p "$stub"
cat >"$stub/kubectl" <<'SH'
#!/usr/bin/env bash
# Serves the cluster that the next line of $STUB_PLAN names, one line per read of the Applications.
# The Pods' read that follows answers from the same line, after STUB_SLEEP seconds when that is set.
# STUB_DEAF=apps or pods makes that read ignore SIGTERM and hang, as a kubectl stuck in its credential helper can.
kind=pods
[[ " $* " == *" applications.argoproj.io "* ]] && kind=apps
if [[ "${STUB_DEAF:-}" == "$kind" ]]; then
	trap '' TERM
	exec sleep 25
fi
sleep "${STUB_SLEEP:-0}"
n=$(cat "$STUB_COUNT" 2>/dev/null || echo 0)
if [[ " $* " == *" applications.argoproj.io "* ]]; then
	n=$((n + 1))
	echo "$n" >"$STUB_COUNT"
fi
edits="$(sed -n "${n}p" "$STUB_PLAN")"
[[ -n "$edits" ]] || edits="$(tail -1 "$STUB_PLAN")"
# shellcheck disable=SC2086
out="$(python3 "$STUB_PY" "$STUB_SHA" "$STUB_DIGEST" $edits)"
if [[ " $* " == *" applications.argoproj.io "* ]]; then sed -n 1p <<<"$out"; else sed -n 3p <<<"$out"; fi
SH
chmod +x "$stub/kubectl"
# waits PLAN WAIT: deploy_cluster_wait from the session against a cluster that answers each read with PLAN's next line.
waits() {
	printf '%s\n' "$1" >"$WORK/plan"
	rm -f "$WORK/count"
	(cd "$R" && PATH="$stub:$PATH" STUB_PLAN="$WORK/plan" STUB_COUNT="$WORK/count" STUB_PY="$WORK/cluster.py" STUB_SHA="$sha" \
		STUB_DIGEST="$RECORDS" DEPLOY_SYNC_POLL=1 bash -c '
		. "$1"
		ok() { echo "ok $*"; }
		bad() { echo "bad $*"; }
		log() { echo "log $*"; }
		eval "$(awk "/^deploy_cluster_wait\\(\\)/,/^}/" "$2")"
		CLUSTER=stub DEPLOY_GATED_SHA="$3"
		deploy_cluster_wait "$4"' _ "$LIB" "$SESSION" "$sha" "$2" 2>&1)
}
out="$(waits $'app:gpu-platform-gateway:sync=OutOfSync\nok:x' 20)" && [[ "$out" == *"ok P0:"* ]] &&
	[[ "$(cat "$WORK/count")" == 2 ]] && ok "converges on the second read: $(tail -1 <<<"$out" | cut -c1-120)" ||
	bad "a cluster that converged on its second read was not accepted after two reads: $out"
out="$(waits 'pod:gateway:digest=3' 2)" && bad "a cluster that never converged was accepted: $out" ||
	{ [[ "$out" == *"after 2 s"*"gateway-0 runs"* ]] && ok "bounded: $(tail -1 <<<"$out" | cut -c1-150)" ||
		bad "the refusal does not give the wait and the reason: $out"; }
out="$(waits $'pod:gateway:digest=3\nok:x' 0)" && bad "a read without a wait accepted a cluster still on the previous build: $out" ||
	{ [[ "$(cat "$WORK/count")" == 1 ]] && ok "a purchase's read reads once: $(tail -1 <<<"$out" | cut -c1-120)" ||
		bad "a read without a wait read $(cat "$WORK/count") times"; }
# A read that hangs is cut at the wait's end, not at its own 30 s, because the cluster bills while it waits.
# Mutation that turns it red: give each read its fixed 30 s whatever the wait has left.
start=$SECONDS
out="$(STUB_SLEEP=20 waits 'ok:x' 2)" && bad "a cluster read that hung past the wait was accepted: $out" ||
	{ ((SECONDS - start < 10)) && ok "a hanging read ends with the wait, in $((SECONDS - start)) s" ||
		bad "a hanging read held the wait of 2 s for $((SECONDS - start)) s"; }
# timeout alone only sends SIGTERM, so a read that ignores it would hold the billed cluster past the wait.
# Mutation that turns it red: drop -k from either read.
for deaf in apps pods; do
	start=$SECONDS
	out="$(STUB_DEAF=$deaf waits 'ok:x' 2)" && bad "a $deaf read that ignored SIGTERM was accepted: $out" ||
		{ ((SECONDS - start < 15)) && ok "a $deaf read that ignores SIGTERM is killed, in $((SECONDS - start)) s" ||
			bad "a $deaf read that ignored SIGTERM held a wait of 2 s for $((SECONDS - start)) s"; }
done
# Two reads of 1.5 s each fit one cut of 2 s apiece but not one wait of 2 s, so the Pods' read must get what is left.
# Mutation that turns it red: compute the cut once for both reads.
out="$(STUB_SLEEP=1.5 waits 'ok:x' 2)" && bad "two reads that together outlasted the wait were accepted: $out" ||
	ok "the Pods' read gets only what the Applications' read left: $(tail -1 <<<"$out" | cut -c1-100)"
awk '/^deploy_recheck\(\)/,/^}/' "$SESSION" | grep -q 'deploy_cluster_wait 0' &&
	ok "deploy_recheck reads the cluster once before each purchase" || bad "deploy_recheck does not read the cluster"
first="$(awk '/^prefix_run\(\)/,/^}/' "$SESSION" | grep -n 'deploy_cluster_wait "\$DEPLOY_SYNC_WAIT"\|train_spot_price_gate' | head -1)"
[[ "$first" == *deploy_cluster_wait* ]] && ok "prefix_run waits for the cluster before its first gate" ||
	bad "prefix_run does not wait for the cluster before its price gate: ${first:-no call}"

echo
if ((failures)); then
	echo "check-deploy-launch-gate: $failures failure(s)"
	exit 1
fi
echo "check-deploy-launch-gate: every check passed"
