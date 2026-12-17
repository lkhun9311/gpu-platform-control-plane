#!/usr/bin/env bash
# Checks hack/argo-revert-drill.sh with no cluster, no image and no network:
#   1. `judge` passes a complete run and fails each broken assertion, naming it, so a run that missed one cannot read as PASS;
#   2. every refusal stops before anything is built, created or written, with kind, docker, kubectl, helm, kustomize
#      and curl stubbed;
#   3. a setup failure after the cluster exists removes this run's node, registry and git server containers, and nothing
#      else, whether the git server cannot be reached from the node or does not serve the repository;
#   4. a step whose Application holds an error condition, or that does not converge in time, stops the drill with the
#      Application's own message, and the teardown still runs;
#   5. PROFILE=ha: the judge declares zero-downtime only when every rollout of every round trip has 0 failed probes and
#      0 failed requests under a load that covered it, names the step and the counts otherwise, and leaves step A unjudged;
#      its refusals stop before anything is built, and a stubbed ha run deploys the overlay and tears down as the default does.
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
# --- 5a. the ha profile's judge ---------------------------------------------------------------------------------------
# ha_fixture DIR [reps=N] [key=value]...: a passing ha run with N round trips, each override breaking one thing.
#   probe_fail=STEP       one probe in STEP's window answers 000
#   load_fail=STEP:KIND   one of STEP's requests ends with outcome KIND
#   load_short=STEP       STEP's load ends 30 s after it starts, before the step converged
#   load_cut=STEP         STEP's load is marked interrupted with rows missing
#   load_missing=STEP     STEP has no load files
#   no_probe_log=1        the run has no probe.log
#   STEP.column=value     as fixture does
#   drop=STEP             STEP is missing from steps.tsv
ha_fixture() {
  python3 - "$@" <<'PY'
import json
import os
import sys
from datetime import datetime, timezone

d, args = sys.argv[1], sys.argv[2:]
opts = dict(a.partition("=")[::2] for a in args)
reps = int(opts.pop("reps", "3"))
os.makedirs(os.path.join(d, "load"), exist_ok=True)
x, y = "sha256:" + "a" * 64, "sha256:" + "b" * 64
names = ["A"] + [n for r in range(1, reps + 1) for n in (f"B{r}" if reps > 1 else "B", f"revert{r}" if reps > 1 else "revert")]
commits = {n: f"{i + 1:x}".rjust(40, "c") for i, n in enumerate(names)}
cols = ("step clock_from commit parent pinned_in_git expected_digest app_revision app_sync app_health op_phase "
        "op_revision gateway_pods pod running_digest seen_s synced_s converged_s smoke_readyz smoke_chat "
        "smoke_challenge smoke_attempts app_condition ready_pods terminating_pods").split()
steps, prev = [], "0" * 40
for n in names:
    dg = y if n.startswith("B") else x
    c = commits[n]
    steps.append(dict(zip(cols, [n, "push", c, prev, dg, dg, c, "Synced", "Healthy", "Succeeded", c, "3",
                                 "g-1,g-2,g-3", dg, "1.0", "2.0", "50.5", "200", "401", "yes", "1", "-", "3", "0"])))
    prev = c
for k, v in list(opts.items()):
    step, dot, col = k.partition(".")
    if dot and col in cols:
        for s in steps:
            if s["step"] == step:
                s[col] = v
        opts.pop(k)
if "drop" in opts:
    steps = [s for s in steps if s["step"] != opts["drop"]]
with open(os.path.join(d, "images.tsv"), "w") as f:
    f.write("image\tdigest\treference\tsource\n")
    f.write(f"X\t{x}\tref\tsrc\nY\t{y}\tref\tsrc\nS\tsha256:{'c' * 64}\tref\tsrc\n")
with open(os.path.join(d, "steps.tsv"), "w") as f:
    f.write("\t".join(cols) + "\n")
    for s in steps:
        f.write("\t".join(s[c] for c in cols) + "\n")
with open(os.path.join(d, "history.tsv"), "w") as f:
    f.write("id\trevision\tdeployed_at\n")
    for i, n in enumerate(names):
        f.write(f"{i}\t{commits[n]}\t2026-01-01T00:00:00Z\n")
with open(os.path.join(d, "profile.tsv"), "w") as f:
    f.write(f"profile\treps\treplicas\tload_rps\tload_s\nha\t{reps}\t3\t50\t150\n")
base = 1800000000.0
windows = {n: (base + i * 200, base + i * 200 + 60) for i, n in enumerate(names)}
with open(os.path.join(d, "timing.tsv"), "w") as f:
    f.write("step\tstart_epoch\tend_epoch\n")
    for n in names:
        f.write(f"{n}\t{windows[n][0]:.3f}\t{windows[n][1]:.3f}\n")
if opts.get("no_probe_log") != "1":
    with open(os.path.join(d, "probe.log"), "w") as f:
        for n in names:
            a, b = windows[n]
            t, first = a + 0.25, True
            while t < b:
                code = "000" if opts.get("probe_fail") == n and first else "200"
                first = False
                stamp = datetime.fromtimestamp(t, timezone.utc).strftime("%Y-%m-%dT%H:%M:%S.%f") + "000Z"
                f.write(f"{stamp} readyz {code}\n")
                t += 0.5
fail_step, _, fail_kind = opts.get("load_fail", "").partition(":")
for n in names[1:]:
    if opts.get("load_missing") == n:
        continue
    a, _ = windows[n]
    rows = [{"seq": i, "outcome": "completed", "conn_reused": i > 0} for i in range(100)]
    if fail_step == n:
        rows[57] = {"seq": 57, "outcome": fail_kind, "conn_reused": True, "err": "EOF"}
    meta = {"start_unix_ms": (a - 5) * 1000, "step_s": 30 if opts.get("load_short") == n else 150,
            "rows_expected": 100, "rows_written": 100, "interrupted": False}
    if opts.get("load_cut") == n:
        rows = rows[:60]
        meta.update(rows_written=60, interrupted=True)
    with open(os.path.join(d, "load", f"{n}.jsonl"), "w") as f:
        for r in rows:
            f.write(json.dumps(r) + "\n")
    with open(os.path.join(d, "load", f"{n}.meta.json"), "w") as f:
        json.dump(meta, f)
PY
}

# ha_case NAME WANT_RC WANT_TEXT... -- [overrides...]: every WANT_TEXT must appear in the judge's output.
ha_case() {
  local name=$1 want_rc=$2 d out rc wants=() t missing=""
  shift 2
  while [ $# -gt 0 ] && [ "$1" != -- ]; do wants+=("$1"); shift; done
  [ $# -gt 0 ] && shift
  n=$((n + 1))
  d=$TMP/judge-$n
  ha_fixture "$d" "$@"
  rc=0
  out=$(bash "$DRILL" judge "$d" 2>&1) || rc=$?
  for t in "${wants[@]}"; do grep -qF -- "$t" <<<"$out" || missing="$missing [$t]"; done
  if [ "$rc" = "$want_rc" ] && [ -z "$missing" ]; then
    ok "ha judge: $name"
  else
    bad "ha judge: $name: rc $rc, want $want_rc; missing$missing: $(tr '\n' ';' <<<"$out")"
  fi
}

ha_case "three clean round trips are zero-downtime" 0 "zero-downtime: yes" "verdict: PASS" \
  "ok: zero-downtime: every probe and every request was answered in all 6 rollouts" \
  "availability: B1: probes 120, failed 0; requests 100, failed 0" "availability: revert3: probes 120, failed 0" \
  "ok: the Application's sync history is A, B1, revert1, B2, revert2, B3, revert3"
ha_case "a failed probe in one rollout is not zero-downtime, and names the step" 1 "zero-downtime: no" "verdict: FAIL" \
  "FAIL: revert2: not zero-downtime: 1 failed probe(s)" "availability: revert2: probes 120, failed 1" -- probe_fail=revert2
ha_case "a failed request in one rollout is not zero-downtime, with its outcome" 1 "zero-downtime: no" \
  'FAIL: B3: not zero-downtime: 1 failed request(s) {"transport": 1}' \
  'availability: B3: probes 120, failed 0; requests 100, failed 1 {"transport": 1}' -- load_fail=B3:transport
ha_case "a refused request counts as a failure too" 1 "zero-downtime: no" 'B1: not zero-downtime: 1 failed request(s) {"http_5xx": 1}' \
  -- load_fail=B1:http_5xx
ha_case "step A's failed probes are shown and not judged" 0 "zero-downtime: yes" \
  "availability: A: probes 120, failed 1; first sync, with no gateway before it, so not judged" -- probe_fail=A
ha_case "a load that ended before the step did fails" 1 "zero-downtime: no" \
  "B2: not zero-downtime: the load did not run over the whole step" "covered no" -- load_short=B2
ha_case "an interrupted load fails" 1 "revert1: not zero-downtime: the load was cut short: 60 rows read" -- load_cut=revert1
ha_case "a rollout with no load fails" 1 "revert3: not zero-downtime: its load cannot be read" -- load_missing=revert3
ha_case "a run with no probe log fails" 1 "availability cannot be read" "zero-downtime: no" -- no_probe_log=1
ha_case "two gateway Pods fail the three-replica profile" 1 "B2: 2 gateway Pods, want 3" -- B2.gateway_pods=2
ha_case "a missing round trip fails" 1 "the steps are ['A', 'B1', 'revert1', 'B2', 'revert2', 'B3']" -- drop=revert3
ha_case "a round trip not on top of the one before fails" 1 "history is not linear: B2's parent" \
  -- "B2.parent=$(printf 'c%.0s' {1..39})1"
ha_case "one round trip keeps the names B and revert" 0 "zero-downtime: yes" "availability: B: probes" \
  "B's parent is A and the revert's parent is B" -- reps=1
mkdir -p "$TMP/bad-profile"
ha_fixture "$TMP/bad-profile"
printf 'profile\treps\treplicas\tload_rps\tload_s\nmulti\t3\t3\t50\t150\n' >"$TMP/bad-profile/profile.tsv"
rc=0
out=$(bash "$DRILL" judge "$TMP/bad-profile" 2>&1) || rc=$?
if [ "$rc" = 1 ] && grep -qF "names profile 'multi'" <<<"$out"; then ok "ha judge: an unknown profile fails"
else bad "ha judge: an unknown profile: rc $rc: $out"; fi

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
  config/gateway config/gateway-ha config/argocd/gateway.yaml Dockerfile.gateway Dockerfile.benchharness "$R")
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
# With APP_SYNCED=1 the Application reports the clone's HEAD as synced and healthy, and with PODS_JSON set the Pods
# listed are that file's, so a case can make a step converge or hold it on one condition.
cat >"$STUBS/kubectl" <<'EOF'
#!/usr/bin/env bash
echo "kubectl $*" >>"$CALLS"
case " $* " in
  *" get application "*)
    if [ "${APP_SYNCED:-0}" = 1 ]; then
      c=$(git -C "$(ls -d "$TMPDIR"/argo-revert-drill.*/clone | head -1)" rev-parse HEAD)
      printf '{"status":{"sync":{"status":"Synced","revision":"%s"},"health":{"status":"Healthy"},"operationState":{"phase":"Succeeded","syncResult":{"revision":"%s"}}}}\n' "$c" "$c"
    else
      cat "$APP_JSON"
    fi ;;
  *" get pods "*) if [ -n "${PODS_JSON:-}" ]; then cat "$PODS_JSON"; else echo '{"items":[]}'; fi ;;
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
  *"/stub-drill/manifests/s-"*) printf 'Docker-Content-Digest: sha256:%s\r\n' "$(printf 'c%.0s' {1..64})" ;;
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
# go build writes the file -o names, so the ha profile's load client exists for the copy that follows.
cat >"$STUBS/go" <<'EOF'
#!/usr/bin/env bash
echo "go $*" >>"$CALLS"
prev=; for a in "$@"; do [ "$prev" = -o ] && : >"$a"; prev=$a; done
exit 0
EOF
chmod +x "$STUBS"/*
# Only the system directories follow the stubs, so a real kind, kubectl or helm installed elsewhere is never reached.
BASEPATH=/usr/bin:/bin:/usr/sbin:/sbin
# without TOOL DIR: fills DIR with the stubs and with links to every command under BASEPATH, except TOOL.
# A missing-tool case runs on DIR alone, because trimming PATH cannot remove a tool the system directories hold too:
# the GitHub runner keeps go in /usr/bin.
without() {
  local tool=$1 dir=$2 d f
  mkdir -p "$dir"
  cp "$STUBS"/* "$dir/"
  rm -f "$dir/$tool"
  for d in ${BASEPATH//:/ }; do
    for f in "$d"/*; do
      [ -f "$f" ] && [ -x "$f" ] && [ "${f##*/}" != "$tool" ] && [ ! -e "$dir/${f##*/}" ] || continue
      ln -s "$f" "$dir/${f##*/}"
    done
  done
}
NOHELM=$TMP/path-nohelm
without helm "$NOHELM"
NOGO=$TMP/path-nogo
without go "$NOGO"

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
# BASE, when set, replaces BASEPATH after PATHDIR; a missing-tool case sets it empty so PATHDIR is the whole PATH.
drill() {
  local pathdir=$1 envs=() args=()
  shift
  while [ $# -gt 0 ]; do
    if [ "$1" = -- ]; then shift; args=("$@"); break; fi
    envs+=("$1")
    shift
  done
  rc=0
  out=$(cd "$R" && env PATH="$pathdir${BASE-:$BASEPATH}" CALLS="$CALLS" NODES="$NODES" REGS="$REGS" TMPDIR="$RTMP" APP_JSON="$APP_JSON" \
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

if PATH="$NOHELM" command -v helm >/dev/null; then
  bad "refused: a missing tool: helm is still reachable from $NOHELM"
else
  reset; BASE= drill "$NOHELM"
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

# A Pod still terminating holds the step: the rollout is not over while an old Pod drains, which is where requests failed.
# pods_json FILE TERMINATING: one Ready Pod running X and, when TERMINATING is 1, an old Pod being deleted.
pods_json() {
  python3 - "$1" "$2" "$REG_PORT" <<'PY'
import json
import sys

x = "sha256:" + "a" * 64
item = lambda name, deleting: {
    "metadata": dict(name=name, **({"deletionTimestamp": "2026-01-01T00:00:00Z"} if deleting else {})),
    "status": {"containerStatuses": [{"imageID": f"localhost:{sys.argv[3]}/gateway-drill@{x}"}],
               "conditions": [{"type": "Ready", "status": "True"}]}}
items = [item("gateway-new", False)] + ([item("gateway-old", True)] if sys.argv[2] == "1" else [])
json.dump({"items": items}, open(sys.argv[1], "w"))
PY
}
reset; pods_json "$TMP/pods-terminating.json" 1
drill "$STUBS" APP_SYNCED=1 PODS_JSON="$TMP/pods-terminating.json" ERROR_GRACE=60 STEP_TIMEOUT=3
if [ "$rc" = 1 ] && grep -qF "A FAILED: no convergence within 3s; sync Synced, health Healthy" <<<"$out" \
  && awk -F'\t' 'END { exit !($8 == 1 && $11 == 1 && $12 == 1) }' "$TMP/out/transitions-A.tsv"; then
  ok "a synced step with one Ready Pod on the digest does not converge while an old Pod is still terminating"
else
  bad "terminating Pod: rc $rc: $(grep -E 'FAILED|stopped' <<<"$out" | tr '\n' ';') last transition: $(tail -1 "$TMP/out/transitions-A.tsv" 2>/dev/null)"
fi
reset; pods_json "$TMP/pods-settled.json" 0
drill "$STUBS" APP_SYNCED=1 PODS_JSON="$TMP/pods-settled.json" ERROR_GRACE=60 STEP_TIMEOUT=3
if [ "$rc" = 1 ] && grep -qF "stopped after 1 of 3 steps" <<<"$out" && grep -qF "B FAILED: no convergence" <<<"$out"; then
  ok "the same step converges once the old Pod is gone, and B then waits for its own digest"
else
  bad "settled Pods: rc $rc: $(grep -E 'FAILED|stopped|converged' <<<"$out" | tr '\n' ';')"
fi

# --- 5b. the ha profile's refusals and a stubbed ha run -----------------------------------------------------------------
reset; drill "$STUBS" PROFILE=multi
refused "an unknown PROFILE" "PROFILE=multi; want single or ha"
reset; drill "$STUBS" REPS=0
refused "zero round trips" "REPS=0; at least one round trip is needed"
reset; drill "$STUBS" REPS=two
refused "REPS that is not a number" "REPS=two is not a whole number"
reset; drill "$STUBS" PROFILE=ha LOAD_S=30
refused "an ha load too short to cover a rollout" "LOAD_S=30; under 60 s"
reset; drill "$STUBS" PROFILE=ha LOAD_RPS=0
refused "an ha profile with no load" "LOAD_RPS=0; a rollout with no load"
if PATH="$NOGO" command -v go >/dev/null; then
  bad "refused: ha without go: go is still reachable from $NOGO"
else
  reset; BASE= drill "$NOGO" PROFILE=ha
  refused "the ha profile without go" "missing tool go"
  # The single profile does not build the load client, so it must not need go.
  reset; BASE= drill "$NOGO" ERROR_GRACE=60 STEP_TIMEOUT=2
  if ! grep -qF "missing tool go" <<<"$out" && grep -q '^kind create cluster' "$CALLS"; then
    ok "the single profile runs without go"
  else
    bad "the single profile needed go: rc $rc: $(tail -3 <<<"$out" | tr '\n' ';')"
  fi
fi
reset; echo "# drift" >>"$R/config/gateway-ha/pdb.yaml"; drill "$STUBS" PROFILE=ha
refused "an uncommitted change to the ha overlay" "uncommitted changes under the paths"
git -C "$R" checkout -q -- config/gateway-ha/pdb.yaml

# A stubbed ha run reaches step A, which never converges because no Pod is listed, and is torn down like the default.
reset
echo '{"status":{"sync":{"status":"OutOfSync"},"health":{"status":"Progressing"}}}' >"$APP_JSON"
drill "$STUBS" PROFILE=ha REPS=3 ERROR_GRACE=60 STEP_TIMEOUT=3
if [ "$rc" = 1 ] && grep -qF "A FAILED: no convergence within 3s" <<<"$out" && grep -qF "stopped after 0 of 7 steps" <<<"$out"; then
  ok "ha: a stubbed run reaches step A and stops after 0 of 7 steps"
else
  bad "ha: stubbed run: rc $rc: $(grep -E 'FAILED|stopped|refusing' <<<"$out" | tr '\n' ';')"
fi
if grep -qx '> *path: config/gateway-ha' "$TMP/out/application-diff.txt" 2>/dev/null \
  && [ "$(grep -c '^[<>]' "$TMP/out/application-diff.txt")" = 4 ]; then
  ok "ha: the Application differs from the repository's only in repoURL and in a path of config/gateway-ha"
else
  bad "ha: application-diff.txt: $(tr '\n' ';' <"$TMP/out/application-diff.txt" 2>/dev/null)"
fi
if [ "$(sed -n 2p "$TMP/out/profile.tsv" 2>/dev/null)" = "$(printf 'ha\t3\t3\t50\t360')" ]; then
  ok "ha: profile.tsv records the profile, three round trips, three replicas and the poll load length"
else
  bad "ha: profile.tsv is '$(tr '\n' ';' <"$TMP/out/profile.tsv" 2>/dev/null)'"
fi
if grep -q '^docker build -f Dockerfile.benchharness' "$CALLS" && grep -q '^go build .*-o .*/loadgen ./experiments/gateway-ha/loadgen' "$CALLS" \
  && grep -q "^docker push localhost:$REG_PORT/stub-drill:s-" "$CALLS" \
  && grep -q '^docker exec drilltest-control-plane crictl pull docker.io/library/redis:7.4.7-alpine@sha256:' "$CALLS" \
  && grep -q '^kubectl .* create namespace gpu-platform-control-plane-system' "$CALLS" \
  && grep -q '^kubectl .* cp .*/loadgen client:/tmp/loadgen' "$CALLS"; then
  ok "ha: the stub and load client are built, the stub and Redis reach the node, and the setup runs before step A"
else
  bad "ha: setup calls missing: $(grep -E '^(go|docker (build|push)|kubectl .*(create namespace| cp ))' "$CALLS" | tr '\n' ';')"
fi
if grep -qF "S	sha256:$(printf 'c%.0s' {1..64})" "$TMP/out/images.tsv" 2>/dev/null; then ok "ha: images.tsv records the stub's digest"
else bad "ha: images.tsv: $(tr '\n' ';' <"$TMP/out/images.tsv" 2>/dev/null)"; fi
torn_down "a stubbed ha run"
if grep -q "^docker image rm .*stub-drill:s-" "$CALLS"; then ok "ha: the teardown removes the stub image it built"
else bad "ha: the stub image was not removed"; fi

if [ "$fail" != 0 ]; then echo "check-argo-revert-drill: FAILED"; exit 1; fi
echo "check-argo-revert-drill: all cases passed"
