#!/usr/bin/env bash
# Does a Pod that holds one simulated GPU for a known time get an invoice line of that time times the price, and does a
# stretch the GPU meter did not record keep the invoice from being finalised (issue #1190)?
#
# On a kind cluster of its own, made and deleted by hack/billing-e2e-kind.sh, whose setup it reuses, it adds the GPU
# simulator, turns the operator's GPU meter and export on (config/gpu-meter-kind), points billing's rating Job at the
# export, and rates two windows:
#   held     a Pod of the tenant holds one GPU for HOLD_SECONDS and ends; the window must finalize with one GPU line
#   dropped  the operator is deleted for longer than the meter's largest list gap; the window must stay open, and
#            the reason recorded for it must name a span the meter has no record of
# It then rates the first window a second time and requires that no invoice row changed.
# hack/gpu-invoice-kind/windows.sh holds the steps and the checks, and prints PASS or FAIL per check.
#
# Not covered here: the catch-up of a day whose run was missed and the tenant's start day.
# They need closed UTC days, which a run of minutes does not have; services/billing's MissedDayCatchUpTest holds them.
#
# It refuses to start where hack/billing-e2e-kind.sh does: under 8 GiB of available memory, or beside another kind cluster.
# Expected, estimated from the billing rehearsal's setup and not measured: about 25 minutes and 5 GiB.
#
# Usage: hack/gpu-invoice-kind.sh   (KEEP=1 leaves the cluster up; HOLD_SECONDS, default 60)
set -uo pipefail
cd "$(dirname "$0")/.." || exit 1
for tool in docker kind kubectl jq python3; do
  command -v "$tool" >/dev/null || { echo "ABORT: $tool not found" >&2; exit 1; }
done
AFTER_SETUP=$PWD/hack/gpu-invoice-kind/windows.sh exec bash hack/billing-e2e-kind.sh "$@"
