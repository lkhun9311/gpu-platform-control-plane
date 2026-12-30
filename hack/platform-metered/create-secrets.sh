#!/usr/bin/env bash
# Makes what config/platform-metered refers to and Git must not hold: the Secrets and the one ConfigMap of secrets.tsv.
#
#   REPLICAS=3 bash hack/platform-metered/create-secrets.sh CONTEXT DIR
#
# CONTEXT is the kube context, named on purpose, because the current one may be another cluster.
# DIR is a private directory that this script creates and that must not exist yet.
# Every value is made there as a file and handed to kubectl by its path, so no value is on a command line or printed.
# REPLICAS is how many gateway replicas the control API reads, which is the StatefulSet's replica count.
#
# It only creates.
# An object that already exists stops it before anything is made, so a second run never replaces a password that a
# database was initialised with.
# The three namespaces are created when they are absent, because a Secret needs its namespace before Argo CD syncs.
#
# What it makes is for a cluster that lives for one run:
#   - the control API's gRPC certificate is valid for one day and its CA for two (hack/lib/grpc-tls.sh);
#   - the administrator is one account in the control API's own list, with a random password;
#   - the cluster's own ServiceAccount issuer is trusted for billing's token, as hack/lib/kube-token-issuer.sh reads it.
# A lasting cluster gets its certificate from cert-manager and its accounts from a sign-in service, as
# services/control-api/README.md describes, and this script is not the way to make those.
#
# Exit 0 when every object was created, 2 when it refused before creating anything, 1 when a create failed.
set -uo pipefail
HERE=$(cd "$(dirname "$0")" && pwd) || exit 2
# shellcheck source=hack/lib/grpc-tls.sh
. "$HERE/../lib/grpc-tls.sh" || exit 2
# shellcheck source=hack/lib/kube-token-issuer.sh
. "$HERE/../lib/kube-token-issuer.sh" || exit 2

refuse() { echo "create-secrets: $*" >&2; exit 2; }
KCTX=${1:-}
DIR=${2:-}
REPLICAS=${REPLICAS:-}
PULL_INTERVAL=${USAGE_PULL_INTERVAL:-2s}
GNS=gpu-platform-control-plane-system
CNS=control-api
BNS=billing
[ -n "$KCTX" ] && [ -n "$DIR" ] && [ $# = 2 ] || refuse "usage: REPLICAS=<n> create-secrets.sh CONTEXT DIR"
[[ $REPLICAS =~ ^[1-9][0-9]?$ ]] || refuse "REPLICAS must be the gateway's replica count, a number from 1 to 99, got '$REPLICAS'"
[[ $PULL_INTERVAL =~ ^[1-9][0-9]*(ms|s|m)$ ]] || refuse "USAGE_PULL_INTERVAL must be a duration such as 2s, got '$PULL_INTERVAL'"
for tool in kubectl jq openssl base64; do
  command -v "$tool" >/dev/null || refuse "missing $tool"
done
[ ! -e "$DIR" ] || refuse "$DIR exists; the directory must be new, so that no earlier value is reused"
k() { kubectl --context "$KCTX" --request-timeout=30s "$@"; }

# Read with the same fields render.py reads, so the two cannot disagree about what a line means.
LIST=$HERE/secrets.tsv
mapfile -t WANT < <(grep -v '^#' "$LIST" | awk -F'\t' 'NF == 4 { print $1 "\t" $2 "\t" $3 }')
[ "${#WANT[@]}" -gt 0 ] || refuse "cannot read $LIST, the list of what to make"

# Nothing is made while any of it exists, and a lookup that fails for another reason is not read as absent.
for line in "${WANT[@]}"; do
  IFS=$'\t' read -r ns kind name <<<"$line"
  found=$(k -n "$ns" get "$kind" "$name" --ignore-not-found -o name 2>&1) || refuse "cannot ask the cluster for $kind $ns/$name: ${found:0:200}"
  [ -z "$found" ] || refuse "$kind $ns/$name already exists; this script never replaces a value"
done

# mkdir without -p fails when another run made the directory since it was looked for, so two runs never share one.
(umask 077 && mkdir -p "$(dirname "$DIR")" && mkdir "$DIR") || refuse "cannot create $DIR as a new directory"
random() { head -c 24 /dev/urandom | base64 | tr -d '/+=\n'; }
# secret_file NAME: a new random value in DIR/NAME, with no newline, because a Secret keeps the bytes it is given.
secret_file() { (umask 077 && random >"$DIR/$1") && [ -s "$DIR/$1" ]; }
for f in usage-token control-api-db-password billing-db-password admin-password; do
  secret_file "$f" || { echo "create-secrets: cannot write $DIR/$f" >&2; exit 1; }
done
{ grpc_tls_ca "$DIR" && grpc_tls_cert "$DIR" "control-api.$CNS.svc"; } >/dev/null 2>"$DIR/openssl.log" ||
  { echo "create-secrets: the gRPC certificate was not made: $(tail -3 "$DIR/openssl.log" | tr '\n' ' ')" >&2; exit 1; }
ISSUER=$(kube_token_issuer "$DIR" kubectl --context "$KCTX" --request-timeout=30s) && [ -n "$ISSUER" ] ||
  { echo "create-secrets: cannot read the cluster's token issuer and its keys" >&2; exit 1; }
# The account list and the issuer binding, written by jq so that no value needs quoting by hand.
(umask 077 && jq -n --rawfile pw "$DIR/admin-password" --arg issuer "$ISSUER" --arg bns "$BNS" --arg gns "$GNS" \
  --argjson replicas "$REPLICAS" --arg pull "$PULL_INTERVAL" '{"control-api": {
    users: [{name: "root", password: ("{noop}" + $pw), role: "ADMIN"}],
    tokens: {issuers: [{issuer: $issuer, kind: "WORKLOAD", audience: "control-api", "jwk-set-file": "/etc/control-api/jwks.json",
      callers: [{subject: ("system:serviceaccount:" + $bns + ":billing"), role: "USAGE_READER"}]}]},
    usage: {"pull-interval": $pull, "replicated-sources": [{name: "gateway", replicas: $replicas,
      url: ("http://{replica}.gateway-replicas." + $gns + ".svc:8081"), "token-file": "/etc/usage-token/token"}]}}}' \
  >"$DIR/application.yaml") || { echo "create-secrets: cannot write the control API's configuration" >&2; exit 1; }

made=0
# make WHAT ARGS...: one kubectl create, whose output is kept out of the terminal because it may echo a name only.
make() {
  local what=$1 err
  shift
  err=$(k "$@" 2>&1 >/dev/null) || { echo "create-secrets: could not create $what: ${err:0:300}" >&2; exit 1; }
  made=$((made + 1))
}
for ns in "$GNS" "$CNS" "$BNS"; do
  found=$(k get namespace "$ns" --ignore-not-found -o name 2>&1) || { echo "create-secrets: cannot ask for namespace $ns: ${found:0:200}" >&2; exit 1; }
  [ -n "$found" ] || k create namespace "$ns" >/dev/null || { echo "create-secrets: cannot create namespace $ns" >&2; exit 1; }
done
# The key Secret starts empty: the control API writes every key into it, and a Role cannot grant create by name.
make "Secret $GNS/gateway-api-keys" -n "$GNS" create secret generic gateway-api-keys
make "Secret $GNS/gateway-usage-token" -n "$GNS" create secret generic gateway-usage-token --from-file=token="$DIR/usage-token"
make "Secret $CNS/control-api-db" -n "$CNS" create secret generic control-api-db --from-file=password="$DIR/control-api-db-password"
# The same token as the gateway's, because the control API presents it to every replica.
make "Secret $CNS/usage-token" -n "$CNS" create secret generic usage-token --from-file=token="$DIR/usage-token"
make "Secret $CNS/control-api-config" -n "$CNS" create secret generic control-api-config \
  --from-file=application.yaml="$DIR/application.yaml" --from-file=jwks.json="$DIR/jwks.json"
make "Secret $CNS/control-api-grpc-tls" -n "$CNS" create secret tls control-api-grpc-tls --cert="$DIR/tls.crt" --key="$DIR/tls.key"
make "Secret $BNS/billing-db" -n "$BNS" create secret generic billing-db --from-file=password="$DIR/billing-db-password"
# A ConfigMap, because a CA certificate is public; its key stays in DIR and never enters the cluster.
make "ConfigMap $BNS/control-api-ca" -n "$BNS" create configmap control-api-ca --from-file=ca.crt="$DIR/ca.crt"
[ "$made" = "${#WANT[@]}" ] || { echo "create-secrets: made $made objects and secrets.tsv lists ${#WANT[@]}" >&2; exit 1; }
echo "create-secrets: made the $made objects secrets.tsv lists on $KCTX"
