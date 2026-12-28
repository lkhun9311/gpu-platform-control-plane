#!/bin/sh
# Refuses to start the store unless NetworkPolicy is seen to work, because its policy would otherwise protect nothing.
#
# The store's policy lets it reach one port of the cluster's DNS server, the metrics port, and no other.
# So the same server must answer there and must not answer on its DNS port.
# The first shows that the network, the server and the tool below work, and only beside it does the second show a policy.
# A policy can take some seconds to apply to a new Pod, so both are asked again until they hold or the tries are used up.
#
# REACHABLE and BLOCKED name other addresses, as "host port", for a DNS server that serves its metrics elsewhere; the
# store's policy must then allow the first.
for tool in awk nc sleep; do
  command -v "$tool" >/dev/null || { echo "REFUSED: $tool is not in this image, so nothing can be tested" >&2; exit 1; }
done
dns=$(awk '/^nameserver/ {print $2; exit}' /etc/resolv.conf)
reachable=${REACHABLE:-$dns 9153}
blocked=${BLOCKED:-$dns 53}
case "$reachable$blocked" in " "*) echo "REFUSED: no nameserver to test with" >&2; exit 1 ;; esac
answers() { nc -z -w 2 "${1% *}" "${1#* }" 2>/dev/null; }
tries=${TRIES:-30}
held=0
while [ "$tries" -gt 0 ]; do
  up=no open=no
  answers "$reachable" && up=yes
  answers "$blocked" && open=yes
  if [ "$up$open" = yesno ]; then held=$((held + 1)); else held=0; fi
  # Three in a row, so one lost packet is not taken for a policy.
  [ "$held" -ge 3 ] && { echo "ok: $reachable answers and $blocked does not, so NetworkPolicy is enforced"; exit 0; }
  tries=$((tries - 1))
  sleep 1
done
if [ "$up" = no ]; then
  echo "REFUSED: $reachable does not answer although the store's NetworkPolicy allows it." >&2
  echo "Without one address that answers, a blocked one shows nothing. Set REACHABLE to an address that does." >&2
else
  echo "REFUSED: $blocked answers although the store's NetworkPolicy does not allow it." >&2
  echo "The cluster does not enforce NetworkPolicy, so any Pod could reach the log store. Install a CNI that enforces it." >&2
fi
exit 1
