#!/usr/bin/env bash
# Turns an Argo CD Application's automated sync off for the study and later puts back exactly what it had.
#
#   argo-auto.sh save    CONTEXT APP FILE
#   argo-auto.sh restore CONTEXT APP FILE
#
# save writes the Application's syncPolicy.automated to FILE before removing it, so a run that dies in between still
# leaves what to restore.
# An Application with no automated sync writes null and is not patched, because there is nothing to turn off.
# restore merges the saved value back, so pruning and self-healing return only if the Application had them before.
set -uo pipefail
verb=${1:?save|restore} ctx=${2:?context} app=${3:?application} file=${4:?file}
k() { kubectl --context "$ctx" --request-timeout=30s -n argocd "$@"; }
case "$verb" in
  save)
    json=$(k get application "$app" -o json) || exit 1
    auto=$(python3 -I -c 'import json,sys; print(json.dumps(((json.load(sys.stdin).get("spec") or {}).get("syncPolicy") or {}).get("automated"), separators=(",", ":"), sort_keys=True))' <<<"$json") || exit 1
    printf '%s\n' "$auto" >"$file" || exit 1
    [[ "$auto" != null ]] || exit 0
    k patch application "$app" --type json -p '[{"op":"remove","path":"/spec/syncPolicy/automated"}]' ;;
  restore)
    [[ -s "$file" ]] || exit 0
    auto=$(<"$file")
    [[ "$auto" != null ]] || exit 0
    k patch application "$app" --type merge -p "{\"spec\":{\"syncPolicy\":{\"automated\":$auto}}}" ;;
  *) echo "argo-auto.sh: unknown verb $verb" >&2; exit 2 ;;
esac
