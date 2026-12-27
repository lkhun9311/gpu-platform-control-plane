#!/bin/sh
# Refuses to start the store where NetworkPolicy is not enforced, because its policy would then protect nothing.
#
# The store's policy allows it no egress, so a cluster that enforces it does not let this Pod reach the cluster's DNS.
# A policy can take some seconds to apply to a new Pod, so a connection is a failure only if it still works at the end.
# A DNS server that is down looks the same as an enforced policy, so this can miss a fault and never invents one.
target=$(awk '/^nameserver/ {print $2; exit}' /etc/resolv.conf)
[ -n "$target" ] || { echo "REFUSED: no nameserver to test with" >&2; exit 1; }
tries=${TRIES:-30}
blocked=0
while [ "$tries" -gt 0 ]; do
  if nc -z -w 2 "$target" 53 2>/dev/null; then blocked=0; else blocked=$((blocked + 1)); fi
  # Three in a row, so one lost packet is not taken for a policy.
  [ "$blocked" -ge 3 ] && { echo "ok: egress of this Pod is blocked, so NetworkPolicy is enforced"; exit 0; }
  tries=$((tries - 1))
  sleep 1
done
echo "REFUSED: this Pod can reach $target although its NetworkPolicy allows no egress." >&2
echo "The cluster does not enforce NetworkPolicy, so any Pod could reach the log store. Install a CNI that enforces it." >&2
exit 1
