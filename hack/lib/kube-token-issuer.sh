# shellcheck shell=bash
# Reads what the control API needs to accept a cluster's own ServiceAccount tokens (control-api.tokens.issuers).
#
# Every Kubernetes apiserver signs the tokens of its ServiceAccounts and is therefore the token issuer a rehearsal has
# without running one: `kubectl create token NAME --audience=control-api` makes a caller's token.
# A kind cluster's issuer URL resolves only inside the cluster and its key set asks for a credential, so the keys are
# handed over as a file; an EKS cluster's are public under its OIDC issuer, and jwk-set-uri names them there.
#
# Like the other files here it never calls `set`, never `cd`s and installs no traps: those belong to the caller.

# kube_token_issuer DIR KUBECTL...: writes the cluster's public keys to DIR/jwks.json and prints its issuer URL.
# KUBECTL... is the command that reaches the cluster, such as `kubectl --context kind-x`.
kube_token_issuer() {
  local dir=$1
  shift
  "$@" get --raw /openid/v1/jwks > "$dir/jwks.json" || return 1
  jq -e '.keys | length > 0' "$dir/jwks.json" >/dev/null || return 1
  "$@" get --raw /.well-known/openid-configuration | jq -er .issuer
}
