#!/usr/bin/env bash
# Checks that the serving-release workflow runs for a change to any package its three images build from.
# A package missing from the paths filter lets a pull request change an image without the release check running (#702).
# The packages come from go list, so a new import is checked the day it is added.
set -euo pipefail
cd "$(dirname "$0")/../.."
WF=.github/workflows/serving-release.yml
mod=$(go list -m)
deps=$(go list -deps ./cmd ./cmd/gateway ./cmd/benchharness | sed -n "s|^$mod/||p")
[ -n "$deps" ] || { echo "FAIL: go list named no package of $mod, so nothing was checked"; exit 1; }
# The pull_request paths, one per line, as written in the workflow.
paths=$(sed -n '/^  pull_request:/,/^  [a-z_]*:$/p' "$WF" | sed -n 's/^ *- \([^ #]*\).*/\1/p')
[ -n "$paths" ] || { echo "FAIL: no pull_request paths read from $WF"; exit 1; }
fail=0
n=0
for pkg in $deps; do
  n=$((n + 1))
  covered=0
  # Read line by line, because an unquoted api/** would expand as a glob against the tree.
  while IFS= read -r p; do
    case $p in
      */\*\*) [[ $pkg/ == "${p%\*\*}"* ]] && covered=1 ;;
      # dir/*.go covers the package in dir itself, every file of it, without its subdirectories.
      */\*.go) [ "${p%/\*.go}" = "$pkg" ] && covered=1 ;;
      *) [ "$p" = "$pkg" ] && covered=1 ;;
    esac
  done <<<"$paths"
  if [ "$covered" = 1 ]; then echo "ok: $pkg"; else echo "FAIL: $pkg is built into an image but not in $WF's paths"; fail=1; fi
done
if [ "$fail" != 0 ]; then echo "check-serving-release-paths: FAILED"; exit 1; fi
echo "check-serving-release-paths: all $n packages are in the paths filter"
