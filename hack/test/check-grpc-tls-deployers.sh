#!/usr/bin/env bash
# Checks the certificate and the token issuer the rehearsals give the control API's gRPC port, without a cluster.
#   1. Every script that applies the control API's manifest makes the Secret its Pod mounts, and every script that
#      applies billing's makes the ConfigMap that Pod mounts; without them the Pod waits for its volume until a timeout.
#      Every script that applies billing's also reads the cluster's token issuer and binds billing's ServiceAccount, because
#      without either the control API refuses billing's token and the nightly rating fails at its first call.
#   2. hack/lib/grpc-tls.sh issues a certificate its CA vouches for, for the name asked and for no other, with a key in
#      the PKCS#8 form the control API reads, and issues another from the same CA when called again.
set -uo pipefail
REPO=$(cd "$(dirname "$0")/../.." && pwd)
TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT
fail=0
ok() { echo "ok: $*"; }
bad() { echo "FAIL: $*"; fail=1; }

# lacking DIR MANIFEST COMMAND: the shell scripts under DIR that use MANIFEST and never run COMMAND.
# Comments are dropped first, so a script that only talks about the command does not count as running it.
lacking() {
  local f body
  while IFS= read -r f; do
    body=$(grep -vE '^[[:space:]]*#' "$f")
    grep -qF -- "$2" <<<"$body" || continue
    echo "$f" >>"$TMP/users"
    grep -qF -- "$3" <<<"$body" || echo "$f"
  done < <(find "$1" -name '*.sh' -not -path '*/test/*' | sort)
}
check() {
  : >"$TMP/users"
  local missing
  missing=$(lacking "$REPO/hack" "$1" "$2")
  # A renamed manifest would leave nothing to check, which must not read as every script passing.
  [ -s "$TMP/users" ] || { bad "no script applies $1"; return; }
  if [ -z "$missing" ]; then ok "all $(wc -l <"$TMP/users") scripts that apply $1 run: $2"
  else bad "apply $1 without '$2': $(tr '\n' ' ' <<<"${missing//$REPO\//}")"; fi
}
check services/control-api/deploy/kind.yaml 'create secret tls control-api-grpc-tls'
check services/control-api/deploy/billing-kind.yaml 'create configmap control-api-ca'
# shellcheck disable=SC2016 # the scripts' own text is matched, unexpanded
check services/control-api/deploy/billing-kind.yaml 'kube_token_issuer "$WORK"'
# shellcheck disable=SC2016
check services/control-api/deploy/billing-kind.yaml 'subject: "system:serviceaccount:$BNS:billing", role: USAGE_READER'
check services/control-api/deploy/billing-kind.yaml '--from-file=jwks.json='
mkdir "$TMP/hack"
printf '%s\n' '# create configmap control-api-ca' 'k apply -f services/control-api/deploy/billing-kind.yaml' >"$TMP/hack/x.sh"
[ -n "$(lacking "$TMP/hack" services/control-api/deploy/billing-kind.yaml 'create configmap control-api-ca')" ] &&
  ok "a script that only mentions the ConfigMap in a comment is reported" ||
  bad "a script that only mentions the ConfigMap in a comment passed"

# shellcheck source=hack/lib/grpc-tls.sh
. "$REPO/hack/lib/grpc-tls.sh" || exit 2
D=$TMP/pki
mkdir "$D"
{ grpc_tls_ca "$D" && grpc_tls_cert "$D" api.test; } 2>"$TMP/err" || bad "issue a certificate: $(tail -1 "$TMP/err")"
verifies() { openssl verify -CAfile "$D/ca.crt" -purpose sslserver -verify_hostname "$1" "$D/tls.crt" >/dev/null 2>&1; }
verifies api.test && ok "the certificate verifies for its name" || bad "the certificate does not verify for its name"
verifies other.test && bad "the certificate verifies for another name" || ok "the certificate is refused for another name"
head -1 "$D/tls.key" | grep -qx -- '-----BEGIN PRIVATE KEY-----' && ok "the key is PKCS#8" || bad "the key is not PKCS#8"
first=$(openssl x509 -noout -serial -in "$D/tls.crt")
grpc_tls_cert "$D" api.test 2>"$TMP/err" || bad "issue a second certificate: $(tail -1 "$TMP/err")"
[ "$(openssl x509 -noout -serial -in "$D/tls.crt")" != "$first" ] && verifies api.test &&
  ok "a second call rotates the certificate under the same CA" || bad "a second call did not rotate the certificate"
exit "$fail"
