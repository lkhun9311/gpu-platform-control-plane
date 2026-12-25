#!/usr/bin/env bash
# Prints what gives one tenant's model reader its right in the object store, from config/model-store/.
#   hack/tenant/model-reader.sh policy <tenant> <bucket>                      # the store's policy, the same on kind and on EKS
#   hack/tenant/model-reader.sh trust <namespace> <oidc-provider-arn>         # the IAM role's trust policy, EKS only
# It writes nothing and calls nothing; docs/22_MODEL_ARTIFACT_ACCESS.md says what to do with it.
set -euo pipefail
REPO="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
[ $# -eq 3 ] || { echo "usage: $0 policy <tenant> <bucket> | trust <namespace> <oidc-provider-arn>" >&2; exit 2; }
label='^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$'
# A star or a slash in a name would widen the policy it is written into.
[[ "$2" =~ $label ]] || { echo "refuse: '$2' is not a DNS-1123 label" >&2; exit 2; }
case "$1" in
  policy)
    [[ "$3" =~ ^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$ ]] || { echo "refuse: '$3' is not a bucket name" >&2; exit 2; }
    sed -e "s/__TENANT__/$2/g" -e "s/__BUCKET__/$3/g" "$REPO/config/model-store/reader-policy.json.tmpl"
    ;;
  trust)
    [[ "$3" =~ ^arn:aws[a-z-]*:iam::[0-9]{12}:oidc-provider/[A-Za-z0-9./-]+$ ]] || { echo "refuse: '$3' is not the ARN of an OIDC provider" >&2; exit 2; }
    sed -e "s/__NAMESPACE__/$2/g" -e "s|__OIDC_PROVIDER_ARN__|$3|g" -e "s|__OIDC_PROVIDER__|${3#*:oidc-provider/}|g" "$REPO/config/model-store/eks/trust-policy.json.tmpl"
    ;;
  *) echo "usage: $0 policy|trust ..." >&2; exit 2 ;;
esac
