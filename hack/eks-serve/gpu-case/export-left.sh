#!/usr/bin/env bash
# export-left.sh: the session's last copy of a GPU case's kept collectors, run before the cluster is destroyed.
#
# The GPU case keeps a stopped study's collector when it could not copy the study's rows out, and lists it in
# gpu-case/collectors-left.txt.
# The destroy takes the collector and the only copy of those finished requests with it, so this tries once more.
# It also tries both studies' collectors when the case itself was killed before it could list them: a signal to the
# session's process group ends run.sh without its export, while each study runner still writes its STOPPED.
# It copies only the files still missing, all within EXPORT_LEFT_S, and always exits 0, so it never holds up the destroy.
#
# Environment: CONTEXT, EXDIR, EXPORT_LEFT_S (seconds for the whole export, default 120).
set -uo pipefail
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
: "${CONTEXT:?CONTEXT must name the cluster}" "${EXDIR:?EXDIR must be set}"
OUT="$EXDIR/gpu-case"
LIST="$OUT/collectors-left.txt"
# Each line is "namespace study-directory"; a study the list does not name is tried when its directory exists, and an
# export finds no collector and copies nothing when the case had released it.
targets="$(
  { cat "$LIST" 2>/dev/null
    echo "prefix-route-collector $EXDIR/prefix-route-study"
    echo "pool-study-collector $EXDIR/pool-study"; } | awk '!seen[$0]++'
)"
[[ -d "$EXDIR/prefix-route-study" || -d "$EXDIR/pool-study" || -s "$LIST" ]] || exit 0
mkdir -p "$OUT"
# CALL_END is the wall-clock second no cluster call may run past, and K_CAP the longest one call may take.
# Every call ends by EXPORT_LEFT_S from now, so the destroy waits on this for at most that long.
CALL_END=$(($(date +%s) + ${EXPORT_LEFT_S:-120}))
K_CAP=60
k() {
  local b=$((CALL_END - $(date +%s)))
  ((b > K_CAP)) && b=$K_CAP
  if ((b <= 0)); then
    echo "k: no time left before $CALL_END for: $*" >&2
    return 124
  fi
  # The one timeout that owns kubectl: in the caller's process group, and killed 3 s after a TERM it ignores.
  # --request-timeout, measured with kubectl v1.36.3 on kind at 5 s: it does not cut an exec, busy or silent, or a
  # port-forward, and wait --for=condition and --for=delete keep their own --timeout, but logs -f is cut at it.
  # So nothing follows logs through k, and check-bounded-calls.sh refuses a call that would.
  timeout --foreground -k 3 "$b" kubectl --context "$CONTEXT" --request-timeout=30s "$@"
}
log() { printf '%s  %s\n' "$(date -u +%Y-%m-%dT%H:%M:%SZ)" "$*" | tee -a "$OUT/run.log"; }
# shellcheck source=hack/eks-serve/gpu-case/collector-lib.sh
. "$HERE/collector-lib.sh"
while read -r ns dir; do
  [[ -n "$ns" && -d "$dir" ]] || continue
  rc=0
  export_collector "$ns" "$dir/collector-export" "$dir" "$CALL_END" || rc=$?
  case "$rc" in
    0) log "export-left: every file the collector in $ns held is now in $dir/collector-export" ;;
    2) log "export-left: $ns: copied, but the replay could not be confirmed stopped, so the export stays PARTIAL" ;;
    3) log "export-left: $ns: the time ran out before every file was copied" ;;
    4)
      if [[ -s "$dir/collector-export/PARTIAL" ]]; then
        log "export-left: $ns: no collector is left, so the PARTIAL export in $dir/collector-export stays partial"
      else
        log "export-left: $ns: no collector is left, so nothing was copied; $dir holds what the case exported before"
      fi
      ;;
    *) log "export-left: $ns: a call failed, and the files it could not copy are lost with the cluster" ;;
  esac
done <<<"$targets"
exit 0
