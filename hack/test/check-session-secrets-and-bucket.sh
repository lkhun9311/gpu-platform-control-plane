#!/usr/bin/env bash
# Checks how the session runners hand secrets to other programs and which bucket they accept, with every tool a stub.
#
#   bash hack/test/check-session-secrets-and-bucket.sh
#
# A value given to a program as an argument is in the process list for as long as the program runs.
# The stubs here record their arguments and their stdin apart, so each check reads where a value went.
set -uo pipefail
cd "$(dirname "$0")/../.." || exit 1
fails=0
ok() { echo "ok: $*"; }
bad() { echo "FAIL: $*"; fails=$((fails + 1)); }
W=$(mktemp -d) && [[ -n "$W" ]] || { echo "FAIL: no scratch directory"; exit 1; }
trap 'rm -rf "$W"' EXIT
mkdir -p "$W/bin"
REAL_PY=$(command -v python3)
SECRET=FAKE-SECRET-not-a-real-key

# python3 is wrapped, so its own argument list is on record for every call a runner makes.
cat >"$W/bin/python3" <<STUB
#!/usr/bin/env bash
tr '\0' ' ' </proc/\$\$/cmdline >>"$W/argv.log"; echo >>"$W/argv.log"
exec "$REAL_PY" "\$@"
STUB
cat >"$W/bin/aws" <<'STUB'
#!/usr/bin/env bash
case "$*" in
  *"configure export-credentials"*) printf '%s\n' "$STUB_CREDENTIAL" ;;
  *) exit 1 ;;
esac
STUB
chmod +x "$W/bin/"*
cred() { printf '{"Version":1,"AccessKeyId":"ASIAFAKEFAKEFAKEFAKE","SecretAccessKey":"%s","SessionToken":"FAKE-TOKEN","Expiration":"%s"}' "$SECRET" "$1"; }
soon=$(date -u -d '+10 hours' +%Y-%m-%dT%H:%M:%SZ)

# The shared reader: what it prints, what it refuses, and that the JSON never reaches an argument list.
helper() { : >"$W/argv.log"; PATH="$W/bin:$PATH" bash -c '. hack/lib/spot-run.sh; spot_credential_minutes_left; echo "rc=$?"' <<<"$1" 2>&1; }
out=$(helper "$(cred "$soon")")
if [[ "$out" =~ ^(599|600)$'\n'rc=0$ ]] && [[ -s "$W/argv.log" ]] && ! grep -q "$SECRET" "$W/argv.log"; then
  ok "the reader prints the minutes left and python3 is given no part of the credential as an argument"
else
  bad "the reader on a live credential: $out, argv: $(cat "$W/argv.log")"
fi
for c in 'not json at all|the exported credential is not JSON' '[1,2]|the exported credential is not JSON' \
  '{"AccessKeyId":"A"}|the exported credential carries no expiry' '{"Expiration":"tomorrow"}|an expiry that is not a zoned time'; do
  out=$(helper "${c%%|*}")
  [[ "$out" == *"${c##*|}"*"rc=1" ]] && ok "the reader refuses: ${c##*|}" || bad "the reader on '${c%%|*}': $out"
done

# Each runner's own check, cut out of the runner and run: the same credential, and the argument lists it produced.
for f in hack/gpu-kit-session.sh hack/gpu-fault-session.sh hack/version-readiness-session.sh hack/slurm-ec2-session.sh \
  oss/vllm/58420-srpf/vllm-58420-session.sh oss/vllm/67811-prefill-budget/vllm-67811-session.sh \
  oss/vllm/68414-gdn/vllm-gdn-68414-session.sh oss/vllm/68548-tpot/vllm-tpot-session.sh; do
  fn=cred_check; [[ "$f" == hack/slurm-ec2-session.sh ]] && fn=cred_left
  body="$(awk "/^$fn\\(\\) \\{/,/^}/" "$f")"
  : >"$W/argv.log"
  out=$(PATH="$W/bin:$PATH" STUB_CREDENTIAL="$(cred "$soon")" BODY="$body" FN="$fn" bash -c '
    . hack/lib/spot-run.sh
    say() { echo "== $*"; }; fail() { echo "REFUSED: $*"; exit 1; }
    CRED_MIN_MINUTES=60
    eval "$BODY"
    "$FN" "check"' 2>&1)
  if [[ -n "$body" && "$out" =~ (599|600) && "$out" != *REFUSED* ]] && [[ -s "$W/argv.log" ]] && ! grep -q "$SECRET" "$W/argv.log"; then
    ok "$f reads the expiry and gives python3 no part of the credential as an argument"
  else
    bad "$f: $out, secret in $(grep -c "$SECRET" "$W/argv.log") argument list(s)"
  fi
  out=$(PATH="$W/bin:$PATH" STUB_CREDENTIAL="$(cred "$(date -u -d '+5 minutes' +%Y-%m-%dT%H:%M:%SZ)")" BODY="$body" FN="$fn" bash -c '
    . hack/lib/spot-run.sh
    say() { echo "== $*"; }; fail() { echo "REFUSED: $*"; exit 1; }
    CRED_MIN_MINUTES=60
    eval "$BODY"
    left=$("$FN" "check") || { echo "$left"; exit 1; }
    [ "${left//[0-9]/}" != "" ] || [ "$left" -ge "$CRED_MIN_MINUTES" ] || echo "REFUSED: $left minutes"
    echo "$left"' 2>&1)
  [[ "$out" == *REFUSED* ]] && ok "$f still refuses a credential with five minutes left" || bad "$f accepted a credential with five minutes left: $out"
done
# No runner may read a credential from an argument again, whichever helper it uses.
hits=$(git ls-files 'hack/*.sh' 'hack/**/*.sh' 'oss/**/*.sh' | grep -v '^hack/test/' | xargs grep -nE 'export-credentials' /dev/null | cut -d: -f1 | sort -u |
  xargs grep -nE 'sys\.argv.*(Expiration|SecretAccessKey|SessionToken)' /dev/null || true)
[[ -z "$hits" ]] && ok "no runner that exports a credential parses JSON from an argument" || bad "a credential parsed from an argument: $hits"

# The runbook's gateway keys: kubectl and curl record arguments and stdin apart.
for t in kubectl curl; do
  cat >"$W/bin/$t" <<STUB
#!/usr/bin/env bash
printf '%s\n' "$t \$*" >>"$W/tool-argv.log"
case "$t \$*" in
  *"get secret gateway-api-keys"*) exit 1 ;;
  *" create -f -"*|*"--patch-file /dev/stdin"*|*"-H @-"*) cat >>"$W/tool-stdin.log" ;;
  *"config get-contexts"*) echo stub-ctx ;;
esac
exit 0
STUB
done
chmod +x "$W/bin/"*
: >"$W/tool-argv.log"; : >"$W/tool-stdin.log"
mkdir -p "$W/ex"
PATH="$W/bin:$PATH" CONTEXT=stub-ctx EXDIR="$W/ex" WAIT_SERVE_SYNC=1 timeout 60 hack/eks-gitops-runbook.sh seed-key >"$W/seed.out" 2>&1
PATH="$W/bin:$PATH" CONTEXT=stub-ctx EXDIR="$W/ex" WAIT_SERVE_SYNC=1 timeout 60 hack/eks-gitops-runbook.sh serve-sync >"$W/sync.out" 2>&1
seeded=$(grep -oE 'runbook-[0-9a-f]{24}' "$W/tool-stdin.log" | head -1)
served=$(grep -oE 'serve-[0-9a-f]{24}' "$W/tool-stdin.log" | head -1)
if [[ -n "$seeded" && -n "$served" ]] && grep -q ' create -f -' "$W/tool-argv.log" && grep -q 'patch secret gateway-api-keys --type merge --patch-file /dev/stdin' "$W/tool-argv.log" &&
  ! grep -qE 'runbook-[0-9a-f]{24}|serve-[0-9a-f]{24}' "$W/tool-argv.log"; then
  ok "seed-key and serve-sync give kubectl each new key on stdin and in no argument"
else
  bad "the keys kubectl was given: stdin [$seeded] [$served], arguments: $(grep -E 'create|patch secret' "$W/tool-argv.log")"
fi
echo serve-0123456789abcdef01234567 >"$W/ex/serve-key.txt"
: >"$W/tool-argv.log"; : >"$W/tool-stdin.log"
# The request itself, cut out of the runbook: the path to it needs a port-forward to a live Pod, which no stub gives.
body="$(awk '/^send_request\(\) \{/,/^}/' hack/eks-gitops-runbook.sh)"
PATH="$W/bin:$PATH" EXDIR="$W/ex" BODY="$body" bash -c '
  serve_key() { cat "$EXDIR/serve-key.txt"; }
  SERVE_MODEL=m GW_API_PORT=1 SERVE_EXPECTED_PRIORITY=p SERVE_HOLDCAP_REASONS=r
  eval "$BODY"
  send_request first' >"$W/request.out" 2>&1
if grep -q '^curl .* -H @- ' "$W/tool-argv.log" && grep -q '^Authorization: Bearer serve-0123456789abcdef01234567$' "$W/tool-stdin.log" && ! grep -q 'serve-0123456789abcdef01234567' "$W/tool-argv.log"; then
  ok "serve-request gives curl the key as a header on stdin and in no argument"
else
  bad "serve-request: arguments $(grep '^curl' "$W/tool-argv.log" | head -2), stdin $(head -c 200 "$W/tool-stdin.log")"
fi
left=$(grep -nE -- '--from-literal|-p "\{\\"stringData|Authorization: Bearer \$' hack/eks-gitops-runbook.sh | grep -vE '^[0-9]+:\s*#|printf ' || true)
[[ -z "$left" ]] && ok "the runbook puts no key in a kubectl or curl argument" || bad "a key in an argument: $left"

# The results bucket: S3 here refuses any call whose expected owner is not the bucket's owner, as the real one does.
cat >"$W/bin/aws" <<'STUB'
#!/usr/bin/env bash
echo "aws $*" >>"$CALLS"
expected=""; prev=""
for a in "$@"; do [[ "$prev" == --expected-bucket-owner ]] && expected="$a"; prev="$a"; done
case "$1 $2" in
  "sts get-caller-identity") [[ -n "${STUB_STS_FAILS:-}" ]] && exit 255; echo "${STUB_CALLER-111122223333}" ;;
  "s3api head-bucket")
    [[ -n "${STUB_BUCKET_OWNER:-}" ]] || exit 254
    [[ -z "$expected" || "$expected" == "$STUB_BUCKET_OWNER" ]] || { echo "An error occurred (403) when calling the HeadBucket operation: Forbidden" >&2; exit 254; } ;;
  "s3api create-bucket") [[ -z "${STUB_BUCKET_OWNER:-}" ]] || { echo "An error occurred (BucketAlreadyExists)" >&2; exit 254; } ;;
  "s3api put-public-access-block" | "s3api put-bucket-lifecycle-configuration") [[ -n "$expected" ]] || exit 254 ;;
esac
STUB
chmod +x "$W/bin/aws"
export CALLS="$W/calls"
bucket() { : >"$CALLS"; PATH="$W/bin:$PATH" bash -c '. hack/lib/spot-run.sh; spot_ensure_bucket stack-bucket ap-northeast-2 30 '"${1:-}"' 2>&1; echo "rc=$?"'; }
out=$(STUB_BUCKET_OWNER=444455556666 bucket)
if [[ "$out" == *"rc=1" ]] && grep -q 'head-bucket --bucket stack-bucket --expected-bucket-owner 111122223333' "$CALLS" && ! grep -q 'put-' "$CALLS"; then
  ok "a bucket of that name in another account is refused, and nothing on it is changed"
else
  bad "another account's bucket: $out, calls: $(cat "$CALLS")"
fi
out=$(STUB_BUCKET_OWNER=111122223333 bucket)
[[ "$out" == "rc=0" && "$(grep -c s3api "$CALLS")" == 1 ]] && ok "the account's own bucket is accepted with one read" || bad "the own bucket: $out, calls: $(cat "$CALLS")"
out=$(bucket)
if [[ "$out" == *"rc=0" && "$(grep -c -- '--expected-bucket-owner 111122223333' "$CALLS")" == 3 ]] && grep -q create-bucket "$CALLS"; then
  ok "an absent bucket is created, and every call that can name the owner does"
else
  bad "the absent bucket: $out, calls: $(cat "$CALLS")"
fi
out=$(STUB_BUCKET_OWNER=444455556666 bucket 444455556666)
[[ "$out" == "rc=0" ]] && ! grep -q sts "$CALLS" && ok "an owner the caller names is used without asking for the account" || bad "a named owner: $out, calls: $(cat "$CALLS")"
out=$(bucket 444455556666)
if [[ "$out" == *"rc=1" && "$out" == *"refusing to create the bucket"* ]] && ! grep -q 'create-bucket\|put-' "$CALLS"; then
  ok "an absent bucket is not created with credentials of another account than the owner named"
else
  bad "a named owner and other credentials: $out, calls: $(cat "$CALLS")"
fi
out=$(bucket 111122223333)
[[ "$out" == *"rc=0" && "$(grep -c 'sts get-caller-identity' "$CALLS")" == 1 ]] && grep -q create-bucket "$CALLS" && ok "an absent bucket is created for a named owner once the credentials are shown to be that account's" || bad "a named owner and its own credentials: $out, calls: $(cat "$CALLS")"
for c in "STUB_STS_FAILS=1" "STUB_CALLER=None" "STUB_CALLER="; do
  out=$(env "$c" STUB_BUCKET_OWNER=444455556666 bash -c "$(declare -f bucket); W='$W'; bucket")
  [[ "$out" == *"rc=1" ]] && ! grep -q s3api "$CALLS" && ok "with $c no bucket is read or created" || bad "with $c: $out, calls: $(cat "$CALLS")"
done

[[ $fails == 0 ]] || { echo "$fails check(s) failed"; exit 1; }
echo "all checks passed"
