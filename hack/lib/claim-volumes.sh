#!/usr/bin/env bash
# Shared claim-volume tracking keeps teardown checks consistent between the E2E and tenant-boundary sessions.

# record_claim_volumes RAW SECONDS NS... appends every bound EBS volume for the namespaces to RAW every 10 seconds.
# Repeated recording preserves the volume ID after a harness deletes its namespaces and their PersistentVolumes.
# It stops by itself after SECONDS, so a session that dies meanwhile does not leave it polling.
record_claim_volumes() {
  local raw="$1" end=$(($(date +%s) + $2)) ns
  shift 2
  while (($(date +%s) < end)); do
    for ns in "$@"; do
      kc get pv -o jsonpath="{range .items[?(@.spec.claimRef.namespace==\"$ns\")]}{.spec.csi.volumeHandle}{\"\\n\"}{end}" \
        >>"$raw" 2>/dev/null || true
    done
    sleep 10
  done
}

# e2e_volume_state ID: the volume's state, or `deleted` once EC2 no longer knows it, or nothing if EC2 could not answer.
e2e_volume_state() {
  local out
  if out="$(aws ec2 describe-volumes --region "$REGION" --volume-ids "$1" --query 'Volumes[0].State' --output text 2>&1)"; then
    echo "$out"
  elif [[ "$out" == *InvalidVolume.NotFound* ]]; then
    echo deleted
  fi
}

# release_claim_volumes LABEL DIR SINCE EXPECTATION NS...: waits until every recorded or CSI-tagged volume is deleted.
# EXPECTATION is expected when the selected suite creates a claim and not-expected when an empty scan is valid.
# The volumes go before the cluster because a CSI volume pending deletion when its node goes can remain detached and billing.
# Every namespace NS must already be deleting; the caller deletes them, because only it knows which it created.
release_claim_volumes() {
  local label="$1" dir="$2" since="$3" expectation="$4" v state end ns scan scan_failed_ns=""
  shift 4
  case "$expectation" in expected | not-expected) ;; *) bad "$label: invalid claim expectation '$expectation'"; return 1 ;; esac
  # The CSI driver tags each volume with its claim's namespace, which finds one the watcher's 10s polls missed.
  # Only volumes created since the harness started count because the session refuses to start beside another cluster.
  # An older volume left by another cluster is therefore not waited on here.
  for ns in "$@"; do
    if scan="$(aws ec2 describe-volumes --region "$REGION" \
      --filters "Name=tag:kubernetes.io/created-for/pvc/namespace,Values=$ns" \
      --query 'Volumes[].[VolumeId,CreateTime]' --output text 2>>"$dir/clear.log")"; then
      awk -v since="$since" '($2 "") >= (since "") {print $1}' <<<"$scan" >>"$dir/volumes.txt.raw"
    else
      scan_failed_ns="$ns"
    fi
  done
  sort -u "$dir/volumes.txt.raw" 2>/dev/null | grep -E '^vol-[0-9a-f]+$' >"$dir/volumes.txt" || true
  if [[ ! -s "$dir/volumes.txt" ]]; then
    if [[ "$expectation" == not-expected ]]; then
      if [[ -n "$scan_failed_ns" ]]; then
        bad "$label: the CSI tag scan for $scan_failed_ns failed, so no leftover volume can be ruled out"
        return 1
      fi
      ok "$label: no claim was created in $* and the CSI tag scan found none"
      return 0
    fi
    bad "$label: no volume of the claim in $* was recorded, so none can be shown deleted"
    return 1
  fi
  end=$(($(date +%s) + 300))
  while read -r v; do
    while :; do
      state="$(e2e_volume_state "$v")"
      [[ "$state" == deleted ]] && break
      if (($(date +%s) >= end)); then
        bad "$label: volume $v is still '${state:-unreadable}' after 300s; the destroy goes ahead, so delete it by hand"
        return 1
      fi
      sleep 10
    done
    printf '%s\tdeleted\t%s\n' "$v" "$(date -u +%Y-%m-%dT%H:%M:%SZ)" >>"$dir/volumes-deleted.tsv"
    ok "$label: volume $v of the claim in $* deleted"
  done <"$dir/volumes.txt"
}
