# shellcheck shell=bash
# Checks that rehearse-kind.sh relies on to refuse evidence it cannot prove; sourced by it and by test_harness.sh.
# Callers define k (kubectl against the cluster), in_probe, in_obs, key_for, and set ENG, LOG, MODEL and GW_URL.

# exdir_must_be_empty refuses a directory that already holds anything.
# A rerun into an old run's directory would mix its files with the old ones.
exdir_must_be_empty() {
  local dir=$1
  if [[ -d "$dir" && -n "$(ls -A "$dir")" ]]; then
    echo "EXDIR $dir is not empty; pick a new one" >&2
    return 1
  fi
}

# http_code_from runs curl through a kubectl exec function and prints its HTTP code.
# It prints 000 when the target refused, and infra when the exec itself failed, so the two are never confused.
http_code_from() {
  local fn=$1 url=$2 out
  out="$("$fn" sh -c 'curl -sS -o /dev/null -w "%{http_code}" --max-time 5 "$1" 2>/dev/null; exit 0' _ "$url" 2>>"${LOG:-/dev/null}")" || {
    echo infra
    return 0
  }
  echo "${out:-infra}"
}

# probe sends one small streaming request through the Go gateway from outside gie-engines, with any extra curl
# arguments, and prints "<id> <http code> <seconds> <1 when the [DONE] marker arrived>".
# The code is infra when the exec into the probe Pod failed, which is not an answer from the service.
probe() {
  local arm=$1 id=$2 max_tokens=$3 limit=$4
  shift 4
  local body
  body="{\"model\":\"$MODEL\",\"stream\":true,\"max_tokens\":$max_tokens,\"messages\":[{\"role\":\"user\",\"content\":\"probe $id\"}]}"
  # shellcheck disable=SC2016 # the script runs in the probe Pod, which expands it
  in_probe sh -c 'lim=$1 key=$2 id=$3 body=$4 url=$5; shift 5; rm -f /tmp/body; \
    out=$(curl -sS -N -o /tmp/body -w "%{http_code} %{time_total}" --max-time "$lim" -H "Authorization: Bearer $key" \
      -H "Content-Type: application/json" -H "X-Request-Id: $id" "$@" -d "$body" "$url/v1/chat/completions" 2>/dev/null); \
    d=0; grep -q "data: \[DONE\]" /tmp/body 2>/dev/null && d=1; echo "$id ${out:-infra 0} $d"' \
    _ "$limit" "$(key_for "$arm")" "$id" "$body" "$GW_URL" "$@" 2>>"${LOG:-/dev/null}" || echo "$id infra 0 0"
}

# ready_endpoints prints how many ready addresses the Service's EndpointSlices hold, or fails when it cannot read them.
ready_endpoints() {
  local svc=$1 out
  k -n "$ENG" get svc "$svc" -o name >/dev/null 2>>"${LOG:-/dev/null}" || return 1
  out="$(k -n "$ENG" get endpointslices -l "kubernetes.io/service-name=$svc" \
    -o jsonpath='{range .items[*].endpoints[*]}{.conditions.ready}{"\n"}{end}' 2>>"${LOG:-/dev/null}")" || return 1
  grep -c '^true$' <<<"$out" || true
}

# epp_gone prints "pods=<n> endpoints=<n>" for a stopped picker and succeeds only when both are 0.
# A read that fails prints infra for that field and fails, so an unreadable cluster is never a gone picker.
epp_gone() {
  local d=$1 pods eps ok=0
  if pods="$(k -n "$ENG" get pod -l "llm-d-router-gateway=$d" -o name 2>>"${LOG:-/dev/null}")"; then
    pods="$(grep -c . <<<"$pods" || true)"
  else
    pods=infra
  fi
  eps="$(ready_endpoints "$d")" || eps=infra
  echo "pods=$pods endpoints=$eps"
  [[ "$pods" == 0 && "$eps" == 0 ]] || ok=1
  return "$ok"
}

# epp_rollout prints "rollout=<0|1> ready=<n> endpoints=<n>" and succeeds only when the rollout finished, one replica
# is ready and its Service has one ready address.
epp_rollout() {
  local d=$1 roll=0 ready eps ok=0
  k -n "$ENG" rollout status "deploy/$d" --timeout=180s >>"${LOG:-/dev/null}" 2>&1 && roll=1
  ready="$(k -n "$ENG" get "deploy/$d" -o jsonpath='{.status.readyReplicas}' 2>>"${LOG:-/dev/null}")" || ready=infra
  eps="$(ready_endpoints "$d")" || eps=infra
  echo "rollout=$roll ready=${ready:-0} endpoints=$eps"
  [[ "$roll" == 1 && "${ready:-0}" == 1 && "$eps" == 1 ]] || ok=1
  return "$ok"
}

# save_log writes one command's output to a new file named <stem>.<n>.log, and keeps nothing when the command fails.
# An earlier snapshot is never overwritten, so a later failed read cannot empty it; a failure is counted in <dir>/log-save-failures.
SAVE_SEQ=0
save_log() {
  local stem=$1
  shift
  SAVE_SEQ=$((SAVE_SEQ + 1))
  local out="$stem.$SAVE_SEQ.log"
  if "$@" >"$out.part" 2>>"${LOG:-/dev/null}"; then
    mv "$out.part" "$out"
  else
    rm -f "$out.part"
    echo "$stem" >>"$(dirname "$stem")/log-save-failures"
  fi
}
