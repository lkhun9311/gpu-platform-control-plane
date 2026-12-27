#!/usr/bin/env bash
#
# Compile one Kueue release's scheduler package with the oracle's answering loop laid over it.
#
#   hack/reclaim-oracle/build.sh VERSION OUTPUT
#
# VERSION is anything the Go module proxy resolves for sigs.k8s.io/kueue: a release such as v0.18.3, or a commit of main.
# The module's checksum is verified by go, and its files are copied before the build so that the module cache stays as it was.
# An unmerged pull request must not be given here; the study compares only what the Kueue project has merged.
set -euo pipefail
version=${1:?usage: build.sh VERSION OUTPUT}
output=$(realpath -m "${2:?usage: build.sh VERSION OUTPUT}")
here=$(cd "$(dirname "$0")" && pwd)

work=$(mktemp -d)
trap 'chmod -R u+w "$work" && rm -rf "$work"' EXIT
mkdir -p "$work/ask" "$(dirname "$output")"
(cd "$work/ask" && go mod init ask >/dev/null 2>&1)
found=$(cd "$work/ask" && GOFLAGS=-mod=mod go mod download -json "sigs.k8s.io/kueue@$version")
dir=$(sed -n 's/^\t"Dir": "\(.*\)",\{0,1\}$/\1/p' <<<"$found")
resolved=$(sed -n 's/^\t"Version": "\(.*\)",\{0,1\}$/\1/p' <<<"$found")
if [ -z "$dir" ] || [ -z "$resolved" ]; then
  echo "build.sh: go did not say where sigs.k8s.io/kueue@$version is: $found" >&2
  exit 1
fi
cp -r "$dir" "$work/kueue"
chmod -R u+w "$work/kueue"

# v0.18 is the only line here whose getAssignments takes no context.
case "$resolved" in
  v0.18.*) adapter=api_v0.18_test.go ;;
  *) adapter=api_v0.21_test.go ;;
esac
cp "$here/testdata/decide_test.go" "$work/kueue/pkg/scheduler/zz_oracle_decide_test.go"
cp "$here/testdata/$adapter" "$work/kueue/pkg/scheduler/zz_oracle_api_test.go"
(cd "$work/kueue" && go test -c -o "$output" ./pkg/scheduler)
echo "$resolved" > "$output.version"
echo "build.sh: $resolved -> $output"
