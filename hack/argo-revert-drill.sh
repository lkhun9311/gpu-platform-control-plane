#!/usr/bin/env bash
# Records one GitOps promotion and its rollback on a kind cluster of its own, with Argo CD tracking a local git repository.
#
# Why this exists:
# ci.yml's pin step commits the operator and gateway digests straight to main, and Argo CD deploys whatever main pins.
# The way back from a bad pin is therefore another commit, and nothing had shown that a revert commit really returns the
# running Pod to the digest it replaced.
# This drill shows that one round trip, on kind, and records the evidence for each step.
#
# What it does, on a cluster named $CLUSTER that it creates and deletes itself:
#   1. builds the gateway from Dockerfile.gateway as image X, and X plus one LABEL as image Y, and pushes both to a
#      registry container on the kind network, so each has a registry digest the way CI's push gives one;
#   2. serves a bare repository holding a copy of config/gateway through `git daemon` in a container on the kind
#      network, so Argo CD pulls from this machine and nothing touches GitHub;
#      a daemon on the host, at the kind network's gateway address, was tried first and its connections from the
#      repo-server timed out, most likely dropped by the host's firewall, and container-to-container traffic on the
#      bridge does not pass through the host's input rules;
#   3. installs Argo CD from the argo-cd chart at the version infra/aws/argo-bootstrap pins, and applies
#      config/argocd/gateway.yaml with its repoURL changed and nothing else;
#   4. commit A pins X with the same `kustomize edit set image` ci.yml runs, commit B pins Y the same way, and then
#      `git revert B` makes the third commit.
# For each of the three commits it records the commit SHA, the digest that commit pins, the Application's sync
# revision, sync status and health, the digest the gateway Pod is actually running, a smoke request through the
# gateway Service, and the seconds until the Application saw the revision, finished syncing it, and the Pod ran it.
# An in-cluster prober also hits /readyz twice a second for the whole drill, so the gap each Recreate rollout leaves
# is recorded beside the steps.
#
# What it asserts (verdict.txt; `judge DIR` re-scores a run directory with no cluster):
#   - X and Y are two different registry digests;
#   - each commit pins the digest its step expects, and A, B and the revert are three commits in one linear history;
#   - after each commit the Application reports that commit as its sync revision and its last sync, Synced and
#     Healthy, and exactly one gateway Pod is Ready and running the expected digest;
#   - the smoke request was answered at every step: /readyz 200, and an unauthenticated chat completion 401 with the
#     gateway's Bearer challenge, which only the gateway's own request pipeline sends;
#   - the final running digest is X;
#   - the Application's sync history is A, then B, then the revert.
# Convergence seconds and the prober's gaps are recorded, not judged, because one run on kind registers no bound.
#
# PROFILE=ha runs the same round trip on the three-replica profile, config/gateway-ha, which the Application then
# deploys in place of config/gateway, and asks a second question: does a promotion or a revert drop any request.
#   - Redis, the shared store that profile needs, runs beside it at the address the overlay names, as
#     hack/gateway-ha/rehearse-kind.sh runs it; it is not in the overlay, so Argo CD neither deploys nor prunes it;
#   - a stub backend built from Dockerfile.benchharness, an InferenceDeployment naming it, a GPUQuotaPolicy and an API
#     key give the gateway a route, so the load is answered by the gateway's whole pipeline, Redis included;
#   - for every rollout a load client in the cluster sends LOAD_RPS chat completions a second through the gateway
#     Service for LOAD_S seconds, on keep-alive connections, starting before the push and ending after the last old
#     Pod is gone, while the prober keeps asking /readyz on a fresh connection twice a second;
#   - a step converges only when three Pods run the digest and no old Pod is still terminating, because the old Pods'
#     drains are where requests on reused connections used to fail;
#   - REPS repeats the B and revert round trip, so REPS=3 records six rollouts after step A.
# The judge counts failed probes and failed requests per step and passes the profile only when every count is 0 in
# every rollout; step A is the Application's first sync, with no gateway before it, so its counts are shown and not judged.
# A step whose Application keeps an error condition for ERROR_GRACE seconds, or that does not converge in STEP_TIMEOUT,
# stops the drill there and prints the Application's own condition message, rather than waiting on a failure in silence.
#
# What it does not show: anything about EKS, ECR, the app-of-apps root or the other Applications, a CI workflow
# making the commits, a webhook, or a change in behaviour between X and Y, which run the same binary.
# The README written into the run directory says this in full.
#
# Expected runtime: 15 to 30 minutes; PROFILE=ha REPS=3 REFRESH=annotate about 30 to 40.
# The gateway image build takes 2 to 5 minutes (longer with a cold Go module cache), the cluster about 1, and the
# Argo CD install 2 to 4 while it pulls its images.
# Each of the three steps then waits for Argo CD's own refresh, about three minutes by default, unless
# REFRESH=annotate asks for a refresh right after each push, which brings the whole drill to about 12 minutes.
# Expected memory: about 3 GiB on the host while the cluster runs; PROFILE=ha about 4 GiB, with the node capped at 5g.
# The kind node is capped at NODE_MEMORY (4g) and holds Argo CD's seven Pods, the gateway and the prober.
# The image build before the cluster exists peaks at about 1.5 GiB.
# The run refuses to start below MIN_AVAIL_GIB of available memory, because other sessions share this machine.
#
# PROFILE=ha also builds the stub image (2 to 4 minutes) and the load client, and each rollout then takes LOAD_S.
#
# Before the first run: `make kustomize`, because the pin commits use the same kustomize CLI as ci.yml.
#
# Usage:
#   hack/argo-revert-drill.sh              run the drill
#   hack/argo-revert-drill.sh judge DIR    re-judge a run directory, with no cluster
#
# Environment:
#   CLUSTER=argo-revert   the kind cluster to create; it must not exist, and only the cluster this run created is deleted
#   OUT=dir               the run directory (default results/<UTC date>-argo-revert-drill-<UTC time>); it must be empty
#   REFRESH=poll          poll waits for Argo CD's own refresh, as production does with no webhook; annotate asks for one
#   STEP_TIMEOUT=600      seconds each step may take to converge
#   ERROR_GRACE=90        seconds an Application error condition may last before the step fails with its message
#   REG_PORT=5055         the host port the registry container listens on, on 127.0.0.1
#   NODE_MEMORY=4g        the kind node's memory cap
#   MIN_AVAIL_GIB=6       the available memory below which the run refuses to start
#   KEEP=1                leaves the cluster, the registry and the git server up
#   ALLOW_DIRTY=1         runs with uncommitted changes under the paths the drill builds and deploys from
#   PROFILE=single        single deploys config/gateway, one Pod and Recreate; ha deploys config/gateway-ha with Redis
#   REPS=1                how many times the B and revert round trip runs after step A
#   LOAD_RPS=50           ha only: requests per second the load client offers during each rollout
#   LOAD_S                ha only: seconds each rollout's load lasts (150 with REFRESH=annotate, 360 with poll)
#
# Exit 0 is PASS, 1 an assertion that failed, 2 a refusal or a setup failure.
set -uo pipefail

ROOT=$(cd "$(dirname "$0")/.." && pwd) || exit 2

# judge DIR: prints one ok or FAIL line per check and a verdict line, and returns 0 for PASS and 1 for FAIL.
# It reads only the run directory's TSV files, so an archived run can be re-scored without a cluster.
judge() {
  python3 - "$1" <<'PY'
import csv
import json
import os
import re
import sys
from datetime import datetime, timezone

d = sys.argv[1]
oks, fails = [], []
HEX = re.compile(r"^sha256:[0-9a-f]{64}$")
SHA = re.compile(r"^[0-9a-f]{40}$")


def rows(name):
    with open(os.path.join(d, name), newline="") as f:
        return list(csv.DictReader(f, delimiter="\t"))


try:
    images = {r["image"]: r["digest"] for r in rows("images.tsv")}
    steps = rows("steps.tsv")
    history = [r["revision"] for r in rows("history.tsv")]
    # A run from before the profiles existed has no profile.tsv, and it was the single profile with one round trip.
    prof = rows("profile.tsv")[0] if os.path.exists(os.path.join(d, "profile.tsv")) else {}
    profile = prof.get("profile", "single")
    reps = int(prof.get("reps", "1"))
    replicas = prof.get("replicas", "1")
except (OSError, KeyError, ValueError, IndexError, csv.Error) as e:
    print(f"FAIL: the run directory cannot be judged: {e}")
    print("verdict: FAIL")
    sys.exit(1)
if profile not in ("single", "ha") or reps < 1:
    print(f"FAIL: the run directory names profile '{profile}' with {reps} round trips, which this judge does not know")
    print("verdict: FAIL")
    sys.exit(1)

x, y = images.get("X", ""), images.get("Y", "")
if HEX.match(x) and HEX.match(y) and x != y:
    oks.append(f"X {x[:19]} and Y {y[:19]} are two different registry digests")
else:
    fails.append(f"X '{x}' and Y '{y}' are not two different sha256 digests")

# One round trip keeps the names B and revert, so a run from before REPS existed is judged as it was.
expect_names = ["A"]
for r in range(1, reps + 1):
    sfx = "" if reps == 1 else str(r)
    expect_names += [f"B{sfx}", f"revert{sfx}"]
names = [s.get("step", "") for s in steps]
if names != expect_names:
    fails.append(f"the steps are {names}, want {expect_names}")


def want_digest(n):
    return {"A": x}.get(n) or (y if n.startswith("B") else x if n.startswith("revert") else "")


commit = {s.get("step", ""): s.get("commit", "") for s in steps}

for s in steps:
    n = s.get("step", "")
    w = want_digest(n)
    c = s.get("commit", "")
    checks = [
        (SHA.match(c) is not None, f"commit '{c}' is not a full SHA"),
        (s.get("pinned_in_git") == w, f"pinned in git '{s.get('pinned_in_git')}', want '{w}'"),
        (s.get("app_revision") == c, f"Application revision '{s.get('app_revision')}', want the commit"),
        (s.get("op_revision") == c, f"last sync revision '{s.get('op_revision')}', want the commit"),
        (s.get("app_sync") == "Synced", f"sync status '{s.get('app_sync')}', want Synced"),
        (s.get("op_phase") == "Succeeded", f"last sync phase '{s.get('op_phase')}', want Succeeded"),
        (s.get("app_health") == "Healthy", f"health '{s.get('app_health')}', want Healthy"),
        (s.get("gateway_pods") == replicas, f"{s.get('gateway_pods')} gateway Pods, want {replicas}"),
        (s.get("running_digest") == w, f"running digest '{s.get('running_digest')}', want '{w}'"),
        (re.fullmatch(r"[0-9]+(\.[0-9]+)?", s.get("converged_s", "")) is not None,
         f"did not converge: converged_s is '{s.get('converged_s')}', Application condition '{s.get('app_condition', '-')}'"),
        (s.get("smoke_readyz") == "200", f"smoke /readyz answered '{s.get('smoke_readyz')}', want 200"),
        (s.get("smoke_chat") == "401" and s.get("smoke_challenge") == "yes",
         f"smoke chat answered '{s.get('smoke_chat')}' with challenge '{s.get('smoke_challenge')}', want 401 with a Bearer challenge"),
    ]
    bad = [m for good, m in checks if not good]
    pods = "one Pod" if replicas == "1" else f"{replicas} Pods"
    if bad:
        fails.extend(f"{n}: {m}" for m in bad)
    else:
        oks.append(f"{n}: {c[:12]} pins {w[:19]}, Synced, Healthy, {pods} running it, smoke answered, converged in {s['converged_s']} s")

# A linear history is what a revert on main gives; a reset or a force push would also return to X and is not this drill.
parents = {s.get("step", ""): s.get("parent", "") for s in steps}
if names == expect_names:
    broken = [n for prev, n in zip(names, names[1:]) if parents.get(n) != commit.get(prev)]
    if broken:
        fails.append("history is not linear: " + ", ".join(f"{n}'s parent '{parents.get(n)}'" for n in broken))
    else:
        oks.append("each step's parent is the step before it" if reps > 1 else "B's parent is A and the revert's parent is B")
if len({commit.get(n) for n in expect_names}) != len(expect_names):
    fails.append(f"the {len(expect_names)} steps are not {len(expect_names)} different commits")

last = steps[-1] if steps else {}
if last.get("step") == expect_names[-1] and HEX.match(x) and last.get("running_digest") == x:
    oks.append(f"the final running digest is X, {x[:19]}")
else:
    fails.append(f"the final running digest '{last.get('running_digest')}' is not X '{x}'")

seq = []
for r in history:
    if not seq or seq[-1] != r:
        seq.append(r)
expect = [commit.get(n, "") for n in expect_names]
if seq == expect:
    oks.append("the Application's sync history is " + ", ".join(expect_names))
else:
    fails.append(f"the Application's sync history is {[r[:12] for r in seq]}, want {[r[:12] for r in expect]}")


# --- availability, judged for the ha profile only ---------------------------------------------------------------------
def probe_times():
    out = []
    with open(os.path.join(d, "probe.log")) as f:
        for line in f:
            parts = line.split()
            if len(parts) != 3 or parts[1] != "readyz":
                continue
            head, _, frac = parts[0].rstrip("Z").partition(".")
            t = datetime.strptime(head, "%Y-%m-%dT%H:%M:%S").replace(tzinfo=timezone.utc).timestamp()
            out.append((t + float("0." + (frac or "0")), parts[2]))
    return out


avail = []
if profile == "ha":
    try:
        probes = probe_times()
        windows = {r["step"]: (float(r["start_epoch"]), float(r["end_epoch"])) for r in rows("timing.tsv")}
    except (OSError, KeyError, ValueError, csv.Error) as e:
        probes, windows = None, {}
        fails.append(f"availability cannot be read: {e}")
    rollouts = expect_names[1:]
    zero = probes is not None
    for n in expect_names:
        if probes is None:
            break
        a, b = windows.get(n, (None, None))
        if a is None:
            fails.append(f"{n}: no timing window, so its probes and requests cannot be counted")
            zero = False
            continue
        win = [c for t, c in probes if a <= t <= b]
        pf = sum(1 for c in win if c != "200")
        line = f"{n}: probes {len(win)}, failed {pf}"
        if n == "A":
            avail.append(line + "; first sync, with no gateway before it, so not judged")
            continue
        problems = []
        if not win:
            problems.append("no probe fell in the step")
        if pf:
            problems.append(f"{pf} failed probe(s)")
        try:
            with open(os.path.join(d, "load", f"{n}.meta.json")) as f:
                meta = json.load(f)
            outcomes = {}
            with open(os.path.join(d, "load", f"{n}.jsonl")) as f:
                for raw in f:
                    o = json.loads(raw).get("outcome", "?")
                    outcomes[o] = outcomes.get(o, 0) + 1
        except (OSError, ValueError) as e:
            avail.append(line + f"; load unreadable: {e}")
            problems.append("its load cannot be read")
            fails.append(f"{n}: not zero-downtime: " + "; ".join(problems))
            zero = False
            continue
        total = sum(outcomes.values())
        failed = total - outcomes.get("completed", 0)
        by = {k: v for k, v in sorted(outcomes.items()) if k != "completed"}
        ls = float(meta.get("start_unix_ms", 0)) / 1000
        le = ls + float(meta.get("step_s", 0))
        covered = ls <= a and le >= b
        line += f"; requests {total}, failed {failed}" + (f" {json.dumps(by, sort_keys=True)}" if by else "")
        line += f"; load {ls:.3f} to {le:.3f}, step {a:.3f} to {b:.3f}, covered {'yes' if covered else 'no'}"
        avail.append(line)
        if total == 0:
            problems.append("the load sent no request")
        if failed:
            problems.append(f"{failed} failed request(s) {json.dumps(by, sort_keys=True)}")
        if meta.get("interrupted") or meta.get("rows_written") != meta.get("rows_expected") or total != meta.get("rows_expected"):
            problems.append(f"the load was cut short: {total} rows read, {meta.get('rows_written')} written, "
                            f"{meta.get('rows_expected')} expected, interrupted {meta.get('interrupted')}")
        if not covered:
            problems.append("the load did not run over the whole step, so a failure outside it would not be counted")
        if problems:
            fails.append(f"{n}: not zero-downtime: " + "; ".join(problems))
            zero = False
    if zero:
        oks.append(f"zero-downtime: every probe and every request was answered in all {len(rollouts)} rollouts")

for m in oks:
    print(f"ok: {m}")
for m in fails:
    print(f"FAIL: {m}")
for m in avail:
    print(f"availability: {m}")
if profile == "ha":
    print("zero-downtime:", "yes" if any(m.startswith("zero-downtime:") for m in oks) else "no")
print("verdict:", "FAIL" if fails else "PASS")
sys.exit(1 if fails else 0)
PY
}

case "${1:-}" in
  judge)
    if [ $# -ne 2 ] || [ ! -d "$2" ]; then
      echo "usage: $0 judge RUN_DIR" >&2
      exit 2
    fi
    judge "$2"
    exit $?
    ;;
  "") ;;
  *)
    echo "usage: $0 [judge RUN_DIR]" >&2
    exit 2
    ;;
esac

# shellcheck source=hack/lib/kind-owned.sh
. "$ROOT/hack/lib/kind-owned.sh" || exit 2
cd "$ROOT" || exit 2
export PATH="$ROOT/bin:$PATH"

CLUSTER=${CLUSTER:-argo-revert}
KCTX=kind-$CLUSTER
NODE=$CLUSTER-control-plane
# Every image is pinned by digest, so two runs of this drill differ only in what the drill changes.
NODE_IMAGE=kindest/node:v1.35.8@sha256:07b2536e30b803ed61d1677a79df6115f798ce64c80f9e22f6ed45afd09323c0
REG_IMAGE=registry:3@sha256:66d78699d82f4e3d727920a71d4eea2fca96629a9179a92e3e5374c93283fdf5
PROBE_IMAGE=curlimages/curl:8.11.1@sha256:c1fe1679c34d9784c1b0d1e5f62ac0a79fca01fb6377cdd33e90473c6f9f9a69
# The git server runs the Argo CD image, because it ships git-daemon and alpine/git does not.
GIT_IMAGE=quay.io/argoproj/argocd:v2.13.0@sha256:5806aac0c6e4d04aeeb385a218cfeaeb4daaab9bfbc2b41f908788eb5b3d2909
ARGO_CHART_REPO=https://argoproj.github.io/argo-helm
ARGO_VARS=infra/aws/argo-bootstrap/variables.tf
REG_NAME=$CLUSTER-registry
GIT_NAME=$CLUSTER-git
REG_PORT=${REG_PORT:-5055}
REFRESH=${REFRESH:-poll}
STEP_TIMEOUT=${STEP_TIMEOUT:-600}
ERROR_GRACE=${ERROR_GRACE:-90}
PROFILE=${PROFILE:-single}
REPS=${REPS:-1}
# The ha profile adds three gateways, Redis, the stub and the load client to Argo CD's seven Pods, so it gets a larger node.
if [ "$PROFILE" = ha ]; then
  NODE_MEMORY=${NODE_MEMORY:-5g}
  MIN_AVAIL_GIB=${MIN_AVAIL_GIB:-7}
else
  NODE_MEMORY=${NODE_MEMORY:-4g}
  MIN_AVAIL_GIB=${MIN_AVAIL_GIB:-6}
fi
LOAD_RPS=${LOAD_RPS:-50}
# Each rollout's load must outlast Argo CD finding the commit, so it is longer when the drill waits for the poll.
# gwha-run-2's rolling restart of three Pods on kind reported complete 33 s after it began, and the last old Pod's
# preStop, linger and drain come after that, so 150 s after an annotate refresh leaves a margin of more than a minute.
if [ "$REFRESH" = annotate ]; then LOAD_S=${LOAD_S:-150}; else LOAD_S=${LOAD_S:-360}; fi
# The load starts this long before the push, so the steady state before the rollout is in the rows too.
LOAD_LEAD=5
STAMP=$(date -u +%Y%m%dT%H%M%SZ)
OUT=${OUT:-results/$(date -u +%Y-%m-%d)-argo-revert-drill-${STAMP#*T}}
NS=gpu-platform-control-plane-system
APP=gpu-platform-gateway
PROBE_NS=argo-revert-probe
SVC_URL=http://gateway.$NS.svc:8080
IMG_LOCAL=argo-revert-drill/gateway
IMG_REPO=localhost:$REG_PORT/gateway-drill
STUB_LOCAL=argo-revert-drill/stub
STUB_REPO=localhost:$REG_PORT/stub-drill
# The Redis hack/gateway-ha/rehearse-kind.sh runs, by the same digest, so the store under both measurements is one build.
REDIS_IMAGE=docker.io/library/redis:7.4.7-alpine@sha256:02f2cc4882f8bf87c79a220ac958f58c700bdec0dfb9b9ea61b62fb0e8f1bfcf
SERVE_NS=argo-revert-serving
if [ "$PROFILE" = ha ]; then APP_PATH=config/gateway-ha; REPLICAS=3; else APP_PATH=config/gateway; REPLICAS=1; fi
# Containers this run starts carry this label, so the teardown removes those and never one that only shares a name.
RUN_LABEL=argo-revert-drill.run=$KO_RUN_ID

# A refusal happens before anything exists, so it writes nothing, not even the run directory.
refuse() {
  echo "argo-revert-drill: refusing: $*" >&2
  exit 2
}

# --- refusals, before anything is built or created ------------------------------------------------------------------
case $REFRESH in poll | annotate) ;; *) refuse "REFRESH=$REFRESH; want poll or annotate" ;; esac
case $PROFILE in single | ha) ;; *) refuse "PROFILE=$PROFILE; want single or ha" ;; esac
for v in REG_PORT STEP_TIMEOUT ERROR_GRACE MIN_AVAIL_GIB REPS LOAD_RPS LOAD_S; do
  [[ ${!v} =~ ^[0-9]+$ ]] || refuse "$v=${!v} is not a whole number"
done
[ "$REPS" -ge 1 ] || refuse "REPS=$REPS; at least one round trip is needed"
if [ "$PROFILE" = ha ]; then
  [ "$LOAD_RPS" -ge 1 ] || refuse "LOAD_RPS=$LOAD_RPS; a rollout with no load shows nothing about requests"
  # A load shorter than the push lead plus a rollout cannot cover the step, and the judge would fail every one.
  [ "$LOAD_S" -ge 60 ] || refuse "LOAD_S=$LOAD_S; under 60 s cannot cover a rollout of three Pods"
fi
if [ -e "$OUT" ] && [ -n "$(ls -A "$OUT" 2>/dev/null)" ]; then
  refuse "$OUT already holds files; a run directory records one run"
fi
tools=(docker kind kubectl helm kustomize jq git python3 curl ss awk)
# go builds the load client, which runs in the cluster only in the ha profile.
[ "$PROFILE" = ha ] && tools+=(go)
for tool in "${tools[@]}"; do
  command -v "$tool" >/dev/null || refuse "missing tool $tool (kustomize comes from make kustomize)"
done

# The chart version is read from the Terraform that installs Argo CD on EKS, so the drill cannot drift from it.
ARGO_CHART=$(awk '/variable "argocd_chart_version"/ { f = 1 } f && /default[[:space:]]*=/ { gsub(/.*=[[:space:]]*"|".*/, ""); print; exit }' "$ARGO_VARS" 2>/dev/null)
[[ $ARGO_CHART =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] || refuse "could not read argocd_chart_version's default from $ARGO_VARS (got '$ARGO_CHART')"

# The archive names a commit as the source of image X and of the manifests, which is false with these paths edited.
DIRTY_PATHS=(cmd internal go.mod go.sum Dockerfile.gateway config/gateway config/argocd/gateway.yaml config/crd
  hack/argo-revert-drill.sh hack/lib/kind-owned.sh "$ARGO_VARS")
[ "$PROFILE" = ha ] && DIRTY_PATHS+=(config/gateway-ha Dockerfile.benchharness experiments/gateway-ha/loadgen)
dirty=$(git status --porcelain -- "${DIRTY_PATHS[@]}" 2>&1) || refuse "git status failed: $dirty"
if [ -n "$dirty" ] && [ "${ALLOW_DIRTY:-0}" != 1 ]; then
  refuse "uncommitted changes under the paths the drill builds and deploys from, so no commit names what ran: $(tr '\n' ' ' <<<"$dirty")"
fi

avail_kib=$(awk '/^MemAvailable:/ { print $2 }' /proc/meminfo 2>/dev/null)
[[ $avail_kib =~ ^[0-9]+$ ]] || refuse "could not read MemAvailable from /proc/meminfo"
if [ $((avail_kib / 1048576)) -lt "$MIN_AVAIL_GIB" ]; then
  refuse "$((avail_kib / 1048576)) GiB available, below MIN_AVAIL_GIB=$MIN_AVAIL_GIB; another cluster may be running"
fi

# ss's own failure is a refusal, because an empty listing read as "nothing listens" would pass every port.
listening=$(ss -ltnH 2>&1) || refuse "ss could not list listening sockets: $listening"
if awk '{ print $4 }' <<<"$listening" | grep -qE "[:.]$REG_PORT\$"; then
  refuse "port $REG_PORT is already listening; set REG_PORT"
fi

for name in "$REG_NAME" "$GIT_NAME"; do
  found=$(docker ps -a -q --filter "name=^/${name}\$" 2>&1) || refuse "docker could not list containers: $found"
  [ -z "$found" ] || refuse "a container named $name already exists and this run did not create it"
done

rc=0
ko_listed "$CLUSTER" || rc=$?
case $rc in
  0) refuse "a kind cluster named $CLUSTER already exists; this run neither uses nor deletes a cluster it did not create" ;;
  2) refuse "kind could not list its clusters" ;;
esac

# --- the run --------------------------------------------------------------------------------------------------------
mkdir -p "$OUT" || refuse "could not create $OUT"
OUT_ABS=$(cd "$OUT" && pwd) || refuse "could not resolve $OUT"
LOG=$OUT/log.txt
# Credentials and scratch repositories stay out of the run directory, which is meant to be committed.
WORK=$(mktemp -d "${TMPDIR:-/tmp}/argo-revert-drill.XXXXXX") || refuse "mktemp failed"
KUBECONFIG=$WORK/kubeconfig
export KUBECONFIG
CLONE=$WORK/clone
SRV=$WORK/srv
OWN_CLUSTER=0
BUILT=0

now() { date +%s.%N; }
since() { awk -v a="$(now)" -v b="$1" 'BEGIN { printf "%.3f", a - b }'; }
log() { echo "$(date -u +%H:%M:%S) $*" | tee -a "$LOG"; }
run() {
  echo "+ $*" >>"$LOG"
  "$@" >>"$LOG" 2>&1
}
k() { kubectl --context "$KCTX" --request-timeout=30s "$@"; }
g() { git -C "$CLONE" "$@"; }

write_setup_failed_readme() {
  cat >"$OUT/README.md" <<EOF
# GitOps promotion and rollback drill on kind: setup failed

The run of \`hack/argo-revert-drill.sh\` at commit \`$(git rev-parse HEAD)\` stopped before the drill could finish.
It stopped at: $1.
Nothing about promotion or rollback was shown by this run.
\`log.txt\` holds the commands and their output.
EOF
}

die() {
  log "SETUP FAILED at: $*"
  printf 'verdict: SETUP-FAILED at %s\n' "$*" >"$OUT/verdict.txt"
  write_setup_failed_readme "$*"
  tail -20 "$LOG" >&2
  exit 2
}

teardown() {
  if [ "${KEEP:-0}" = 1 ]; then
    log "KEEP=1: leaving cluster $CLUSTER, containers $REG_NAME and $GIT_NAME, and $WORK, which $GIT_NAME serves"
    return
  fi
  local id
  for id in $(docker ps -a -q --filter "label=$RUN_LABEL" 2>>"$LOG"); do
    docker rm -f -v "$id" >>"$LOG" 2>&1 || log "teardown: could not remove container $id"
  done
  if [ "$OWN_CLUSTER" = 1 ]; then
    ko_delete "$CLUSTER" "$KO_MARK" "$KUBECONFIG" >>"$LOG" 2>&1 || log "teardown: could not delete $CLUSTER"
  fi
  if [ "$BUILT" = 1 ]; then
    docker image rm "$IMG_LOCAL:x-$STAMP" "$IMG_LOCAL:y-$STAMP" "$IMG_REPO:x-$STAMP" "$IMG_REPO:y-$STAMP" >>"$LOG" 2>&1 || true
    if [ "$PROFILE" = ha ]; then
      docker image rm "$STUB_LOCAL:s-$STAMP" "$STUB_REPO:s-$STAMP" >>"$LOG" 2>&1 || true
    fi
  fi
  rm -rf -- "$WORK"
}
trap teardown EXIT
# An interrupt or a TERM becomes an ordinary exit, so the EXIT trap runs and the cluster does not outlive the run.
trap 'exit 130' INT TERM

log "argo-revert-drill: cluster $CLUSTER, run directory $OUT, Argo CD chart $ARGO_CHART, REFRESH=$REFRESH, PROFILE=$PROFILE, REPS=$REPS"
{
  echo "commit=$(git rev-parse HEAD)"
  echo "dirty_paths=$(grep -c . <<<"$dirty")"
  echo "started_utc=$STAMP"
  echo "cluster=$CLUSTER node_image=$NODE_IMAGE node_memory=$NODE_MEMORY"
  echo "argo_chart=argo-cd $ARGO_CHART from $ARGO_CHART_REPO, read from $ARGO_VARS"
  echo "registry_image=$REG_IMAGE probe_image=$PROBE_IMAGE"
  echo "refresh=$REFRESH step_timeout=$STEP_TIMEOUT"
  echo "profile=$PROFILE reps=$REPS app_path=$APP_PATH replicas=$REPLICAS"
  [ "$PROFILE" = ha ] && echo "load_rps=$LOAD_RPS load_s=$LOAD_S load_lead_s=$LOAD_LEAD redis_image=$REDIS_IMAGE go=$(go version 2>&1)"
  echo "kind=$(kind version 2>&1)"
  echo "kubectl=$(kubectl version --client -o json 2>/dev/null | jq -r '.clientVersion.gitVersion' 2>/dev/null)"
  echo "helm=$(helm version --short 2>&1)"
  echo "kustomize=$(kustomize version 2>&1)"
  echo "docker=$(docker version --format '{{.Server.Version}}' 2>&1)"
  echo "git=$(git --version)"
  echo "other_kind_clusters=$(kind get clusters 2>/dev/null | grep -vx -- "$CLUSTER" | tr '\n' ' ')"
} >"$OUT/provenance.txt"
# The judge reads the profile from here, so a run is re-judged against what it ran and not against today's defaults.
printf 'profile\treps\treplicas\tload_rps\tload_s\n%s\t%s\t%s\t%s\t%s\n' "$PROFILE" "$REPS" "$REPLICAS" "$LOAD_RPS" "$LOAD_S" \
  >"$OUT/profile.tsv"

log "== images X and Y"
BUILT=1
run docker build -f Dockerfile.gateway -t "$IMG_LOCAL:x-$STAMP" . || die "build image X from Dockerfile.gateway"
# Y is X with one label, so the two digests differ while the binary, and so every answer the smoke reads, is the same.
printf 'FROM %s\nLABEL drill.variant=y\n' "$IMG_LOCAL:x-$STAMP" | run docker build -t "$IMG_LOCAL:y-$STAMP" - ||
  die "build image Y"
if [ "$PROFILE" = ha ]; then
  # The stub is the backend the load is routed to; it is built from this commit so no other build answers the requests.
  run docker build -f Dockerfile.benchharness -t "$STUB_LOCAL:s-$STAMP" . || die "build the stub from Dockerfile.benchharness"
  # Static, because it runs in the Redis image, which has a shell and no Go runtime.
  CGO_ENABLED=0 run go build -buildvcs=false -o "$WORK/loadgen" ./experiments/gateway-ha/loadgen || die "build the load client"
fi

log "== cluster $CLUSTER"
cat >"$WORK/kind.yaml" <<EOF
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
# containerd reads per-registry hosts files from here, which is how the node reaches the registry container by name.
containerdConfigPatches:
- |-
  [plugins."io.containerd.grpc.v1.cri".registry]
    config_path = "/etc/containerd/certs.d"
nodes:
- role: control-plane
  image: $NODE_IMAGE
EOF
run ko_create "$CLUSTER" "$KO_MARK" --config "$WORK/kind.yaml" --kubeconfig "$KUBECONFIG" --wait 120s || die "kind create $CLUSTER"
OWN_CLUSTER=1
# Other sessions share this machine, so the node is capped rather than left to grow.
run docker update --memory "$NODE_MEMORY" --memory-swap "$NODE_MEMORY" "$NODE" || die "cap the node's memory"

log "== registry $REG_NAME"
run docker run -d --restart=no --name "$REG_NAME" --label "$RUN_LABEL" --network kind \
  -p "127.0.0.1:$REG_PORT:5000" "$REG_IMAGE" || die "start the registry container"
run docker exec "$NODE" mkdir -p "/etc/containerd/certs.d/localhost:$REG_PORT" || die "make the node's registry hosts directory"
printf '[host."http://%s:5000"]\n' "$REG_NAME" |
  run docker exec -i "$NODE" cp /dev/stdin "/etc/containerd/certs.d/localhost:$REG_PORT/hosts.toml" ||
  die "point the node at the registry"
ready=0
for _ in $(seq 1 30); do
  curl -sf -o /dev/null "http://127.0.0.1:$REG_PORT/v2/" && { ready=1; break; }
  sleep 1
done
[ "$ready" = 1 ] || die "the registry did not answer on 127.0.0.1:$REG_PORT"

# push_digest TAG SOURCE [REPO]: pushes SOURCE as REPO:TAG, IMG_REPO by default, and prints the digest the registry
# itself serves for it.
# The registry's answer is used rather than docker's, because it is the digest the node resolves when it pulls.
push_digest() {
  local tag=$1 src=$2 repo=${3:-$IMG_REPO} d
  run docker tag "$src" "$repo:$tag" || return 1
  run docker push "$repo:$tag" || return 1
  d=$(curl -sfI \
    -H "Accept: application/vnd.oci.image.index.v1+json" \
    -H "Accept: application/vnd.docker.distribution.manifest.list.v2+json" \
    -H "Accept: application/vnd.oci.image.manifest.v1+json" \
    -H "Accept: application/vnd.docker.distribution.manifest.v2+json" \
    "http://127.0.0.1:$REG_PORT/v2/${repo#*/}/manifests/$tag" | tr -d '\r' |
    awk -F': ' 'tolower($1) == "docker-content-digest" { print $2 }')
  [[ $d =~ ^sha256:[0-9a-f]{64}$ ]] || return 1
  echo "$d"
}
X=$(push_digest "x-$STAMP" "$IMG_LOCAL:x-$STAMP") || die "push X and read its registry digest"
Y=$(push_digest "y-$STAMP" "$IMG_LOCAL:y-$STAMP") || die "push Y and read its registry digest"
[ "$X" != "$Y" ] || die "X and Y have the same digest $X, so the drill could not tell them apart"
printf 'image\tdigest\treference\tsource\nX\t%s\t%s@%s\tDockerfile.gateway at %s\nY\t%s\t%s@%s\tX plus LABEL drill.variant=y\n' \
  "$X" "$IMG_REPO" "$X" "$(git rev-parse HEAD)" "$Y" "$IMG_REPO" "$Y" >"$OUT/images.tsv"
log "X=$X Y=$Y"
# Both are pulled now, so each step's time is Argo CD and the rollout, not a registry transfer that ECR would not match.
for d in "$X" "$Y"; do
  run docker exec "$NODE" crictl pull "$IMG_REPO@$d" || die "pull $IMG_REPO@$d onto the node"
done
if [ "$PROFILE" = ha ]; then
  S=$(push_digest "s-$STAMP" "$STUB_LOCAL:s-$STAMP" "$STUB_REPO") || die "push the stub and read its registry digest"
  printf 'S\t%s\t%s@%s\tDockerfile.benchharness at %s\n' "$S" "$STUB_REPO" "$S" "$(git rev-parse HEAD)" >>"$OUT/images.tsv"
  run docker exec "$NODE" crictl pull "$STUB_REPO@$S" || die "pull the stub onto the node"
  run docker exec "$NODE" crictl pull "$REDIS_IMAGE" || die "pull Redis onto the node"
fi

log "== local git repository"
mkdir -p "$SRV" || die "make $SRV"
run git init -q --bare -b main "$SRV/drill.git" || die "git init the bare repository"
run git clone -q "$SRV/drill.git" "$CLONE" || die "clone the bare repository"
run g config user.name argo-revert-drill || die "set the drill's git identity"
run g config user.email argo-revert-drill@localhost || die "set the drill's git identity"
mkdir -p "$CLONE/config" && cp -r config/gateway "$CLONE/config/gateway" || die "copy config/gateway"
# The overlay names its base as ../gateway, so both directories go into the repository Argo CD reads.
if [ "$PROFILE" = ha ]; then
  cp -r config/gateway-ha "$CLONE/config/gateway-ha" || die "copy config/gateway-ha"
fi
run g add -A || die "stage the seed"
run g commit -q -m "chore: seed the gateway manifests from $(git rev-parse --short=12 HEAD)" || die "commit the seed"
run g push -q origin main || die "push the seed"
# The server runs as this user, so the bind-mounted repository is owned by the reader and git's ownership check passes.
# It is read-only because serving a fetch never writes, and the drill's own pushes go to the same directory from the host.
run docker run -d --restart=no --name "$GIT_NAME" --label "$RUN_LABEL" --network kind --user "$(id -u):$(id -g)" \
  -e HOME=/tmp -v "$SRV:/srv/git:ro" --entrypoint git "$GIT_IMAGE" \
  daemon --export-all --reuseaddr --base-path=/srv/git --listen=0.0.0.0 --port=9418 /srv/git || die "start the git server container"
GIT_IP=$(docker inspect -f '{{(index .NetworkSettings.Networks "kind").IPAddress}}' "$GIT_NAME" 2>>"$LOG")
[[ $GIT_IP =~ ^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+$ ]] || die "read the git server's address on the kind network (got '$GIT_IP')"
# By address, because the Pods' DNS does not resolve docker's container names.
REPO_URL=git://$GIT_IP/drill.git
# Two checks before Argo CD is involved, so an unreachable server is a setup failure named here and not a stalled step.
# The first fetches from another container on the kind network, which shows the daemon serves the repository.
# The second opens a connection from the node, whose network namespace the repo-server's traffic leaves through.
served=0
for _ in $(seq 1 10); do
  run docker run --rm --label "$RUN_LABEL" --network kind --user "$(id -u):$(id -g)" -e HOME=/tmp --entrypoint git \
    "$GIT_IMAGE" ls-remote "$REPO_URL" main && { served=1; break; }
  sleep 1
done
[ "$served" = 1 ] || die "the git server does not serve $REPO_URL on the kind network"
run docker exec "$NODE" timeout 5 bash -c "exec 3<>/dev/tcp/$GIT_IP/9418" || die "the node cannot reach the git server at $GIT_IP:9418"

log "== Argo CD (argo-cd chart $ARGO_CHART), CRDs, prober"
run helm --kubeconfig "$KUBECONFIG" --kube-context "$KCTX" install argo-cd argo-cd --repo "$ARGO_CHART_REPO" \
  --version "$ARGO_CHART" -n argocd --create-namespace --wait --timeout 10m || die "install Argo CD"
# The gateway's cache watches the platform's custom resources and reports ready only after it syncs them.
kustomize build config/crd 2>>"$LOG" | run k apply --server-side -f - || die "apply the CRDs"
run k create namespace "$PROBE_NS" || die "create $PROBE_NS"
# The prober asks from inside the cluster, through the Service, because a port-forward hides what a client sees.
k apply -f - >>"$LOG" 2>&1 <<EOF || die "create the prober"
apiVersion: v1
kind: Pod
metadata:
  name: prober
  namespace: $PROBE_NS
spec:
  terminationGracePeriodSeconds: 1
  containers:
  - name: curl
    image: $PROBE_IMAGE
    command: ["/bin/sh", "-c"]
    args:
    - |
      while :; do
        echo "readyz \$(curl -s -o /dev/null -m 1 -w '%{http_code}' $SVC_URL/readyz)"
        sleep 0.5
      done
EOF
run k -n "$PROBE_NS" wait --for=condition=Ready pod/prober --timeout=180s || die "the prober did not become Ready"
# Found by the chart's component label, because the object's name depends on how the chart shortens the release name.
CONTROLLER=$(k -n argocd get statefulset -l app.kubernetes.io/component=application-controller -o name 2>>"$LOG" | head -1)
[ -n "$CONTROLLER" ] || die "find the Argo CD application controller"
{
  echo "argo_chart=$ARGO_CHART"
  echo "controller_image=$(k -n argocd get "$CONTROLLER" -o jsonpath='{.spec.template.spec.containers[0].image}' 2>&1)"
  echo "argocd-cm=$(k -n argocd get cm argocd-cm -o json 2>&1 | jq -c '.data // {}' 2>&1)"
  echo "argocd-cmd-params-cm=$(k -n argocd get cm argocd-cmd-params-cm -o json 2>&1 | jq -c '.data // {}' 2>&1)"
} >"$OUT/argocd-settings.txt"

# ha_setup: what the three-replica profile needs beside the Application: Redis at the address the overlay names, an API
# key, a tenant and a route to a stub backend, and a load client.
# None of it carries Argo CD's tracking label, so the Application's prune never removes it.
ha_setup() {
  run k create namespace "$NS" || return 1
  run k create namespace "$SERVE_NS" || return 1
  run k -n "$NS" create secret generic gateway-api-keys --from-literal=key-drill=tenant-drill || return 1
  k apply -f - >>"$LOG" 2>&1 <<EOF || return 1
apiVersion: apps/v1
kind: Deployment
metadata: {name: gateway-redis, namespace: $NS}
spec:
  replicas: 1
  selector: {matchLabels: {app: drill-redis}}
  template:
    metadata: {labels: {app: drill-redis}}
    spec:
      containers:
        - name: redis
          image: $REDIS_IMAGE
          imagePullPolicy: IfNotPresent
          args: ["--save", "", "--appendonly", "no"]
          ports: [{containerPort: 6379, name: redis}]
          readinessProbe: {tcpSocket: {port: 6379}, periodSeconds: 1}
---
apiVersion: v1
kind: Service
metadata: {name: gateway-redis, namespace: $NS}
spec:
  selector: {app: drill-redis}
  ports: [{name: redis, port: 6379, targetPort: redis}]
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: stub, namespace: $SERVE_NS}
spec:
  replicas: 2
  selector: {matchLabels: {app: drill-stub}}
  template:
    metadata: {labels: {app: drill-stub}}
    spec:
      containers:
        - name: stub
          image: $STUB_REPO@$S
          imagePullPolicy: IfNotPresent
          args: ["--model", "stub", "--tokens", "8", "--ttft-ms", "20", "--itl-ms", "5"]
          ports: [{containerPort: 8090, name: http}]
          readinessProbe: {tcpSocket: {port: 8090}, periodSeconds: 1}
---
apiVersion: v1
kind: Service
metadata: {name: stub, namespace: $SERVE_NS}
spec:
  selector: {app: drill-stub}
  ports: [{name: http, port: 8090, targetPort: http}]
---
# The gateway routes model stub to the Service named after this object; no operator runs, so nothing else reads it.
apiVersion: platform.lkhun9311.github.io/v1
kind: InferenceDeployment
metadata: {name: stub, namespace: $SERVE_NS}
spec:
  model: {name: stub, storageUri: "stub://profile?tokens=8&ttft-ms=20&itl-ms=5"}
  image: $STUB_REPO@$S
  gpuCount: 0
  replicas: 2
  port: 8090
---
# A limit far above the load, so a refusal in the rows is the rollout's doing and not the tenant's limit.
apiVersion: platform.lkhun9311.github.io/v1
kind: GPUQuotaPolicy
metadata: {name: argo-revert-drill-tenant}
spec:
  tenant: tenant-drill
  targetNamespace: $SERVE_NS
  limits: {gpuCount: 1}
  rateLimit: {requestsPerMinute: 2000000000, burst: 1000000}
---
apiVersion: v1
kind: Pod
metadata: {name: client, namespace: $PROBE_NS}
spec:
  terminationGracePeriodSeconds: 1
  containers:
    - name: client
      # The Redis image is reused for its shell, so the client needs no image of its own.
      image: $REDIS_IMAGE
      imagePullPolicy: IfNotPresent
      command: ["sleep", "infinity"]
EOF
  run k -n "$NS" rollout status deploy/gateway-redis --timeout=180s || return 1
  run k -n "$SERVE_NS" rollout status deploy/stub --timeout=180s || return 1
  run k -n "$PROBE_NS" wait --for=condition=Ready pod/client --timeout=180s || return 1
  run k -n "$PROBE_NS" cp "$WORK/loadgen" client:/tmp/loadgen || return 1
  run k -n "$PROBE_NS" exec client -- sh -c 'chmod +x /tmp/loadgen && mkdir -p /tmp/runs' || return 1
  mkdir -p "$OUT/load"
}
if [ "$PROFILE" = ha ]; then
  log "== ha profile: Redis, stub backend, tenant, load client"
  ha_setup || die "set up Redis, the stub, the tenant and the load client"
fi

# load_start NAME: starts LOAD_S seconds of keep-alive load at LOAD_RPS in the client Pod, detached, and waits LOAD_LEAD.
# Detached, so a dropped exec stream cannot end the load in the middle of a rollout.
# Keep-alive, because a client reusing its connections is the one an old Pod's drain can fail; the prober covers fresh ones.
load_start() {
  [ "$PROFILE" = ha ] || return 0
  k -n "$PROBE_NS" exec client -- sh -c "nohup /tmp/loadgen -url '$SVC_URL/v1/chat/completions' -key key-drill \
    -model stub -rates $LOAD_RPS -step ${LOAD_S}s -timeout 30s -out /tmp/runs/$1.jsonl >/tmp/runs/$1.log 2>&1 &" \
    >>"$LOG" 2>&1 || return 1
  sleep "$LOAD_LEAD"
}

# load_finish NAME: waits for the load's metadata, which the client writes last, and copies the run into load/.
# A load that never finishes is recorded as missing, and the judge then fails its step rather than counting nothing.
load_finish() {
  [ "$PROFILE" = ha ] || return 0
  local name=$1 waited=0 f
  until k -n "$PROBE_NS" exec client -- test -s "/tmp/runs/$name.meta.json" 2>>"$LOG"; do
    sleep 5
    waited=$((waited + 5))
    if [ "$waited" -ge $((LOAD_S + 120)) ]; then
      log "$name: the load did not finish within $((LOAD_S + 120)) s"
      return 1
    fi
  done
  for f in "$name.jsonl" "$name.meta.json" "$name.log"; do
    run k -n "$PROBE_NS" cp "client:/tmp/runs/$f" "$OUT/load/$f" || log "$name: could not copy $f"
  done
  run k -n "$PROBE_NS" exec client -- rm -f "/tmp/runs/$name.jsonl"
  log "$name: load $(tail -1 "$OUT/load/$name.log" 2>/dev/null)"
}

# pin DIGEST: the commit ci.yml's pin step makes, with the same kustomize command on the same file.
pin() {
  (cd "$CLONE/config/gateway" && kustomize edit set image "gateway=$IMG_REPO@$1") >>"$LOG" 2>&1 || return 1
  run g add config/gateway/kustomization.yaml || return 1
  if g diff --cached --quiet; then
    log "pinning $1 changed nothing"
    return 1
  fi
  run g commit -q -m "chore: pin gateway image to digest ${1:7:12}"
}

# push: publishes main and prints the moment the push returned, which is when Argo CD could first see the commit.
push() {
  run g push -q origin main || return 1
  now
}

refresh() {
  if [ "$REFRESH" = annotate ]; then
    run k -n argocd annotate application "$APP" argocd.argoproj.io/refresh=normal --overwrite
  fi
}

# smoke: one request to /readyz and one unauthenticated chat completion, through the Service, from the prober.
# The 401 with the gateway's Bearer challenge comes from the gateway's request pipeline, which a bare probe does not run.
# It retries for up to 15 seconds because the Service's endpoints can trail the Pod's readiness.
smoke() {
  local i rz hdr chat chal
  SMOKE=(- - no 0)
  for i in $(seq 1 15); do
    rz=$(k -n "$PROBE_NS" exec prober -- curl -s -o /dev/null -m 3 -w '%{http_code}' "$SVC_URL/readyz" 2>>"$LOG")
    hdr=$(k -n "$PROBE_NS" exec prober -- curl -s -m 3 -o /dev/null -D - -X POST -H 'Content-Type: application/json' \
      -d '{}' "$SVC_URL/v1/chat/completions" 2>>"$LOG" | tr -d '\r')
    chat=$(awk 'NR == 1 { print $2 }' <<<"$hdr")
    chal=no
    grep -qi '^www-authenticate: bearer' <<<"$hdr" && chal=yes
    SMOKE=("${rz:--}" "${chat:--}" "$chal" "$i")
    [ "$rz" = 200 ] && [ "$chat" = 401 ] && [ "$chal" = yes ] && return 0
    sleep 1
  done
  return 1
}

# Empty and null fields become "-", because read with a tab IFS merges empty fields and shifts every column after them.
JQ_APP='def d: if . == null or . == "" then "-" else tostring end;
  [(.status.sync.revision | d), (.status.sync.status | d), (.status.health.status | d),
   (.status.operationState.phase | d), (.status.operationState.syncResult.revision | d),
   (([.status.conditions[]? | select(.type | test("Error$")) | "\(.type): \(.message)"]
     + (if .status.operationState.phase == "Failed" or .status.operationState.phase == "Error"
        then ["sync \(.status.operationState.phase): \(.status.operationState.message)"] else [] end))
    | first // null | d | gsub("[\t\n]"; " ") | .[0:400])] | @tsv'
# The running digest is every Pod's digest, deduplicated, so a rollout caught half way reads as two and never as one.
# Terminating Pods are counted apart, because an old Pod still draining is still answering requests.
JQ_PODS='def d: if . == null or . == "" then "-" else tostring end;
  [.items[] | select(.metadata.deletionTimestamp == null)] as $p
  | [($p | length), ([$p[].metadata.name] | join(",") | d),
     ([$p[].status.containerStatuses[0].imageID // "-" | sub("^.*@"; "")] | unique | join(",") | d),
     ([$p[] | select([.status.conditions[]? | select(.type == "Ready") | .status][0] == "True")] | length),
     ([.items[] | select(.metadata.deletionTimestamp != null)] | length)] | @tsv'

printf 'step\tclock_from\tcommit\tparent\tpinned_in_git\texpected_digest\tapp_revision\tapp_sync\tapp_health\top_phase\top_revision\tgateway_pods\tpod\trunning_digest\tseen_s\tsynced_s\tconverged_s\tsmoke_readyz\tsmoke_chat\tsmoke_challenge\tsmoke_attempts\tapp_condition\tready_pods\tterminating_pods\n' >"$OUT/steps.tsv"
printf 'step\tstart_epoch\tend_epoch\n' >"$OUT/timing.tsv"

# converge STEP SHA DIGEST T0 CLOCK_FROM: waits until the Application has synced SHA and one Ready Pod runs DIGEST.
# Every change of the observed state is written to transitions-STEP.tsv, so a step that fails shows where it stopped.
# An error condition that outlasts ERROR_GRACE ends the step at once, because Argo CD retries a ComparisonError forever
# and the step would otherwise wait out STEP_TIMEOUT with the cause visible only in the Application's status.
# The grace exists because a refresh can report an error once and clear it on the next attempt.
converge() {
  local step=$1 sha=$2 want=$3 t0=$4 from=$5 deadline seen="" synced="" conv="" el app pods state last="" err_since=""
  local rev sync health phase oprev cond npods pod running ready terminating pinned parent
  deadline=$(($(date +%s) + STEP_TIMEOUT))
  printf 'elapsed_s\tapp_revision\tapp_sync\tapp_health\top_phase\top_revision\tapp_condition\tgateway_pods\tpod\trunning_digest\tready\tterminating\n' \
    >"$OUT/transitions-$step.tsv"
  while :; do
    el=$(since "$t0")
    app=$(k -n argocd get application "$APP" -o json 2>>"$LOG") || app='{}'
    pods=$(k -n "$NS" get pods -l app.kubernetes.io/component=gateway -o json 2>>"$LOG") || pods='{"items":[]}'
    IFS=$'\t' read -r rev sync health phase oprev cond < <(jq -r "$JQ_APP" <<<"$app")
    IFS=$'\t' read -r npods pod running ready terminating < <(jq -r "$JQ_PODS" <<<"$pods")
    state="$rev	$sync	$health	$phase	$oprev	$cond	$npods	$pod	$running	$ready	$terminating"
    if [ "$state" != "$last" ]; then
      printf '%s\t%s\n' "$el" "$state" >>"$OUT/transitions-$step.tsv"
      last=$state
    fi
    [ -z "$seen" ] && [ "$rev" = "$sha" ] && seen=$el
    if [ -z "$synced" ] && [ "$rev" = "$sha" ] && [ "$sync" = Synced ] && [ "$phase" = Succeeded ] && [ "$oprev" = "$sha" ]; then
      synced=$el
    fi
    # No terminating Pod, because the rollout is not over while an old Pod is still draining its connections.
    if [ -n "$synced" ] && [ "$health" = Healthy ] && [ "$npods" = "$REPLICAS" ] && [ "$ready" = "$REPLICAS" ] &&
      [ "$terminating" = 0 ] && [ "$running" = "$want" ]; then
      conv=$el
      break
    fi
    if [ "$cond" = - ]; then
      err_since=""
    elif [ -z "$err_since" ]; then
      err_since=$(date +%s)
    elif [ $(($(date +%s) - err_since)) -ge "$ERROR_GRACE" ]; then
      conv=error
      break
    fi
    if [ "$(date +%s)" -ge "$deadline" ]; then
      conv=timeout
      break
    fi
    sleep 1
  done
  printf '%s\t%s\t%s\n' "$step" "$t0" "$(now)" >>"$OUT/timing.tsv"
  log "$step: seen ${seen:--} s, synced ${synced:--} s, converged $conv s; running ${running:0:19}, want ${want:0:19}"
  case $conv in
    error) log "$step FAILED: the Application held an error condition for ${ERROR_GRACE}s: $cond" ;;
    timeout) log "$step FAILED: no convergence within ${STEP_TIMEOUT}s; sync $sync, health $health, condition: $cond" ;;
  esac
  # A step that failed is not smoked, so a dead step costs no extra 15 seconds before the drill reports it.
  if [ "$conv" = error ] || [ "$conv" = timeout ]; then
    SMOKE=(- - no 0)
  else
    smoke || log "$step: the smoke request was not answered as expected: ${SMOKE[*]}"
  fi
  log "$step: smoke readyz ${SMOKE[0]}, chat ${SMOKE[1]}, challenge ${SMOKE[2]}, attempts ${SMOKE[3]}"
  k -n argocd get application "$APP" -o json >"$OUT/application-$step.json" 2>>"$LOG"
  pinned=$(g show "$sha:config/gateway/kustomization.yaml" 2>>"$LOG" | grep -oE 'sha256:[0-9a-f]{64}' | head -1)
  parent=$(g rev-parse "$sha^" 2>>"$LOG")
  printf '%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n' \
    "$step" "$from" "$sha" "${parent:--}" "${pinned:--}" "$want" "$rev" "$sync" "$health" "$phase" "$oprev" \
    "$npods" "$pod" "$running" "${seen:--}" "${synced:--}" "$conv" "${SMOKE[@]}" "$cond" "$ready" "$terminating" \
    >>"$OUT/steps.tsv"
  case $conv in error | timeout) return 1 ;; esac
}

# The Application under test is the repository's own gateway Application; only its source is moved to the local daemon.
# The ha profile also points it at the overlay, which is the one other line that differs.
sed -e "s|repoURL: https://github.com/lkhun9311/gpu-platform-control-plane.git|repoURL: $REPO_URL|" \
  -e "s|^\(    path: \)config/gateway\$|\1$APP_PATH|" config/argocd/gateway.yaml >"$WORK/gateway-app.yaml" ||
  die "write the Application"
diff config/argocd/gateway.yaml "$WORK/gateway-app.yaml" >"$OUT/application-diff.txt"
if [ "$PROFILE" = ha ]; then want_diff=4; else want_diff=2; fi
[ "$(grep -c '^[<>]' "$OUT/application-diff.txt")" = "$want_diff" ] ||
  die "the Application differs from config/argocd/gateway.yaml in more than repoURL$([ "$PROFILE" = ha ] && echo ' and path')"
[ "$PROFILE" != ha ] || grep -qx "> *path: $APP_PATH" "$OUT/application-diff.txt" || die "the Application does not point at $APP_PATH"

# precheck: before any rollout is measured, a few requests on fresh connections must complete through the gateway.
# A route, key or Redis that does not work would otherwise fail every request of every step and read as downtime.
precheck() {
  [ "$PROFILE" = ha ] || return 0
  local n bad
  run k -n "$PROBE_NS" exec client -- /tmp/loadgen -url "$SVC_URL/v1/chat/completions" -key key-drill -model stub \
    -rates 5 -step 4s -timeout 10s -fresh-conns -out /tmp/runs/precheck.jsonl || return 1
  run k -n "$PROBE_NS" cp client:/tmp/runs/precheck.jsonl "$OUT/load/precheck.jsonl" || return 1
  n=$(jq -s 'length' "$OUT/load/precheck.jsonl" 2>>"$LOG") || return 1
  bad=$(jq -s '[.[] | select(.outcome != "completed")] | length' "$OUT/load/precheck.jsonl" 2>>"$LOG") || return 1
  log "precheck: $n requests, $bad not completed"
  [ "$n" -gt 0 ] && [ "$bad" = 0 ]
}

# precheck_after_recovery retries the precheck while the only refusal is inflight_recovering.
# A gateway that finds Redis empty refuses every request for one lease TTL (10s by default) until live reservations are re-asserted.
# The drill's Redis is always fresh, so the first precheck lands inside that hold; any other refusal still fails at once.
precheck_after_recovery() {
  local attempt other
  for attempt in 1 2 3 4; do
    precheck && return 0
    [ "$PROFILE" = ha ] && [ -s "$OUT/load/precheck.jsonl" ] || return 1
    cp "$OUT/load/precheck.jsonl" "$OUT/load/precheck-attempt$attempt.jsonl" || return 1
    other=$(jq -s '[.[] | select(.outcome != "completed" and .code != "inflight_recovering")] | length' \
      "$OUT/load/precheck.jsonl" 2>>"$LOG") || return 1
    [ "$other" = 0 ] || return 1
    log "precheck: attempt $attempt refused only as inflight_recovering; waiting 15s for the recovery hold to end"
    sleep 15
  done
  return 1
}

STEPS_TOTAL=$((1 + 2 * REPS))
STEPS_DONE=0
drill() {
  local sha t0 r sfx b_sha ok
  log "== step A: pin X and create the Application"
  pin "$X" || die "commit A"
  push >/dev/null || die "push A"
  sha=$(g rev-parse HEAD)
  run k apply -f "$WORK/gateway-app.yaml" || die "apply the Application"
  t0=$(now)
  converge A "$sha" "$X" "$t0" application-created || return
  STEPS_DONE=1
  precheck_after_recovery || die "requests through the gateway did not complete before any rollout (load/precheck.jsonl)"

  # One round trip keeps the names B and revert, so the single profile's run reads as it always has.
  for r in $(seq 1 "$REPS"); do
    sfx=""
    [ "$REPS" = 1 ] || sfx=$r
    log "== step B$sfx: pin Y"
    load_start "B$sfx" || die "start the load for B$sfx"
    pin "$Y" || die "commit B$sfx"
    t0=$(push) || die "push B$sfx"
    sha=$(g rev-parse HEAD)
    b_sha=$sha
    refresh
    ok=1
    converge "B$sfx" "$sha" "$Y" "$t0" push || ok=0
    # The load is collected even after a failed step, so the rows of the rollout that failed are kept.
    load_finish "B$sfx" || log "B$sfx: the load was not collected"
    [ "$ok" = 1 ] || return
    STEPS_DONE=$((STEPS_DONE + 1))

    log "== step revert$sfx: git revert B$sfx"
    load_start "revert$sfx" || die "start the load for revert$sfx"
    run g revert --no-edit "$b_sha" || die "git revert B$sfx"
    t0=$(push) || die "push the revert$sfx"
    sha=$(g rev-parse HEAD)
    refresh
    ok=1
    converge "revert$sfx" "$sha" "$X" "$t0" push || ok=0
    load_finish "revert$sfx" || log "revert$sfx: the load was not collected"
    [ "$ok" = 1 ] || return
    STEPS_DONE=$((STEPS_DONE + 1))
  done
}
drill
log "steps converged: $STEPS_DONE of $STEPS_TOTAL"
if [ "$STEPS_DONE" != "$STEPS_TOTAL" ]; then
  echo "argo-revert-drill: stopped after $STEPS_DONE of $STEPS_TOTAL steps; see $OUT/steps.tsv and $OUT/transitions-*.tsv" >&2
fi

log "== evidence"
k -n argocd get application "$APP" -o json >"$OUT/application-final.json" 2>>"$LOG"
{
  printf 'id\trevision\tdeployed_at\n'
  jq -r '.status.history[]? | [.id, .revision, .deployedAt] | @tsv' "$OUT/application-final.json" 2>>"$LOG"
} >"$OUT/history.tsv"
k -n "$PROBE_NS" logs prober --timestamps >"$OUT/probe.log" 2>>"$LOG"
k -n argocd logs "$CONTROLLER" --tail=2000 2>>"$LOG" |
  grep -F "$APP" >"$OUT/controller.log"
{
  for c in $(g rev-list --reverse main); do
    echo "$(g log -1 --format='%H %P %s' "$c")"
    echo "  pins: $(g show "$c:config/gateway/kustomization.yaml" | grep -E 'digest:|newName:' | tr -s ' ' | tr '\n' ' ')"
  done
} >"$OUT/git-log.txt" 2>>"$LOG"
run g bundle create "$OUT_ABS/drill-repo.bundle" main || log "could not write the git bundle"

# The prober's gaps: for each step, the probes between its start and its end, how many failed, and the longest run of
# failures, measured from the first failed probe to the next answered one.
python3 - "$OUT/probe.log" "$OUT/timing.tsv" >"$OUT/probe-windows.tsv" 2>>"$LOG" <<'PY'
import csv
import sys
from datetime import datetime, timezone

probes = []
with open(sys.argv[1]) as f:
    for line in f:
        parts = line.split()
        if len(parts) != 3 or parts[1] != "readyz":
            continue
        ts = parts[0].rstrip("Z")
        head, _, frac = ts.partition(".")
        t = datetime.strptime(head, "%Y-%m-%dT%H:%M:%S").replace(tzinfo=timezone.utc).timestamp()
        probes.append((t + float("0." + (frac or "0")), parts[2]))
print("step\tprobes\tfailed\tlongest_failed_run_s")
with open(sys.argv[2]) as f:
    for row in csv.DictReader(f, delimiter="\t"):
        a, b = float(row["start_epoch"]), float(row["end_epoch"])
        win = [p for p in probes if a <= p[0] <= b]
        failed = sum(1 for _, c in win if c != "200")
        longest, start = 0.0, None
        for t, c in win:
            if c != "200" and start is None:
                start = t
            elif c == "200" and start is not None:
                longest, start = max(longest, t - start), None
        if start is not None:
            longest = max(longest, win[-1][0] - start)
        print(f"{row['step']}\t{len(win)}\t{failed}\t{longest:.3f}")
PY

judge "$OUT" | tee "$OUT/verdict.txt"
verdict_rc=${PIPESTATUS[0]}

# The README is written from the run's own files, so each figure in it can be traced to the row it came from.
{
  echo "# GitOps promotion and rollback drill on kind"
  echo
  echo "## What was run"
  echo
  echo "- **Script:** \`hack/argo-revert-drill.sh\` at commit \`$(git rev-parse HEAD)\`, started $STAMP (UTC); \`provenance.txt\` lists the tool versions."
  echo "- **Cluster:** kind cluster \`$CLUSTER\`, one node, \`$NODE_IMAGE\`, capped at $NODE_MEMORY."
  echo "- **Argo CD:** the argo-cd chart $ARGO_CHART, the version \`$ARGO_VARS\` pins, at its default settings; \`argocd-settings.txt\` records the controller image and both ConfigMaps."
  if [ "$PROFILE" = ha ]; then
    echo "- **Profile:** ha: the Application deploys \`config/gateway-ha\`, three replicas with RollingUpdate, a preStop sleep, a shutdown linger and a PodDisruptionBudget, sharing rate limits and in-flight caps through a Redis the drill runs beside it; the round trip ran $REPS time(s)."
    echo "- **Application:** \`config/argocd/gateway.yaml\` with its repoURL and its path changed and nothing else (\`application-diff.txt\`), so automated sync, prune and self-heal are the repository's own."
  else
    echo "- **Application:** \`config/argocd/gateway.yaml\` with only its repoURL changed (\`application-diff.txt\`), so automated sync, prune and self-heal are the repository's own."
  fi
  echo "- **Git:** a bare repository on this machine, served by \`git daemon\` from a container on the kind network (\`$GIT_IMAGE\`), which Argo CD reached at \`git://<container address>/drill.git\`; \`drill-repo.bundle\` holds its $((2 + 2 * REPS)) commits and \`git-log.txt\` what each pins."
  echo "- **Images:** X built from \`Dockerfile.gateway\` at the commit above, Y is X plus one label; both pushed to a \`registry:3\` container and pulled onto the node before the drill (\`images.tsv\`)."
  if [ "$PROFILE" = ha ]; then
    echo "- **Backend and store:** the stub S built from \`Dockerfile.benchharness\` at the same commit, behind an InferenceDeployment no operator reconciles, and \`$REDIS_IMAGE\`; both pulled onto the node before the drill."
  fi
  echo "- **Refresh:** REFRESH=$REFRESH; with poll the Application found each commit by Argo CD's own periodic refresh, with annotate a refresh was requested right after each push."
  echo
  echo "## Steps"
  echo
  echo "| Step | Commit | Pinned in git | Application revision | Sync, health | Running digest | Smoke: readyz, chat | Seen, synced, converged (s) | Clock from |"
  echo "|---|---|---|---|---|---|---|---|---|"
  awk -F'\t' 'NR > 1 { printf "| %s | `%s` | `%s` | `%s` | %s, %s | `%s` | %s, %s (challenge %s) | %s, %s, %s | %s |\n", $1, substr($3, 1, 12), substr($5, 1, 19), substr($7, 1, 12), $8, $9, substr($14, 1, 19), $18, $19, $20, $15, $16, $17, $2 }' "$OUT/steps.tsv"
  echo
  echo "Every value is copied from \`steps.tsv\`; \`transitions-<step>.tsv\` holds each change of state the drill observed, with its elapsed seconds."
  echo "Step A's clock starts when the Application was created, so it is a first sync, not a promotion, and is not comparable with the B and revert steps, whose clocks start when the push returned."
  echo "Times are read by a client polling once a second, so they carry up to a second of polling delay."
  echo
  echo "## Availability during each step"
  echo
  echo "| Step | Probes | Failed | Longest failed run (s) |"
  echo "|---|---|---|---|"
  awk -F'\t' 'NR > 1 { printf "| %s | %s | %s | %s |\n", $1, $2, $3, $4 }' "$OUT/probe-windows.tsv"
  echo
  echo "An in-cluster prober asked the gateway Service's /readyz twice a second for the whole drill (\`probe.log\`, timestamps from the kubelet)."
  if [ "$PROFILE" = ha ]; then
    echo
    echo "During every B and revert step a load client in the cluster also sent $LOAD_RPS chat completions a second through the gateway Service for $LOAD_S s, on keep-alive connections, starting $LOAD_LEAD s before the push (\`load/<step>.jsonl\`, one row per request)."
    echo "The judge counts every failed probe and every request that did not complete, per step, and the lines below are its own:"
    echo
    echo '```'
    grep -E '^(availability|zero-downtime):' "$OUT/verdict.txt"
    echo '```'
    echo
    echo "A step is zero-downtime only if both counts are 0 and the load ran from before the push until the last old Pod was gone; step A, the first sync, had no gateway before it and is not judged."
  else
    echo "The gateway Deployment uses the Recreate strategy, so each rollout is expected to leave a gap while the old Pod drains and the new one becomes ready; this records its length and does not judge it."
  fi
  echo
  echo "## Verdict"
  echo
  echo '```'
  cat "$OUT/verdict.txt"
  echo '```'
  echo
  echo "## What this shows"
  echo
  echo "On one kind cluster, with Argo CD at the chart version the EKS bootstrap pins and the repository's own gateway Application, a commit that pinned a second digest was deployed, and \`git revert\` of that commit returned the running gateway Pods to the first digest, with the gateway answering after each step."
  if [ "$PROFILE" = ha ]; then
    echo "In the ha profile the verdict also says whether any probe or request failed during any of the $((2 * REPS)) rollouts."
  fi
  echo "The verdict above says whether every assertion held in this run."
  echo
  echo "## What this does not show"
  echo
  echo "- **Not EKS or ECR:** one kind node, one environment; the registry is a local \`registry:3\` container, and its digests stand in for ECR's."
  echo "- **Not CI:** this script made the commits, with the same \`kustomize edit set image\` command \`ci.yml\` runs; no workflow ran, no image was built by CI, and the pin's \`[skip ci]\` push to GitHub was not exercised."
  echo "- **Not GitHub:** Argo CD read a local repository over \`git://\`; GitHub's latency, authentication and rate limits played no part, and no webhook was configured."
  echo "- **Not a behavioural rollback:** X and Y run the same binary and differ only by a label, so the smoke request cannot tell them apart; the running digest is the evidence of which image ran."
  echo "- **Not the platform:** only the gateway Application ran; the root app-of-apps, the operator and the other Applications were not installed, and the operator's pin, which \`ci.yml\` commits beside the gateway's, was not changed."
  echo "- **Not a timing claim:** one run, with both images already on the node; the convergence seconds include Argo CD's refresh interval, the rollout and a second of polling, and say nothing about a production cluster."
  if [ "$PROFILE" = ha ]; then
    echo "- **Not every client:** the load came from one client, at one rate, on keep-alive connections it reused, and the prober on fresh ones; a client with long idle connections, HTTP/2 or long streams was not measured."
    echo "- **Not a node loss or a Redis fault:** only rolling updates the Application started were measured; the Pods' nodes and Redis stayed up."
    echo "- **Not a proof of absence:** 0 failures in these rollouts bounds the failure rate only as far as their request count allows; a connection the client leaves idle through the whole linger can still be closed under a request."
  fi
} >"$OUT/README.md"

exit "$verdict_rc"
