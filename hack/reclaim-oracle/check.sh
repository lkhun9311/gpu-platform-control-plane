#!/usr/bin/env bash
#
# The short comparison `make reclaim-oracle` and CI run: the Kueue release this platform deploys against 500 seeded clusters.
#
#   hack/reclaim-oracle/check.sh            compare with the committed answer
#   hack/reclaim-oracle/check.sh --update   write the answer of a newly deployed release
#
# The committed answer pins what the deployed release does, defects included, so a new release shows what it changed.
set -euo pipefail
cd "$(dirname "$0")/../.."
version=$(sed -n 's/^version=//p' config/kueue-controller/RELEASE)
[ -n "$version" ] || { echo "check.sh: config/kueue-controller/RELEASE names no version" >&2; exit 1; }
want=hack/reclaim-oracle/expected-$version.json
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

hack/reclaim-oracle/build.sh "$version" "$work/kueue"
go build -o "$work/oracle" ./cmd/reclaimoracle
"$work/oracle" compare -kueue "$work/kueue" -seed 1 -clusters 500 -reduce 0 -out "$work/out" > /dev/null
if [ "${1:-}" = --update ]; then
  cp "$work/out/summary.json" "$want"
  echo "check.sh: wrote $want"
fi
if [ ! -f "$want" ]; then
  echo "check.sh: $want is missing; Kueue $version was never compared, so read its answers and run this with --update" >&2
  exit 1
fi
diff -u "$want" "$work/out/summary.json"
"$work/oracle" replay -kueue "$work/kueue" hack/reclaim-oracle/cases/*.json
echo "check.sh: Kueue $version answers 500 clusters and $(find hack/reclaim-oracle/cases -name '*.json' | wc -l) saved cases as committed"
