#!/usr/bin/env bash
#
# Copy the public images a GPU node pulls into ECR, so the bytes come off the free S3 gateway endpoint
# instead of the NAT gateway at $0.059/GB.
#
#   REGISTRY=<account>.dkr.ecr.ap-northeast-2.amazonaws.com hack/mirror-public-images.sh [NAME...]
#
# A NAME such as vllm-openai or pytorch copies the images whose path ends in it, and no NAME copies them all.
# DRY_RUN=1 prints what would be copied and its size, and asks nothing of AWS.
#
# The repositories come from infra/aws/bootstrap and have to exist first.
# The nodes need no setting afterwards: their user data makes them ask the mirror first (infra/aws/cluster/node-mirror.sh).
# It runs from a laptop, where the upload costs nothing at AWS.
#
# The images and their digests are read from where they are pinned (hack/lib/node-mirror.sh), never typed here.
set -euo pipefail

REGISTRY="${REGISTRY:-}"
CRANE="${CRANE:-}"
DRY_RUN="${DRY_RUN:-0}"

say()  { printf '== %s\n' "$*"; }
fail() { printf 'FAIL: %s\n' "$*" >&2; exit 1; }

[ -n "$REGISTRY" ] || [ "$DRY_RUN" = 1 ] || fail "REGISTRY is unset. Set it to the account's ECR host, e.g. REGISTRY=<account>.dkr.ecr.ap-northeast-2.amazonaws.com"

cd "$(dirname "$0")/.."
# shellcheck source=hack/lib/node-mirror.sh
. hack/lib/node-mirror.sh

# crane rather than docker, because docker pull/tag/push does not guarantee the manifest survives byte for
# byte, and a mirror whose digest differs from upstream cannot answer for the digest the manifests carry.
if [ -z "$CRANE" ]; then
  CRANE="$(pwd)/bin/crane"
  if [ ! -x "$CRANE" ]; then
    say "installing crane into bin/"
    GOBIN="$(pwd)/bin" go install github.com/google/go-containerregistry/cmd/crane@v0.20.6 \
      || fail "could not install crane; set CRANE=<path> to use one already on the machine"
  fi
fi

pins="$(mirror_pins "${MIRROR_PIN_FILES[@]}")"
# A list entry nothing pins would leave its repository empty with no word of it.
while read -r upstream; do
  grep -q "^$upstream sha256:" <<<"$pins" ||
    fail "no pinned reference to $upstream in ${MIRROR_PIN_FILES[*]}, so this mirror has nothing to copy. Remove it from infra/aws/bootstrap/variables.tf or pin it."
done < <(mirror_upstreams)
if [ "$#" -gt 0 ]; then
  for name in "$@"; do
    grep -qE "/$name sha256:" <<<"$pins" || fail "no mirrored image is named $name; they are: $(mirror_upstreams | tr '\n' ' ')"
  done
  pins="$(grep -E "/($(IFS='|'; echo "$*")) sha256:" <<<"$pins")"
fi

if [ "$DRY_RUN" != 1 ]; then
  aws ecr get-login-password --region "${AWS_REGION:-ap-northeast-2}" \
    | "$CRANE" auth login "$REGISTRY" --username AWS --password-stdin >/dev/null \
    || fail "could not authenticate to $REGISTRY"
fi

mirrored=0
total=0
while read -r upstream pin; do
  ref="$upstream@$pin"
  # The amd64 image alone, because every node is amd64 and the other platform doubles the upload and the storage.
  # A node asks for the index first, which the mirror then does not have, and the public registry answers that one in
  # kilobytes; the image and its layers come from the mirror.
  want="$("$CRANE" digest --platform linux/amd64 "$ref")" || fail "could not read $ref"
  bytes="$("$CRANE" manifest --platform linux/amd64 "$ref" | python3 -c 'import json, sys; print(sum(x["size"] for x in json.load(sys.stdin)["layers"]))')" ||
    fail "could not read the layers of $ref"
  total=$((total + bytes))
  dest="$REGISTRY/mirror/$upstream:$(mirror_tag "$pin")"
  say "$ref"
  say "  amd64 image $want, $(awk -v b="$bytes" 'BEGIN { printf "%.2f", b / 1e9 }') GB"
  if [ "$DRY_RUN" = 1 ]; then
    say "  DRY_RUN: not copying"
    continue
  fi

  if [ "$("$CRANE" digest "$dest" 2>/dev/null || true)" = "$want" ]; then
    say "  already mirrored"
  else
    "$CRANE" copy --platform linux/amd64 "$ref" "$dest" || fail "copy failed for $ref"
  fi

  # The whole point, checked rather than assumed: the mirrored manifest must be the same bytes as upstream,
  # or a node asking for its digest is not answered.
  got="$("$CRANE" digest "$dest" 2>/dev/null || true)"
  [ "$got" = "$want" ] || fail "$dest is ${got:-nothing} and not $want, so the copy did not preserve the manifest"
  say "  verified"
  mirrored=$((mirrored + 1))
done <<<"$pins"

say "$mirrored image(s) mirrored and verified; $(awk -v b="$total" 'BEGIN { printf "%.2f GB, about $%.2f a month to keep at $0.10 a GB", b / 1e9, b / 1e9 * 0.10 }')"
