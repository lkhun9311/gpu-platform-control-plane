#!/usr/bin/env bash
# shellcheck disable=SC2016 # the stub bodies are written literally; they expand when the stubs run
# Checks hack/billing-e2e-kind.sh and its scorer without a cluster.
#
# The script runs in a committed copy of the files it needs, with kind, docker, kubectl and gradlew stubbed, so no
# cluster, image or network is touched:
#   1. a bad N, C, MIN_AVAIL_GIB or CAUGHT_UP_WAIT, low memory, a dirty tree, an unreadable cluster list, its own name
#      taken, or another cluster present each stop it before anything is built or written, and nothing is created;
#   2. ALLOW_OTHER_KIND=1 lets it past the other-cluster refusal to its builds;
#   3. a failed kind create leaves every node alone, because only a cluster this run made is ever deleted.
# The cell scorer runs on cell directories built by hack/billing-e2e-kind/test_score_cells.py.
# The scorer runs on a run directory built here in the shapes its producers write (busybox wget -S, the gateway's
# /usage/records page, Postgres row_to_json), once whole and once per defect, and each defect must turn it FAIL.
set -uo pipefail
REPO=$(cd "$(dirname "$0")/../.." && pwd)
TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT
fail=0
ok() { echo "ok: $*"; }
bad() { echo "FAIL: $*"; fail=1; }

# Extracting the shipped function keeps this check independent of a cluster while exercising the production definition.
extract_function() {
  awk -v fn="$1" '
    $0 ~ "^" fn "\\(\\) \\{" { inside = 1 }
    inside { print }
    inside && /^}/ { exit }
  ' "$2"
}
migration_function=$TMP/billing-migrations.sh
extract_function billing_migrations "$REPO/hack/billing-e2e-kind.sh" >"$migration_function"
expected_migrations=$(cd "$REPO" && for f in services/billing/src/main/resources/db/migration/V*__*.sql; do
  v=${f##*/V}
  printf '%s\n' "${v%%__*}"
done)
migration_function_matches() {
  actual_migrations=$(cd "$REPO" && source "$migration_function" && billing_migrations)
  [ "$actual_migrations" = "$expected_migrations" ]
}
if migration_function_matches; then
  ok "billing_migrations lists exactly the migration files' versions"
else
  bad "billing_migrations listed '$actual_migrations', expected '$expected_migrations'"
fi
cp "$migration_function" "$migration_function.saved"
printf '%s\n' 'billing_migrations() {' '  printf '\''%s\n'\'' 1 2' '}' >"$migration_function"
if migration_function_matches; then
  bad "a billing_migrations function hard-coded to versions 1 and 2 passed the directory check"
else
  ok "the migration directory check rejects versions hard-coded to 1 and 2"
fi
mv "$migration_function.saved" "$migration_function"
if ! migration_function_matches; then
  bad "billing_migrations was not restored after the mutation"
fi

# --- the script's refusals.
R=$TMP/repo
mkdir -p "$R/hack/lib" "$R/hack/billing-e2e-kind" "$R/services/control-api" "$R/services/billing" "$TMP/bin"
cp "$REPO/hack/billing-e2e-kind.sh" "$R/hack/"
cp "$REPO/hack/lib/build-stages.sh" "$REPO/hack/lib/kind-owned.sh" "$REPO/hack/lib/grpc-tls.sh" "$REPO/hack/lib/kube-token-issuer.sh" "$R/hack/lib/"
cp "$REPO/hack/billing-e2e-kind/score.py" "$REPO/hack/billing-e2e-kind/score_cells.py" \
  "$REPO"/hack/billing-e2e-kind/{evidence,decide,compare_class,expect_class}.py "$REPO/hack/billing-e2e-kind/load.sh" \
  "$REPO"/hack/billing-e2e-kind/{streams-in-flight,streams-growing,kill-process}.sh "$R/hack/billing-e2e-kind/"
printf '%s\n' '#!/usr/bin/env bash' 'echo "gradlew $*" >>"$CALLS"' 'exit 0' >"$R/services/control-api/gradlew"
cp "$R/services/control-api/gradlew" "$R/services/billing/gradlew"
chmod +x "$R"/services/*/gradlew
(cd "$R" && git init -q && git -c user.name=t -c user.email=t@t add -A && git -c user.name=t -c user.email=t@t commit -qm copy)

# kind lists $LISTED (none when empty), fails the list with FAIL_LIST=1, and fails every create, as a lost race does.
printf '%s\n' '#!/usr/bin/env bash' 'echo "kind $*" >>"$CALLS"' \
  'case "$1 $2" in' \
  '  "get clusters") [ "${FAIL_LIST:-0}" = 1 ] && { echo "cannot reach docker" >&2; exit 1; }' \
  '    if [ -z "${LISTED:-}" ]; then echo "No kind clusters found." >&2; else printf "%s\n" $LISTED; fi ;;' \
  '  "create cluster") echo "node(s) already exist" >&2; exit 1 ;;' \
  'esac' 'exit 0' >"$TMP/bin/kind"
printf '%s\n' '#!/usr/bin/env bash' 'echo "docker $*" >>"$CALLS"' 'exit 0' >"$TMP/bin/docker"
# kubectl fails, so a run that got past create would stop at its first cluster step.
printf '%s\n' '#!/usr/bin/env bash' 'echo "kubectl $*" >>"$CALLS"' 'exit 1' >"$TMP/bin/kubectl"
chmod +x "$TMP"/bin/*

# attempt NAME ENV...: runs the script in the copy with ENV and records its exit code, output and calls.
attempt() {
  local name=$1
  shift
  CALLS=$TMP/calls-$name
  : >"$CALLS"
  rc=0
  (cd "$R" && env PATH="$TMP/bin:$PATH" CALLS="$CALLS" TMPDIR="$TMP" HOME="$TMP/home" KUBECONFIG="$TMP/kubeconfig" \
    "$@" timeout -k 5 60 bash hack/billing-e2e-kind.sh) >"$TMP/out-$name" 2>&1 </dev/null || rc=$?
  out=$(cat "$TMP/out-$name")
}
# untouched NAME: nothing was built, created, deleted or written.
untouched() {
  local made
  made=$(grep -E '^(kind create|kind delete|kind load|docker build|docker rm|gradlew)' "$CALLS" || true)
  [ -z "$made" ] || { bad "$1: it went on to $(tr '\n' ';' <<<"$made")"; return; }
  [ ! -e "$R/results" ] || { bad "$1: it wrote $R/results"; rm -rf "$R/results"; return; }
  ok "$1"
}
refused() {
  local name=$1 want=$2
  shift 2
  attempt "$name" "$@"
  if [ "$rc" = 0 ] || [ "$rc" = 124 ]; then bad "$name: exit $rc, not a refusal: ${out:0:200}"
  elif ! grep -qF -- "$want" <<<"$out"; then bad "$name: refused without saying '$want': ${out:0:200}"
  else untouched "$name: refused ($want) with nothing built, created or written"; fi
}
refused n-word "N must be" N=abc MIN_AVAIL_GIB=0
refused n-zero "N must be" N=0 MIN_AVAIL_GIB=0
refused c-zero "C must be" C=0 MIN_AVAIL_GIB=0
refused c-over-n "C must be" N=2 C=3 MIN_AVAIL_GIB=0
refused mem-word "MIN_AVAIL_GIB must be" MIN_AVAIL_GIB=8G
refused stop-word "STOP_ON_NO_RESULT must be" STOP_ON_NO_RESULT=yes MIN_AVAIL_GIB=0
refused wait-word "CAUGHT_UP_WAIT must be" CAUGHT_UP_WAIT=2m MIN_AVAIL_GIB=0
refused low-memory "MemAvailable is" MIN_AVAIL_GIB=100000000
refused list-fails "could not list the kind clusters" FAIL_LIST=1 MIN_AVAIL_GIB=0
refused name-taken "a kind cluster named billing-e2e already exists" LISTED="platform billing-e2e" MIN_AVAIL_GIB=0
refused other-cluster "other kind clusters exist" LISTED=platform MIN_AVAIL_GIB=0
# The scripts the run's Pods run are read before anything is built, so a run without them stops at once and not
# after its cluster and images exist.
for f in load.sh streams-in-flight.sh streams-growing.sh kill-process.sh; do
  mv "$R/hack/billing-e2e-kind/$f" "$TMP/$f.saved"
  refused "no-$f" "cannot read hack/billing-e2e-kind/$f" MIN_AVAIL_GIB=0
  mv "$TMP/$f.saved" "$R/hack/billing-e2e-kind/$f"
done
# TARGET=existing installs a whole stack, so it says twice where, and it takes only images of the commit that it runs.
printf 'IMAGES_COMMIT=%s\nCONTROLLER_IMAGE=a\nGATEWAY_IMAGE=b\nSTUB_IMAGE=c\nCONTROL_API_IMAGE=d\n' "$(git -C "$R" rev-parse HEAD)" >"$TMP/images.env"
echo "IMAGES_COMMIT=other" >"$TMP/other.env"
existing=(TARGET=existing KCTX=c CONFIRM_CONTEXT=c AFTER_SETUP=x IMAGES_ENV="$TMP/images.env")
refused target-word "TARGET must be" TARGET=gke
refused existing-no-context "both naming the cluster" "${existing[@]}" KCTX=
refused existing-other-context "both naming the cluster" "${existing[@]}" CONFIRM_CONTEXT=d
refused existing-no-study "none is named" "${existing[@]}" AFTER_SETUP=
refused existing-other-commit "and not of HEAD" "${existing[@]}" IMAGES_ENV="$TMP/other.env"
refused existing-no-image "names no BILLING_IMAGE" "${existing[@]}"
echo "# a local edit" >>"$R/hack/lib/kind-owned.sh"
refused dirty "uncommitted changes" MIN_AVAIL_GIB=0
git -C "$R" checkout -q -- hack/lib/kind-owned.sh

# Past the other-cluster gate with the override, the run builds, and the stubbed create then stops it.
attempt allowed ALLOW_OTHER_KIND=1 LISTED=platform MIN_AVAIL_GIB=0
made=$(grep -E '^(kind delete|docker rm)' "$CALLS" || true)
if [ "$rc" = 1 ] && grep -q '^gradlew bootJar' "$CALLS" && grep -q 'FAILED at: kind create' "$R"/results/billing-e2e-kind/*/log.txt 2>/dev/null \
  && [ -z "$made" ]; then
  ok "ALLOW_OTHER_KIND=1 passes the gate to the builds, and the run removes nothing"
else
  bad "ALLOW_OTHER_KIND=1: exit $rc, calls $(tr '\n' ';' <"$CALLS" | cut -c1-300)"
fi
rm -rf "$R/results"

# A failed create, with every build stubbed to succeed, removes nothing, though kind may have left a node behind.
attempt create-fails MIN_AVAIL_GIB=0
made=$(grep -E '^(kind delete|docker rm)' "$CALLS" || true)
if [ "$rc" = 1 ] && grep -q '^kind create cluster --name billing-e2e' "$CALLS" && [ -z "$made" ] \
  && grep -q '^gradlew bootJar' "$CALLS" && [ "$(grep -c '^docker build' "$CALLS")" = 5 ]; then
  ok "a failed create after five image builds and two jars stops the run and removes nothing"
else
  bad "a failed create: exit $rc, calls $(tr '\n' ';' <"$CALLS" | cut -c1-400)"
fi
rm -rf "$R/results"

# --- TARGET=existing on a cluster that still holds another branch's definitions under another field manager.
# The paid run of 2026-12-29 ended there: Argo CD had left its definitions, and the apply without a force was a conflict.
# kubectl refuses the definitions without --force-conflicts as that cluster did, and fails the first step after them.
mkdir -p "$TMP/exbin"
printf '%s\n' '#!/usr/bin/env bash' 'echo "kubectl $*" >>"$CALLS"' 'case "$*" in' \
  '  "kustomize "*) echo "kind: List" ;;' \
  '  *"apply --server-side"*"/crd.yaml"*) case "$*" in *--force-conflicts*) exit 0 ;; esac' \
  '    echo "error: Apply failed with 1 conflict: conflict with \"argocd-controller\": .spec.versions" >&2; exit 1 ;;' \
  '  *"create namespace"*) exit 1 ;;' 'esac' 'exit 0' >"$TMP/exbin/kubectl"
chmod +x "$TMP/exbin/kubectl"
echo "BILLING_IMAGE=e" >>"$TMP/images.env"
attempt handover PATH="$TMP/exbin:$TMP/bin:$PATH" "${existing[@]}"
handover_log=$(cat "$R"/results/billing-e2e-kind/*/log.txt 2>/dev/null)
if grep -q 'FAILED at: namespace gpu-platform-control-plane-system' <<<"$handover_log" && ! grep -q 'FAILED at: CRDs' <<<"$handover_log"; then
  ok "definitions that another field manager left are taken over, and the run goes on"
else
  bad "the run did not get past definitions another manager left: exit $rc, $(grep 'FAILED at' <<<"$handover_log" | head -1)"
fi
# Only the definitions are forced: Kueue, the operator and the gateway meeting an owner is a cluster that was not cleared.
forced=$(grep -E '^kubectl .*apply --server-side' "$CALLS" | grep -- '--force-conflicts' | grep -v '/crd\.yaml' || true)
if grep -q '^kubectl .*apply --server-side -f .*/kueue-controller\.yaml' "$CALLS" && [ -z "$forced" ]; then
  ok "and no other apply is forced"
else
  bad "an apply other than the definitions' is forced, or Kueue's was not seen: ${forced:0:200}"
fi
rm -rf "$R/results"
# hack/e2e-kind/run.sh installs on a session's cluster after the same clear, and probes with a dry run first.
crd_applies=$(grep -c 'kustomize config/crd | k apply --server-side' "$REPO/hack/e2e-kind/run.sh")
crd_forced=$(grep -c 'kustomize config/crd | k apply --server-side --force-conflicts' "$REPO/hack/e2e-kind/run.sh")
if [ "$crd_applies" = 2 ] && [ "$crd_forced" = 2 ]; then
  ok "hack/e2e-kind/run.sh takes the definitions over in its probe and in its apply"
else
  bad "hack/e2e-kind/run.sh applies the definitions $crd_applies time(s) and forces $crd_forced of them; both of two must be forced"
fi

# --- TARGET=eks: the stack must carry the control API's ingest gaps migration, whatever version number it has.
# Another branch's control API also has a version 3 (usage trace id), so a check by number alone admits a stack whose
# binaries lack the gaps the cells score, and the run would then record old behaviour under this commit.
# kubectl answers as the integration stack would, and runs each psql query against a Flyway history in SQLite.
mkdir -p "$TMP/eksbin"
cat >"$TMP/eksbin/kubectl" <<'PY'
#!/usr/bin/env python3
import base64, os, sqlite3, sys
args = sys.argv[1:]
with open(os.environ["CALLS"], "a") as f:
    f.write("kubectl " + " ".join(args) + "\n")
s = " ".join(args)
if "get namespace" in s:
    print(os.environ["EKSINT_RUN"], end="")
elif "get service gateway-usage -o json" in s:
    print('{"apiVersion": "v1", "kind": "Service", "metadata": {"name": "gateway-usage", "namespace": "eksint-gateway"}, "spec": {}}')
elif "get service gateway-usage" in s:
    pass
elif "secret control-api-config" in s:
    print(base64.b64encode(b'control-api:\n  users:\n    - {name: root, password: "{noop}pw", role: ADMIN}\n').decode(), end="")
elif "secret usage-token" in s:
    print(base64.b64encode(b"tok").decode(), end="")
elif "psql" in s and "flyway_schema_history" in args[-1]:
    base = [("1", "control api", 1), ("2", "ingest caught up", 1)]
    history = {
        "trace": base + [("3", "usage trace id", 1)],
        "gaps": base + [("3", "ingest gaps", 1)],
        "both": base + [("3", "usage trace id", 1), ("4", "ingest gaps", 1)],
        "gaps-failed": base + [("3", "ingest gaps", 0)],
    }[os.environ["HISTORY"]]
    db = sqlite3.connect(":memory:")
    db.execute("CREATE TABLE flyway_schema_history (version TEXT, description TEXT, success BOOLEAN)")
    db.executemany("INSERT INTO flyway_schema_history VALUES (?, ?, ?)", history)
    print(db.execute(args[-1]).fetchone()[0])
else:
    sys.exit(1)
PY
chmod +x "$TMP/eksbin/kubectl"
# attached NAME HISTORY: runs TARGET=eks against that history; it went past the stack checks if it made its namespace.
attached() {
  attempt "$1" PATH="$TMP/eksbin:$TMP/bin:$PATH" TARGET=eks KCTX=stack EKSINT_RUN=run-1 HISTORY="$2"
  rm -rf "$R/results"
  grep -q '^kubectl --context stack create namespace' "$CALLS"
}
for h in trace gaps-failed; do
  if attached "eks-$h" "$h"; then
    bad "TARGET=eks with history '$h' went past the stack checks: $(tr '\n' ';' <"$CALLS" | cut -c1-300)"
  elif [ "$rc" = 1 ] && grep -qF "has no successful ingest gaps migration" <<<"$out"; then
    ok "TARGET=eks refuses a control API whose history '$h' holds no successful ingest gaps migration"
  else
    bad "TARGET=eks with history '$h': exit $rc without the ingest gaps refusal: ${out:0:300}"
  fi
done
for h in gaps both; do
  if attached "eks-$h" "$h"; then
    ok "TARGET=eks attaches to a control API whose history '$h' holds the ingest gaps migration"
  else
    bad "TARGET=eks with history '$h' did not reach its namespace: exit $rc: ${out:0:300}"
  fi
done

# --- the scorer.
cat >"$TMP/mk.py" <<'PY'
"""Writes a run directory that scores PASS, then applies the one defect named in argv[2]."""
import decimal, json, os, re, sys

D = decimal.Decimal
out, defect = sys.argv[1], sys.argv[2]
os.makedirs(os.path.join(out, "client-raw", "out"))
tenant, model, prefix = "load", "qwen2.5-3b-instruct", "billing-e2e-abcd"
frm, to = "2026-12-12T10:00:00Z", "2026-12-12T10:05:00Z"
prompt = [3, 18, 102, 402]
completion = [2000, 2000, 2000, 2000]


def dump(name, obj):
    # Postgres writes NUMERIC as a bare JSON number, so a Decimal is written unquoted, as row_to_json would.
    text = json.dumps(obj, default=lambda d: "@@%s@@" % d)
    text = re.sub(r'"@@([0-9.]+)@@"', r"\1", text)
    with open(os.path.join(out, name), "w") as f:
        f.write(text + "\n")


settings = {"commit": "0" * 40, "clean": True, "tenant": tenant, "model": model, "n": 4, "c": 2, "window_from": frm,
            "window_to": to, "request_id_prefix": prefix, "price_version": 1, "stub_uri": "stub://x",
            "settle_after": "10s", "smoke_tries": 1, "caught_up_at_launch": defect not in ("not-caught-up", "not-caught-up-accepted"),
            "accept_not_caught_up": ["OPEN"] if defect == "not-caught-up-accepted" else []}
dump("settings.json", settings)
raw = os.path.join(out, "client-raw", "out")
for i in range(4):
    # busybox wget -S writes the response's status line to stderr, indented.
    open(os.path.join(raw, "%d.hdr" % i), "w").write("Connecting to gateway (192.0.2.10:8080)\n  HTTP/1.1 200 OK\n  Content-Type: text/event-stream\n")
    events = ['data: {"choices":[{"delta":{"content":"x"}}]}']
    if not (defect == "client-no-usage" and i == 2):
        events.append('data: {"choices":[],"usage":{"prompt_tokens":%d,"completion_tokens":%d}}' % (prompt[i], completion[i]))
    events.append("data: [DONE]")
    open(os.path.join(raw, "%d.body" % i), "w").write("\n\n".join(events) + "\n\n")
# no-good-request: every client wget failed, so the expected money is a sum over nothing.
bad_exit = 1 if defect == "no-good-request" else 0
open(os.path.join(raw, "exit.0"), "w").write("0 %d\n2 %d\n" % (bad_exit, bad_exit))
open(os.path.join(raw, "exit.1"), "w").write("1 %d\n3 %d\n" % (bad_exit, bad_exit))

gw = [{"accuracy": "engine_final", "contentEvents": 0, "costUSD": None, "cutShort": "", "endedAt": "2026-12-12T09:59:57.123456789Z",
       "entryId": "smoke-entry", "inputTokens": 1, "model": model, "outcome": "completed", "outputTokens": 32,
       "priceSource": "", "requestId": "", "seq": 1, "startedAt": "2026-12-12T09:59:57Z", "status": 200, "tenant": tenant}]
for i in range(4):
    gw.append({"accuracy": "engine_final", "contentEvents": 0, "costUSD": None, "cutShort": "",
               "endedAt": "2026-12-12T10:01:%02d.987654321Z" % i, "entryId": "e%d" % i, "inputTokens": prompt[i],
               "model": model, "outcome": "completed", "outputTokens": completion[i], "priceSource": "",
               "requestId": "%s-%d" % (prefix, i), "seq": i + 2, "startedAt": "2026-12-12T10:01:00Z", "status": 200, "tenant": tenant})
if defect == "gateway-stranger":
    gw.append(dict(gw[1], entryId="e9", requestId="someone-else", seq=9))
with open(os.path.join(out, "gateway-records.jsonl"), "w") as f:
    for r in gw:
        f.write(json.dumps(r) + "\n")
cal = [{"entry_id": r["entryId"], "request_id": r["requestId"], "tenant_id": tenant, "model": model, "outcome": "completed",
        "input_tokens": r["inputTokens"], "output_tokens": r["outputTokens"],
        "ended_at": r["endedAt"][:26] + "+00:00"} for r in gw]
if defect == "control-api-missing":
    cal = cal[:-1]
dump("control-api-ledger.json", cal)

pin, pout = D("3.000000"), D("15.000000")
lines = []
for i in range(4):
    lines.append({"tenant_id": tenant, "window_from": "2026-12-12T10:00:00+00:00", "window_to": "2026-12-12T10:05:00+00:00",
                  "entry_id": "e%d" % i, "model": model, "outcome": "completed", "input_tokens": prompt[i],
                  "output_tokens": completion[i], "input_usd": (D(prompt[i]) * pin / D(10**6)).quantize(D("1e-12")),
                  "output_usd": (D(completion[i]) * pout / D(10**6)).quantize(D("1e-12")),
                  "ended_at": "2026-12-12T10:01:%02d.987654+00:00" % i, "accuracy": "engine_final"})
exact = sum(l["input_usd"] + l["output_usd"] for l in lines)
total = exact.quantize(D("0.01"), rounding=decimal.ROUND_HALF_EVEN)
krw = (total * D("1400.000000")).quantize(D("1"), rounding=decimal.ROUND_HALF_EVEN)
if defect == "line-dropped":
    lines = lines[:-1]
if defect == "line-tokens":
    lines[1]["output_tokens"] += 1
if defect == "line-partial":
    lines[2]["accuracy"] = "engine_partial"
dump("invoice-lines.json", lines)
inv = {"tenant_id": tenant, "window_from": "2026-12-12T10:00:00+00:00", "window_to": "2026-12-12T10:05:00+00:00",
       "price_version": 1, "status": "RECONCILED", "final": True, "requests": 4, "input_tokens": sum(prompt),
       "output_tokens": sum(completion), "amount_usd_exact": exact, "total_usd": total, "fx_rate_id": 1,
       "total_krw": krw, "created_at": "2026-12-12T10:05:20+00:00", "finalized_at": "2026-12-12T10:05:21+00:00"}
if defect == "status-mismatch":
    inv.update(status="MISMATCH", final=False, finalized_at=None)
if defect == "total-usd":
    inv["total_usd"] = total + D("0.01")
if defect == "exact-usd":
    inv["amount_usd_exact"] = exact + D("0.000001")
if defect == "total-krw":
    inv["total_krw"] = krw + 1
if defect == "header-requests":
    inv["requests"] = 5
if defect in ("not-caught-up", "not-caught-up-accepted"):
    inv.update(status="OPEN", final=False, finalized_at=None, requests=None, amount_usd_exact=None, total_usd=None,
               fx_rate_id=None, total_krw=None)
if defect == "no-invoice":
    open(os.path.join(out, "invoice.json"), "w").write("\n")
else:
    dump("invoice.json", inv)
rec = {"id": 1, "tenant_id": tenant, "window_from": "2026-12-12T10:00:00+00:00", "window_to": "2026-12-12T10:05:00+00:00",
       "checked_at": "2026-12-12T10:05:21+00:00", "outcome": "RECONCILED", "reason": None,
       "billed_requests": 4, "billed_input_tokens": sum(prompt), "billed_output_tokens": sum(completion),
       "metered_requests": 4, "metered_input_tokens": sum(prompt), "metered_output_tokens": sum(completion)}
if defect == "reconciliation-mismatch":
    rec["outcome"] = "MISMATCH"
dump("reconciliations.json", [rec])
dump("prices.json", [{"version": 1, "model": model, "input_usd_per_mtok": pin, "output_usd_per_mtok": pout}])
dump("fx.json", {"id": 1, "base": "USD", "quote": "KRW", "rate_date": "2026-12-11", "version": 1,
                 "krw_per_usd": D("1400.000000"), "source": "kind rehearsal", "source_date": "2026-12-11",
                 "recorded_at": "2026-12-12T10:00:00+00:00"})
job = {"succeeded": 1, "failed": 0}
if defect == "job-failed":
    job = {"succeeded": 0, "failed": 1}
dump("job.json", job)
# A run whose raw client output did not survive (the repository's out/ ignore rule drops it from a committed archive)
# keeps the client-requests.jsonl its first scoring wrote, which a re-score must neither crash on nor overwrite.
if defect == "no-client-raw":
    import shutil
    shutil.rmtree(os.path.join(out, "client-raw", "out"))
    open(os.path.join(out, "client-requests.jsonl"), "w").write("kept\n")
PY

# scored DEFECT WANT_RC WANT_TEXT: builds the run with DEFECT and checks the scorer's exit and its stated reason.
scored() {
  local defect=$1 want_rc=$2 want=$3 dir=$TMP/run-$1 rc=0
  python3 "$TMP/mk.py" "$dir" "$defect" || { bad "$defect: the fixture could not be built"; return; }
  python3 "$REPO/hack/billing-e2e-kind/score.py" "$dir" >"$dir.out" 2>&1 || rc=$?
  if [ "$rc" != "$want_rc" ]; then bad "$defect: the scorer exited $rc, not $want_rc: $(head -5 "$dir.out" | tr '\n' ';')"
  elif ! grep -qF -- "$want" "$dir.out"; then bad "$defect: the scorer did not say '$want': $(head -5 "$dir.out" | tr '\n' ';')"
  else ok "$defect: exit $rc, '$want'"; fi
}
scored none 0 "verdict: PASS"
if grep -q '^## What was shown' "$TMP/run-none/README.md" && grep -q 'RECONCILED and final' "$TMP/run-none/README.md" \
  && grep -q '"before_window": 1' "$TMP/run-none/verdict.json"; then
  ok "a passing run's README states what was shown, and the smoke row is counted outside the window"
else
  bad "the passing run's README or verdict is not what a PASS should write"
fi
scored client-no-usage 1 "3 of 4 client requests were answered"
scored gateway-stranger 1 "the gateway ledger's window does not hold exactly one row per client request"
scored control-api-missing 1 "the control API's ledger window differs from the gateway's"
scored line-dropped 1 "the invoice lines do not equal the client's requests one for one"
scored line-tokens 1 "the invoice lines do not equal the client's requests one for one"
scored line-partial 1 "not every invoice line is an engine-final count (engine_final 3, engine_partial 1)"
scored header-requests 1 "the invoice header's counts differ from the client's"
scored status-mismatch 1 "the invoice is MISMATCH, final=False"
scored exact-usd 1 "the invoice's exact amount is not the client's tokens at the seeded price"
scored total-usd 1 "the invoice's USD total is not the exact amount rounded half-even to the cent"
scored total-krw 1 "the invoice's KRW total is not the USD total at the seeded rate"
scored reconciliation-mismatch 1 "billing's last reconciliation attempt is not RECONCILED"
scored job-failed 1 "the rating Job did not succeed once"
scored no-invoice 1 "invoice.json is empty"
scored not-caught-up 1 "which the run does not accept as provisional"
scored not-caught-up-accepted 0 "verdict: PASS-PROVISIONAL"
scored no-client-raw 1 "client-raw/out is missing"
scored no-good-request 1 "0 of 4 client requests were answered"
if [ "$(cat "$TMP/run-no-client-raw/client-requests.jsonl" 2>/dev/null)" = kept ]; then
  ok "no-client-raw: the scorer left the archived client-requests.jsonl as it was"
else
  bad "no-client-raw: the scorer overwrote the archived client-requests.jsonl"
fi

# --- the cell scorer, on cells built in test_score_cells.py, each defect turning a PASS into the verdict it deserves.
if python3 -I -B "$REPO/hack/billing-e2e-kind/test_score_cells.py" >"$TMP/cells.out" 2>&1; then
  ok "score_cells.py: $(grep -o 'Ran [0-9]* tests' "$TMP/cells.out")"
else
  bad "score_cells.py: $(tail -20 "$TMP/cells.out" | tr '\n' ';')"
fi

if [ "$fail" != 0 ]; then echo "check-billing-e2e-kind: FAILED"; exit 1; fi
echo "check-billing-e2e-kind: every refusal held and every scorer defect failed"
