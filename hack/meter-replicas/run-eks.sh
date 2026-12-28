#!/usr/bin/env bash
# Repeats hack/meter-replicas/rehearse-kind.sh on an EKS cluster that someone else made (#1158), and asks what kind cannot:
# whether a replica that is replaced on another node gets its ledger volume back, how long that takes, and whether every
# completed request is on exactly one invoice then too.
#
#   CONTEXT=<context> IMAGES_ENV=<file> DEADLINE=<epoch seconds> OUT=<new dir> bash hack/meter-replicas/run-eks.sh
#
# hack/lib/studies-session.sh calls it inside a paid session.
# It buys nothing, and it leaves what it made for the session to delete.
# The stack, the load and seven of the cells are the kind run's own, and move-1, move-2 and move-3 are added:
# each closes the node of one replica, deletes its Pod and opens the node again.
# docs/superpowers/specs/2026-12-28-kind-studies-eks-registration.md says what would refute the claims.
#
# Exit 0 PASS, 1 FAIL, 2 NO RESULT or a setup that failed.
set -uo pipefail
cd "$(dirname "$0")/../.." || exit 2
refuse() { echo "run-eks.sh: $*" >&2; exit 2; }
for v in CONTEXT IMAGES_ENV DEADLINE OUT; do
  [[ -n "${!v:-}" ]] || refuse "$v is not set"
done
[[ "$CONTEXT" != kind-* ]] || refuse "$CONTEXT is a kind cluster, whose volumes cannot follow a Pod to another node; rehearse-kind.sh runs there"
[[ "$DEADLINE" =~ ^[0-9]+$ ]] || refuse "DEADLINE must be a time in epoch seconds, not '$DEADLINE'"
# A part of the cells would end as NO RESULT after the cluster was paid for.
[[ -z "${CELLS:-}" ]] || refuse "CELLS belongs to the kind rehearsal; on EKS every registered cell runs"
[[ ! -e "$OUT" ]] || refuse "$OUT exists"
for tool in kubectl jq python3 openssl timeout; do
  command -v "$tool" >/dev/null || refuse "missing tool $tool"
done
dirty=$(git status --porcelain -- config hack/meter-replicas) || refuse "could not read the tree"
[[ -z "$dirty" ]] || refuse "uncommitted changes; what runs must be a commit"
# The session's time limit ends the run below and not this script, so what was measured until then is still scored.
trap 'echo "run-eks.sh: told to stop" >&2' TERM
cells=$(python3 -B hack/meter-replicas/score.py --cells --target eks) || refuse "read the registered cells"
env TARGET=existing KCTX="$CONTEXT" CONFIRM_CONTEXT="$CONTEXT" METER_CELLS="$cells" AFTER_SETUP="$PWD/hack/meter-replicas/cells.sh" \
  ENGINE_STUB=1 bash hack/billing-e2e-kind.sh || echo "the run ended early; the scorer says what is missing" >&2
[[ -d "$OUT" ]] || exit 2
python3 -B hack/meter-replicas/score.py "$OUT" --target eks --json "$OUT/verdict.json" | tee "$OUT/verdict.txt"
exit "${PIPESTATUS[0]}"
