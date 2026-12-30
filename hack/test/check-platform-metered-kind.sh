#!/usr/bin/env bash
# Runs the metered platform's install and its request check whole, without a cluster, and breaks each of their guards once.
#
#   bash hack/test/check-platform-metered-kind.sh
#   KUSTOMIZE=/path/to/kustomize bash hack/test/check-platform-metered-kind.sh
#   ONLY=follow bash hack/test/check-platform-metered-kind.sh      one group: secrets, apply, follow or kind
#
# kubectl, kind and docker are the stand-ins under hack/test/platform-metered, first on PATH, and kustomize is the real one.
# The kubectl stand-in answers as a cluster that runs config/platform-metered would, in the shapes the real producers
# write, and one scenario at a time makes one thing wrong: no invoice, an invoice that is not final, a replica nobody
# read, a Secret that already exists, and so on.
# So the four scripts run from their first line to their exit code:
#   hack/platform-metered/create-secrets.sh   makes exactly what secrets.tsv lists, with no value on a command line
#   hack/platform-metered/apply.sh            applies the waves in order and waits between them
#   hack/platform-metered/follow-request.sh   exits 0 only for a final invoice with the exact amount
#   hack/platform-metered-kind.sh             refuses before it builds, and deletes only the cluster it made
# Then every guard is removed once in a copy of the tree, and the test that holds it must fail on that copy.
# A guard whose removal no test notices is reported as a failure of this check.
#
# What this cannot show is that a real cluster answers as the stand-in does: only a run on kind shows that.
set -uo pipefail
cd "$(dirname "$0")/../.." || exit 1
REPO=$PWD
FAKES=$REPO/hack/test/platform-metered
fails=0
ok() { echo "ok: $*"; }
bad() { echo "FAIL: $*"; fails=$((fails + 1)); }

if [ -n "${KUSTOMIZE:-}" ]; then REAL_KUSTOMIZE=$KUSTOMIZE
elif [ -x "$REPO/bin/kustomize" ]; then REAL_KUSTOMIZE=$REPO/bin/kustomize
elif command -v kustomize >/dev/null; then REAL_KUSTOMIZE=$(command -v kustomize)
else echo "FAIL: no kustomize, so the overlay cannot be rendered and nothing was checked"; exit 1
fi
export REAL_KUSTOMIZE
W=$(mktemp -d) || { echo "FAIL: no scratch directory"; exit 1; }
[ -n "$W" ] || { echo "FAIL: no scratch directory"; exit 1; }
trap 'rm -rf "$W"' EXIT
# The values the stand-in cluster hands out; none of them may reach a record or a log.
LEAKS='fake-admin-pw|cm9vdDpmYWtlLWFkbWluLXB3|fake-usage-token|sk-fake-key'

# tree DIR: a committed copy of the files the four scripts read, with gradlew a stub that builds nothing.
tree() {
  local t=$1
  mkdir -p "$t/hack/lib" "$t/hack/billing-e2e-kind" "$t/services/control-api" "$t/services/billing/src/main/resources/db" || return 1
  cp -r "$REPO/config" "$t/config" && cp -r "$REPO/hack/platform-metered" "$t/hack/platform-metered" &&
    cp "$REPO/hack/platform-metered-kind.sh" "$t/hack/" &&
    cp "$REPO"/hack/lib/{kind-owned,grpc-tls,kube-token-issuer,build-stages}.sh "$t/hack/lib/" &&
    cp "$REPO"/hack/billing-e2e-kind/{load.sh,score.py} "$t/hack/billing-e2e-kind/" &&
    cp -r "$REPO/services/control-api/deploy" "$t/services/control-api/deploy" &&
    cp -r "$REPO/services/billing/src/main/resources/db/migration" "$t/services/billing/src/main/resources/db/migration" || return 1
  printf '%s\n' '#!/usr/bin/env bash' 'echo "gradlew $*" >>"$FAKE_CALLS"' >"$t/services/control-api/gradlew"
  cp "$t/services/control-api/gradlew" "$t/services/billing/gradlew"
  chmod +x "$t"/services/*/gradlew
  (cd "$t" && git init -q && git config gc.auto 0 && git -c user.name=t -c user.email=t@t add -A &&
    git -c user.name=t -c user.email=t@t commit -qm copy)
}
# edit TREE FILE OLD NEW: replaces OLD, which must be there exactly once, and commits, so the copy is still a clean tree.
edit() {
  python3 -I -B - "$1/$2" "$3" "$4" <<'PY' || return 1
import sys
path, old, new = sys.argv[1:]
text = open(path, encoding="utf-8").read()
if text.count(old) != 1:
    sys.exit("mutation: %r is in %s %d times, not once" % (old, path, text.count(old)))
open(path, "w", encoding="utf-8").write(text.replace(old, new))
PY
  git -C "$1" -c user.name=t -c user.email=t@t commit -qam edit
}
# in_fake DIR SCENARIO COMMAND...: runs the command against the stand-ins, with its state and calls under DIR.
# Its output goes to DIR/out.txt and its exit code to RC.
in_fake() {
  local d=$1 scenario=$2
  shift 2
  mkdir -p "$d/state" "$d/tmp" || return 1
  : >>"$d/calls"
  RC=0
  env PATH="$FAKES:$PATH" FAKE_STATE="$d/state" FAKE_CALLS="$d/calls" FAKE_SCENARIO="$scenario" TMPDIR="$d/tmp" \
    KUBECONFIG="$d/kubeconfig" FRESH_INSTALL=yes SETTLE_AFTER_S=1 LEDGER_POLL=1 LEDGER_WAIT=6 CAUGHT_UP_WAIT=4 READY_WAIT=5 "$@" >"$d/out.txt" 2>&1 </dev/null || RC=$?
}
REASON=""
no() { REASON=$*; return 1; }
# fresh: a new directory D for one run; the tests run side by side, so its name is not a counter.
fresh() { D=$(mktemp -d "$W/run-XXXXXX"); }

# raced DIR TOOL TARGET: a PATH on which TOOL makes the directory TARGET before it does its work.
# Each script calls that tool before it makes TARGET itself, and after its look for it if it has one.
raced() {
  mkdir -p "$1/bin" || return 1
  printf '%s\n' '#!/usr/bin/env bash' "mkdir -p '$3'" "exec $(command -v "$2") \"\$@\"" >"$1/bin/$2" && chmod +x "$1/bin/$2"
  RACED="$1/bin:$FAKES:$PATH"
}
# empty DIR: the directory is there and nothing was written into it.
empty() { [ -d "$1" ] && [ -z "$(ls -A "$1")" ]; }

# --- create-secrets.sh ------------------------------------------------------------------------------------------------
# t_secrets_made TREE: every listed object is created, from files, and no value is on a command line or in the output.
t_secrets_made() {
  local t=$1 want got f
  fresh
  in_fake "$D" pass env REPLICAS=3 bash "$t/hack/platform-metered/create-secrets.sh" ctx "$D/private"
  [ "$RC" = 0 ] || { no "exit $RC: $(tail -2 "$D/out.txt" | tr '\n' ' ')"; return 1; }
  want=$(grep -v '^#' "$t/hack/platform-metered/secrets.tsv" | awk -F'\t' '{ print tolower($2) " " $1 " " $3 }' | sort)
  got=$(sed -n 's/^kubectl .* -n \([a-z0-9-]*\) create \(secret\|configmap\) \(generic \|tls \)\?\([a-z0-9-]*\).*/\2 \1 \4/p' "$D/calls" | sort)
  [ "$want" = "$got" ] || { no "created [$(tr '\n' ';' <<<"$got")], secrets.tsv lists [$(tr '\n' ';' <<<"$want")]"; return 1; }
  for f in usage-token control-api-db-password billing-db-password admin-password; do
    [ -s "$D/private/$f" ] || { no "no value was made for $f"; return 1; }
    [ "$(stat -c %a "$D/private/$f")" = 600 ] || { no "$f is readable by others"; return 1; }
    ! grep -qF -- "$(cat "$D/private/$f")" "$D/calls" "$D/out.txt" || { no "the value of $f is on a command line or in the output"; return 1; }
  done
  [ "$(stat -c %a "$D/private")" = 700 ] || { no "the private directory is open to others"; return 1; }
  ! grep -q 'from-literal' "$D/calls" || { no "a value was passed as a literal"; return 1; }
  jq -e '."control-api".usage."replicated-sources" == [{name: "gateway", replicas: 3,
    url: "http://{replica}.gateway-replicas.gpu-platform-control-plane-system.svc:8081", "token-file": "/etc/usage-token/token"}]
    and (."control-api".tokens.issuers[0].callers == [{subject: "system:serviceaccount:billing:billing", role: "USAGE_READER"}])
    and (."control-api".users | length == 1)' "$D/private/application.yaml" >/dev/null ||
    { no "the control API's configuration does not read three replicas or bind billing alone"; return 1; }
}
# t_secrets_keep_existing TREE: one object exists already, so nothing is created and no value is made.
t_secrets_keep_existing() {
  fresh
  in_fake "$D" secret-exists env REPLICAS=3 bash "$1/hack/platform-metered/create-secrets.sh" ctx "$D/private"
  [ "$RC" = 2 ] || { no "exit $RC with a Secret that exists"; return 1; }
  ! grep -q ' create ' "$D/calls" || { no "it created beside an existing Secret: $(grep ' create ' "$D/calls" | head -2 | tr '\n' ';')"; return 1; }
  [ ! -e "$D/private" ] || { no "it made values although it refused"; return 1; }
}
# t_secrets_lookup TREE: a cluster that cannot be asked is not read as one that holds nothing.
t_secrets_lookup() {
  fresh
  in_fake "$D" lookup-fails env REPLICAS=3 bash "$1/hack/platform-metered/create-secrets.sh" ctx "$D/private"
  [ "$RC" = 2 ] && ! grep -q ' create ' "$D/calls" || { no "exit $RC, or a create, when the lookup failed"; return 1; }
}
# t_secrets_new_dir TREE: a directory that exists is refused, and so is a missing replica count.
t_secrets_new_dir() {
  fresh
  mkdir -p "$D/private"
  in_fake "$D" pass env REPLICAS=3 bash "$1/hack/platform-metered/create-secrets.sh" ctx "$D/private"
  [ "$RC" = 2 ] && [ ! -s "$D/calls" ] || { no "exit $RC, or a call, with a directory that exists"; return 1; }
  fresh
  in_fake "$D" pass env -u REPLICAS bash "$1/hack/platform-metered/create-secrets.sh" ctx "$D/private"
  [ "$RC" = 2 ] && [ ! -s "$D/calls" ] || { no "exit $RC, or a call, without REPLICAS"; return 1; }
}
# t_secrets_raced TREE: a directory another run makes meanwhile is that run's, so no value goes into it.
t_secrets_raced() {
  fresh
  raced "$D" awk "$D/private"
  in_fake "$D" pass env PATH="$RACED" REPLICAS=3 bash "$1/hack/platform-metered/create-secrets.sh" ctx "$D/private"
  [ "$RC" = 2 ] && empty "$D/private" && ! grep -q ' create ' "$D/calls" || { no "exit $RC, or it shared another run's directory"; return 1; }
}

# --- apply.sh ---------------------------------------------------------------------------------------------------------
render_kind() { "$REAL_KUSTOMIZE" build "$1/config/platform-metered-kind" >"$2" 2>"$2.err"; }
# line FILE PATTERN: the number of the first line of FILE that matches, or nothing.
line() { grep -n -m1 -- "$2" "$1" | cut -d: -f1; }
# t_apply_order TREE: each wave is applied after the one before it has rolled out.
t_apply_order() {
  local a b c d p q r s
  fresh
  render_kind "$1" "$D/render.yaml" || { no "the kind form does not render"; return 1; }
  in_fake "$D" pass bash "$1/hack/platform-metered/apply.sh" ctx "$D/render.yaml" "$D/waves"
  [ "$RC" = 0 ] || { no "exit $RC: $(tail -2 "$D/out.txt" | tr '\n' ' ')"; return 1; }
  a=$(line "$D/calls" 'apply .*wave--2\.yaml') b=$(line "$D/calls" 'apply .*wave--1\.yaml')
  c=$(line "$D/calls" 'apply .*wave-0\.yaml') d=$(line "$D/calls" 'apply .*wave-1\.yaml')
  p=$(line "$D/calls" 'rollout status deployment/postgres') q=$(line "$D/calls" 'rollout status deployment/gateway-redis')
  r=$(line "$D/calls" 'rollout status deployment/control-api') s=$(line "$D/calls" 'rollout status statefulset/gateway')
  for v in a b c d p q r s; do [ -n "${!v}" ] || { no "a wave was not applied or a rollout not waited for ($v)"; return 1; }; done
  [ "$a" -lt "$b" ] && [ "$b" -lt "$p" ] && [ "$b" -lt "$q" ] && [ "$p" -lt "$c" ] && [ "$q" -lt "$c" ] && [ "$c" -lt "$r" ] &&
    [ "$r" -lt "$d" ] && [ "$d" -lt "$s" ] ||
    { no "the order was: waves at $a $b $c $d, the stores rolled out at $p $q, the control API at $r, the gateway at $s"; return 1; }
  [ "$(grep -c 'rollout status deployment/billing-postgres' "$D/calls")" = 1 ] || { no "billing's database was not waited for"; return 1; }
}
# t_apply_stops TREE: a wave that does not roll out is the last one applied.
t_apply_stops() {
  fresh
  render_kind "$1" "$D/render.yaml" || { no "the kind form does not render"; return 1; }
  in_fake "$D" rollout-fails bash "$1/hack/platform-metered/apply.sh" ctx "$D/render.yaml" "$D/waves"
  [ "$RC" = 1 ] || { no "exit $RC when the control API did not roll out"; return 1; }
  ! grep -q 'apply .*wave-1\.yaml' "$D/calls" || { no "the gateway was applied although the control API did not roll out"; return 1; }
}
# t_apply_needs_waves TREE: an object without a wave stops it before the cluster is touched.
t_apply_needs_waves() {
  fresh
  render_kind "$1" "$D/full.yaml" || { no "the kind form does not render"; return 1; }
  python3 -I -B - "$D/full.yaml" "$D/render.yaml" <<'PY' || { no "could not strip a wave"; return 1; }
import sys, yaml
docs = [d for d in yaml.safe_load_all(open(sys.argv[1])) if d]
del docs[5]["metadata"]["annotations"]["argocd.argoproj.io/sync-wave"]
yaml.safe_dump_all(docs, open(sys.argv[2], "w"))
PY
  in_fake "$D" pass bash "$1/hack/platform-metered/apply.sh" ctx "$D/render.yaml" "$D/waves"
  [ "$RC" = 2 ] && [ ! -s "$D/calls" ] || { no "exit $RC, or a call to the cluster, with an object that has no wave"; return 1; }
}

# --- follow-request.sh ------------------------------------------------------------------------------------------------
# follow TREE SCENARIO: runs the check; the record is $D/record.
follow() {
  fresh
  in_fake "$D" "$2" bash "$1/hack/platform-metered/follow-request.sh" ctx "$D/record"
}
# t_follow_SCENARIO TREE: the exit code and the record that scenario must give.
t_follow_pass() {
  follow "$1" pass
  [ "$RC" = 0 ] || { no "exit $RC on a cluster with nothing wrong: $(tail -3 "$D/out.txt" | tr '\n' ' ')"; return 1; }
  [ "$(jq -r .verdict "$D/record/verdict.json" 2>/dev/null)" = PASS ] || { no "exit 0 without a PASS in verdict.json"; return 1; }
  [ "$(jq -r '.checks.gateway_ledger.in_window' "$D/record/verdict.json")" = 4 ] || { no "the four requests are not four ledger rows"; return 1; }
  [ "$(jq -rs 'map(.replica) | unique | length' "$D/record/gateway-records.jsonl")" = 3 ] || { no "the rows were not read from three replicas"; return 1; }
  ! grep -rqE -- "$LEAKS" "$D/record" "$D/out.txt" || { no "a credential is in the record or the output"; return 1; }
  ! grep -qE -- "$LEAKS" "$D/calls" || { no "a credential is an argument of kubectl"; return 1; }
  ! grep -q entry-other "$D/record/gateway-records.jsonl" || { no "another tenant's usage is in the record"; return 1; }
  [ "$(stat -c %a "$D/record")" = 700 ] || { no "the record can be read by others"; return 1; }
  grep -q 'delete namespace platform-check-' "$D/calls" || { no "the client namespace was left behind"; return 1; }
  [ "$(grep -c ' delete ' "$D/calls")" = 1 ] || { no "it deleted more than its own namespace"; return 1; }
}
# wrong TREE SCENARIO: the chain was followed and is wrong, so the exit is 1 and the verdict is FAIL.
wrong() {
  follow "$1" "$2"
  [ "$RC" = 1 ] || { no "exit $RC for $2: $(tail -2 "$D/out.txt" | tr '\n' ' ')"; return 1; }
  [ "$(jq -r .verdict "$D/record/verdict.json" 2>/dev/null)" = FAIL ] || { no "$2 did not leave a FAIL verdict"; return 1; }
}
# none TREE SCENARIO: the check could not be made, so the exit is 2, the reason is written, and there is no verdict.
none() {
  follow "$1" "$2"
  [ "$RC" = 2 ] || { no "exit $RC for $2: $(tail -2 "$D/out.txt" | tr '\n' ' ')"; return 1; }
  [ -s "$D/record/no-result.txt" ] && [ ! -e "$D/record/verdict.json" ] || { no "$2 left a verdict, or no reason"; return 1; }
}
t_follow_no_invoice() { wrong "$1" no-invoice && grep -q 'no invoice exists' "$D/out.txt" || { REASON=${REASON:-"the missing invoice is not named"}; return 1; }; }
t_follow_open_invoice() { wrong "$1" open-invoice; }
t_follow_wrong_amount() { wrong "$1" wrong-amount && grep -q "exact amount is not the client's tokens" "$D/out.txt" || { REASON=${REASON:-"the amount is not named"}; return 1; }; }
t_follow_missing_line() { wrong "$1" missing-line; }
t_follow_replica_not_read() { wrong "$1" replica-not-read; }
t_follow_job_failed() { wrong "$1" job-failed; }
t_follow_client_refused() { wrong "$1" client-refused; }
t_follow_ledger_down() { none "$1" ledger-down; }
# The replica answers while the ledgers settle and not when its rows are read, so the read's own refusal is what stops it.
t_follow_ledger_down_late() { none "$1" ledger-down-late; }
t_follow_no_key() { none "$1" no-key && grep -q 'issued no key' "$D/record/no-result.txt" || { REASON=${REASON:-"the missing key is not named"}; return 1; }; }
# The price and the rate would bill the tenants of a platform in use, so each sign of use ends the check before it writes there.
untouched() { none "$1" "$2" && ! grep -qE '/keys| -f -|INSERT' "$D/calls" || { REASON=${REASON:-"it changed a platform that is in use"}; return 1; }; }
t_follow_tenants_there() { untouched "$1" tenants-there; }
t_follow_no_count() { untouched "$1" no-count && grep -q 'cannot count' "$D/record/no-result.txt" || { REASON=${REASON:-"the reason is not named"}; return 1; }; }
t_follow_billing_used() { none "$1" billing-used && ! grep -q INSERT "$D/calls" || { REASON=${REASON:-"it added a price beside another's"}; return 1; }; }
t_follow_tenant_objects() {
  none "$1" tenant-objects && ! grep -q '/keys' "$D/calls" && ! grep -qE ' apply .*-f -' "$D/calls" ||
    { REASON=${REASON:-"it went on, or applied, over an object that was there"}; return 1; }
}
t_follow_namespace_there() {
  none "$1" namespace-there && ! grep -qE ' create -f -| apply .*-f -' "$D/calls" ||
    { REASON=${REASON:-"it put objects into a namespace that was there"}; return 1; }
}
t_follow_tenant_joins() { none "$1" tenant-joins && ! grep -q INSERT "$D/calls" || { REASON=${REASON:-"it priced a tenant that joined meanwhile"}; return 1; }; }
# t_follow_not_vouched TREE: without the caller's word that the install is unused, nothing is asked of the cluster.
t_follow_not_vouched() {
  fresh
  in_fake "$D" pass env -u FRESH_INSTALL bash "$1/hack/platform-metered/follow-request.sh" ctx "$D/record"
  [ "$RC" = 2 ] && [ ! -s "$D/calls" ] || { no "exit $RC, or a call, without FRESH_INSTALL"; return 1; }
}
t_follow_not_kind() { none "$1" not-kind && ! grep -qE ' (apply|create|run|exec) ' "$D/calls" || { REASON=${REASON:-"it changed a cluster that is not kind"}; return 1; }; }
t_follow_engine_down() { none "$1" engine-down; }
t_follow_no_platform() { none "$1" no-platform; }
# t_follow_raced TREE: a record another check makes meanwhile is that check's.
t_follow_raced() {
  fresh
  raced "$D" cat "$D/record"
  in_fake "$D" pass env PATH="$RACED" bash "$1/hack/platform-metered/follow-request.sh" ctx "$D/record"
  [ "$RC" = 2 ] && empty "$D/record" && [ ! -s "$D/calls" ] || { no "exit $RC, or it shared another check's record"; return 1; }
}
# t_follow_keeps_records TREE: a record that exists is not written over.
t_follow_keeps_records() {
  fresh
  mkdir -p "$D/record" && echo earlier >"$D/record/verdict.json"
  in_fake "$D" pass bash "$1/hack/platform-metered/follow-request.sh" ctx "$D/record"
  [ "$RC" = 2 ] && [ "$(cat "$D/record/verdict.json")" = earlier ] && [ ! -s "$D/calls" ] ||
    { no "exit $RC, a changed record, or a call, with a record that exists"; return 1; }
}

# --- platform-metered-kind.sh -----------------------------------------------------------------------------------------
# kind_run TREE SCENARIO [VAR=VALUE...]: runs the install in the tree; the record is $D/record.
kind_run() {
  local t=$1 scenario=$2
  shift 2
  fresh
  mkdir -p "$D/state"
  [ -z "${CLUSTERS:-}" ] || printf '%s\n' $CLUSTERS >"$D/state/clusters"
  in_fake "$D" "$scenario" env MIN_AVAIL_GIB=0 MAX_SECONDS=300 OUT="$D/record" "$@" bash "$t/hack/platform-metered-kind.sh"
}
deleted() { grep -q '^docker rm -f -v node-of-platform-metered' "$D/calls"; }
built() { grep -q '^docker build\|^gradlew ' "$D/calls"; }
t_kind_pass() {
  kind_run "$1" pass
  [ "$RC" = 0 ] || { no "exit $RC: $(tail -3 "$D/out.txt" | tr '\n' ' ')"; return 1; }
  [ "$(jq -r .verdict "$D/record/request/verdict.json" 2>/dev/null)" = PASS ] || { no "exit 0 without a PASS verdict in the record"; return 1; }
  [ "$(grep -c '^docker build' "$D/calls")" = 5 ] && [ "$(grep -c '^kind load docker-image' "$D/calls")" = 5 ] || { no "not five builds and five loads"; return 1; }
  [ "$(grep -c '^gradlew bootJar' "$D/calls")" = 2 ] || { no "not two jars"; return 1; }
  grep -q '^kind create cluster --name platform-metered --retain' "$D/calls" && deleted || { no "the cluster was not created and then deleted"; return 1; }
  ! grep -q '^kind delete' "$D/calls" || { no "the cluster was deleted by name"; return 1; }
  ! grep -rqE -- "$LEAKS" "$D/record" "$D/out.txt" || { no "a credential is in the record or the output"; return 1; }
  ! grep -q 'kind: Secret' "$D/record/rendered-platform.yaml" || { no "the kept render holds a Secret"; return 1; }
  [ -z "$(ls -A "$D/tmp")" ] || { no "the private directory was left behind: $(ls "$D/tmp" | tr '\n' ' ')"; return 1; }
  # The Secrets must be there before the first wave, and the operator before them.
  [ "$(line "$D/calls" 'set image')" -lt "$(line "$D/calls" 'create secret generic gateway-api-keys')" ] &&
    [ "$(line "$D/calls" 'create configmap control-api-ca')" -lt "$(line "$D/calls" 'apply .*wave--2\.yaml')" ] ||
    { no "the operator, the Secrets and the first wave are not in that order"; return 1; }
}
t_kind_fail_is_one() {
  kind_run "$1" no-invoice
  [ "$RC" = 1 ] && deleted || { no "exit $RC, or a cluster left, when the invoice is missing"; return 1; }
}
t_kind_setup_is_two() {
  kind_run "$1" rollout-fails
  [ "$RC" = 2 ] && deleted && [ ! -e "$D/record/request" ] || { no "exit $RC, a cluster left, or a check run, when the install failed"; return 1; }
}
t_kind_name_taken() {
  CLUSTERS="platform-metered" kind_run "$1" pass ALLOW_OTHER_KIND=1
  [ "$RC" = 2 ] && ! built && ! grep -q '^kind create\|^docker rm\|^kind delete' "$D/calls" && [ ! -e "$D/record" ] ||
    { no "exit $RC, a build, a create, a delete or a record, with the name taken"; return 1; }
}
t_kind_other_cluster() {
  CLUSTERS="platform" kind_run "$1" pass
  [ "$RC" = 2 ] && ! built && ! grep -q '^kind create' "$D/calls" || { no "exit $RC, or a build, beside another cluster"; return 1; }
  CLUSTERS="platform" kind_run "$1" pass ALLOW_OTHER_KIND=1
  [ "$RC" = 0 ] && grep -qx platform "$D/state/clusters" && [ ! -e "$D/state/nodes-platform" ] || { no "exit $RC with ALLOW_OTHER_KIND=1, or the other cluster was touched"; return 1; }
}
t_kind_dirty() {
  local t
  t=$(mktemp -u "$W/dirty-XXXXXX")
  cp -r "$1" "$t" && echo "# a change nobody committed" >>"$t/config/platform-metered/redis.yaml" || { no "could not make a dirty tree"; return 1; }
  kind_run "$t" pass
  [ "$RC" = 2 ] && ! built && grep -q 'uncommitted changes' "$D/out.txt" || { no "exit $RC, or a build, on a dirty tree"; return 1; }
}
t_kind_memory() {
  kind_run "$1" pass MIN_AVAIL_GIB=100000
  [ "$RC" = 2 ] && ! built && ! grep -q '^kind create' "$D/calls" || { no "exit $RC, or a build, without the memory it asks for"; return 1; }
}
t_kind_create_fails() {
  kind_run "$1" create-fails
  [ "$RC" = 2 ] && ! grep -q '^docker rm\|^kind delete' "$D/calls" || { no "exit $RC, or a removal, after a failed create"; return 1; }
}
t_kind_keep() {
  kind_run "$1" pass KEEP=1
  [ "$RC" = 0 ] && ! deleted || { no "exit $RC, or a deleted cluster, with KEEP=1"; return 1; }
}
t_kind_undeleted() {
  kind_run "$1" pass FAKE_RM_FAILS=1
  [ "$RC" = 1 ] || { no "exit $RC although the run passed and could not remove its cluster"; return 1; }
}
# t_kind_no_verdict TREE: a check that exits 0 and leaves no verdict is no result.
t_kind_raced() {
  fresh
  raced "$D" mktemp "$D/record"
  mkdir -p "$D/state"
  in_fake "$D" pass env PATH="$RACED" MIN_AVAIL_GIB=0 MAX_SECONDS=300 OUT="$D/record" bash "$1/hack/platform-metered-kind.sh"
  [ "$RC" = 2 ] && empty "$D/record" && ! built || { no "exit $RC, or it shared another run's record"; return 1; }
}
t_kind_no_verdict() {
  local t
  t=$(mktemp -u "$W/noverdict-XXXXXX")
  cp -r "$1" "$t" && printf '%s\n' '#!/usr/bin/env bash' 'exit 0' >"$t/hack/platform-metered/follow-request.sh" &&
    git -C "$t" -c user.name=t -c user.email=t@t commit -qam stub || { no "could not stub the check"; return 1; }
  kind_run "$t" pass
  [ "$RC" = 2 ] || { no "exit $RC although the record holds no verdict"; return 1; }
}
# t_kind_bad_render TREE: an overlay that breaks a rule is refused before anything is built.
t_kind_bad_render() {
  local t
  t=$(mktemp -u "$W/badrender-XXXXXX")
  cp -r "$1" "$t" && edit "$t" config/platform-metered-kind/kustomization.yaml $'  newName: gateway\n  newTag: platform-metered' $'  newName: gateway\n  newTag: latest' ||
    { no "could not break the overlay"; return 1; }
  kind_run "$t" pass
  [ "$RC" = 2 ] && ! built && grep -q 'breaks a rule' "$D/out.txt" || { no "exit $RC, or a build, with an overlay that breaks a rule"; return 1; }
}

SECRETS="t_secrets_made t_secrets_keep_existing t_secrets_lookup t_secrets_new_dir t_secrets_raced"
APPLY="t_apply_order t_apply_stops t_apply_needs_waves"
FOLLOW="t_follow_pass t_follow_no_invoice t_follow_open_invoice t_follow_wrong_amount t_follow_missing_line t_follow_replica_not_read
  t_follow_job_failed t_follow_client_refused t_follow_ledger_down t_follow_ledger_down_late t_follow_no_key t_follow_engine_down t_follow_no_platform t_follow_keeps_records
  t_follow_tenant_objects t_follow_tenants_there t_follow_no_count t_follow_billing_used t_follow_not_kind t_follow_namespace_there t_follow_tenant_joins
  t_follow_not_vouched t_follow_raced"
KIND="t_kind_pass t_kind_fail_is_one t_kind_setup_is_two t_kind_name_taken t_kind_other_cluster t_kind_dirty t_kind_memory
  t_kind_create_fails t_kind_keep t_kind_undeleted t_kind_no_verdict t_kind_bad_render t_kind_raced"
case ${ONLY:-all} in
  all) TESTS="$SECRETS $APPLY $FOLLOW $KIND" ;;
  secrets) TESTS=$SECRETS ;; apply) TESTS=$APPLY ;; follow) TESTS=$FOLLOW ;; kind) TESTS=$KIND ;;
  *) echo "FAIL: ONLY must be secrets, apply, follow or kind"; exit 1 ;;
esac
# One name per word with single spaces between, because a mutant below is matched to its test by " name ".
# shellcheck disable=SC2086,SC2116 # the word splitting is the point
TESTS=$(echo $TESTS)

# The tests wait on real clocks for a few seconds each, so they run side by side, JOBS at a time.
JOBS=${JOBS:-8}
# start TEST TREE FILE: runs the test in the background and leaves "pass" or "fail <reason>" in FILE.
start() {
  while [ "$(jobs -rp | wc -l)" -ge "$JOBS" ]; do wait -n; done
  (
    REASON=""
    if "$1" "$2"; then echo pass >"$3"; else echo "fail $REASON" >"$3"; fi
  ) &
}

# --- the tree as it is: every test passes.
T=$W/tree
tree "$T" || { echo "FAIL: could not copy the tree"; exit 1; }
mkdir -p "$W/results"
ran=0
for t in $TESTS; do
  start "$t" "$T" "$W/results/$t"
  ran=$((ran + 1))
done
wait
for t in $TESTS; do
  # A test that left no result did not run to its end, and that is not a pass.
  res=$(cat "$W/results/$t" 2>/dev/null) || res="fail it left no result"
  if [ "$res" = pass ]; then ok "${t#t_}"; else bad "${t#t_}: ${res#fail }"; fi
done
[ "$ran" -gt 0 ] || bad "no test ran"

# --- each guard, removed once: the test that holds it must fail.
# mutant TEST FILE OLD NEW: TEST must fail on a copy of the tree in which OLD is NEW.
mutants=0
MUTANTS=()
mutant() {
  local t=$1 file=$2 m
  case " $TESTS " in *" $t "*) ;; *) return 0 ;; esac
  mutants=$((mutants + 1))
  m=$W/mutant-$mutants
  cp -r "$T" "$m" && edit "$m" "$file" "$3" "$4" || { bad "mutant $mutants of $file could not be made"; return; }
  MUTANTS+=("$mutants|$t|$file|$(head -1 <<<"$3" | cut -c1-90)")
  start "$t" "$m" "$W/results/mutant-$mutants"
}
CS=hack/platform-metered/create-secrets.sh
AP=hack/platform-metered/apply.sh
FR=hack/platform-metered/follow-request.sh
KS=hack/platform-metered-kind.sh
mutant t_secrets_keep_existing "$CS" '[ -z "$found" ] || refuse "$kind $ns/$name already exists' 'true || refuse "$kind $ns/$name already exists'
mutant t_secrets_made "$CS" 'create secret generic gateway-usage-token --from-file=token="$DIR/usage-token"' \
  'create secret generic gateway-usage-token --from-literal=token="$(cat "$DIR/usage-token")"'
mutant t_secrets_made "$CS" $'make "Secret $BNS/billing-db" -n "$BNS" create secret generic billing-db --from-file=password="$DIR/billing-db-password"\n' ''
mutant t_secrets_made "$CS" 'secret_file() { (umask 077 && random >"$DIR/$1")' 'secret_file() { (umask 022 && random >"$DIR/$1")'
mutant t_secrets_new_dir "$CS" '[ ! -e "$DIR" ] || refuse' 'true || refuse'
mutant t_secrets_new_dir "$CS" '[[ $REPLICAS =~ ^[1-9][0-9]?$ ]] || refuse' 'REPLICAS=${REPLICAS:-3}; true || refuse'
mutant t_secrets_raced "$CS" '&& mkdir "$DIR")' '&& mkdir -p "$DIR")'
mutant t_follow_raced "$FR" '&& mkdir "$OUT" ||' '&& mkdir -p "$OUT" ||'
mutant t_kind_raced "$KS" '&& mkdir "$OUT" ||' '&& mkdir -p "$OUT" ||'
mutant t_apply_order "$AP" 'kwait -n "$ns" rollout status "$kind/$name"' 'true -n "$ns" rollout status "$kind/$name"'
mutant t_apply_stops "$AP" $'did not roll out within ${ROLLOUT_WAIT}s" >&2; exit 1; }' $'did not roll out within ${ROLLOUT_WAIT}s" >&2; }'
mutant t_apply_needs_waves "$AP" '|| refuse "the render could not be split into waves, or holds none"' '|| true'
mutant t_follow_no_invoice "$FR" 'if [ "$rc" = 0 ] && [ "$verdict" = PASS ] && [ "$invoice_final" = true ]; then' 'if true; then'
mutant t_follow_replica_not_read "$FR" $'AND caught_up_at >= TIMESTAMPTZ \'$TO\'" 2>>"$LOG")" = "$REPLICAS" ]; }' \
  $'AND caught_up_at >= TIMESTAMPTZ \'$TO\'" 2>>"$LOG")" != "" ]; }'
mutant t_follow_pass "$FR" $'for ((i = 0; i < REPLICAS; i++)); do\n  after=0' $'for ((i = 0; i < 1; i++)); do\n  after=0'
mutant t_follow_ledger_down_late "$FR" 'no_result "could not read the ledger of gateway-$i"' 'break'
mutant t_follow_no_key "$FR" $'jq -r \'.secret // empty\' 2>>"$LOG") && [ -n "$KEY" ] ||' $'jq -r \'.secret // empty\' 2>>"$LOG") ||'
mutant t_follow_tenants_there "$FR" '[ "$used" = 0 ] || no_result' 'true || no_result'
mutant t_follow_no_count "$FR" 'no_result "cannot count the control API' 'true "cannot count the control API'
mutant t_follow_billing_used "$FR" '[ "$seeded" = 0 ] || no_result' 'true || no_result'
mutant t_follow_tenant_objects "$FR" 'k create -f - >>"$LOG" 2>&1 <<EOF' 'k apply -f - >>"$LOG" 2>&1 <<EOF'
mutant t_follow_namespace_there "$FR" '|| no_result "could not create the tenant'"'"'s namespace $SERVING_NS' '|| true "could not create the tenant'"'"'s namespace $SERVING_NS'
mutant t_follow_tenant_joins "$FR" '[ "$others" = 0 ] || no_result' 'true || no_result'
mutant t_follow_not_vouched "$FR" '[ "${FRESH_INSTALL:-}" = yes ] || refuse' 'true || refuse'
mutant t_follow_not_kind "$FR" '[ "$nodes" = kind ] || no_result' 'true || no_result'
mutant t_follow_not_kind "$FR" 'length > 0 and all then' 'length > 0 and any then'
mutant t_follow_pass "$FR" 'select(.tenant == $t) | ' ''
mutant t_follow_pass "$FR" $'umask 077\n' ''
mutant t_follow_pass "$FR" 'wget_as "Bearer $USAGE_TOKEN" -q' 'wget_as "" --header "Authorization: Bearer $USAGE_TOKEN" -q'
mutant t_follow_keeps_records "$FR" '&& mkdir "$OUT" ||' '&& mkdir -p "$OUT" ||'
mutant t_follow_pass "$FR" $'  rm -rf "$WORK"\n  if [ -n "$OWN_NS" ]; then' $'  rm -rf "$WORK"\n  if false; then'
mutant t_kind_name_taken "$KS" 'if grep -qxF -- "$CLUSTER" <<<"$listed"; then' 'if false; then'
mutant t_kind_other_cluster "$KS" 'if [ -n "$listed" ] && [ "$ALLOW_OTHER_KIND" != 1 ]; then' 'if false; then'
mutant t_kind_dirty "$KS" '[ -z "$dirty" ] || die_early' 'true || die_early'
mutant t_kind_memory "$KS" '[ "$mem_kb" -ge $((10#$MIN_AVAIL_GIB * 1024 * 1024)) ] ||' 'true ||'
mutant t_kind_undeleted "$KS" 'if ! teardown && [ "$rc" = 0 ]; then rc=1; fi' 'teardown'
mutant t_kind_no_verdict "$KS" 'if [ "$rc" = 0 ] && [ "$verdict" != PASS ]; then' 'if false; then'
mutant t_kind_bad_render "$KS" $'render.py check "$WORK/platform-metered-kind.yaml" --kind 2>&1) ||' $'render.py check "$WORK/platform-metered-kind.yaml" --kind 2>&1) || true ||'
mutant t_kind_keep "$KS" 'if [ "$KEEP" = 1 ]; then' 'if false; then'
mutant t_kind_pass "$KS" $'  rm -rf "$WORK"\n  teardown\n}' $'  teardown\n}'
mutant t_kind_setup_is_two "$KS" '>>"$LOG" 2>&1 || die "apply the platform"' '>>"$LOG" 2>&1 || true'
wait
for entry in "${MUTANTS[@]}"; do
  IFS='|' read -r n t file what <<<"$entry"
  res=$(cat "$W/results/mutant-$n" 2>/dev/null) || res=""
  case $res in
    pass) bad "a guard of $file can be removed and ${t#t_} still passes: $what" ;;
    fail*) ok "without its guard in $file, ${t#t_} fails: $(cut -c6-120 <<<"$res")" ;;
    *) bad "the test of mutant $n of $file left no result" ;;
  esac
done
[ "$mutants" -gt 0 ] || bad "no guard was removed, so nothing shows that the tests can fail"

if [ "$fails" != 0 ]; then echo "check-platform-metered-kind: FAILED ($fails)"; exit 1; fi
echo "check-platform-metered-kind: $ran tests pass on the tree and $mutants removed guards are each noticed"
