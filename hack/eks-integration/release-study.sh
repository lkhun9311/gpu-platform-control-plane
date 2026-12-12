# release_study, sourced by hack/eks-gitops-session.sh before the integration phases; sourced, never run.
# shellcheck shell=bash

# release_study CONTEXT NS DIR: archives what the study's namespace still holds into DIR, deletes the namespace, and
# succeeds only once it is gone.
# The study keeps its collector when it stops on a failure, and on 2026-12-12 that Pod's whole-core request was still
# reserved on a t3.large when the integration phases asked for theirs, so a client Pod could not be placed.
# The phases therefore start on CPU nodes the study no longer holds, whichever way the study ended.
# Prints one line saying what it did or why it could not.
release_study() {
  local ctx=$1 ns=$2 dir=$3 err p end
  # It runs on the paid card before the phases' own timeout starts, so every call and the whole release are bounded:
  # an API server that stops answering would otherwise hold the card until the external watchdog.
  end=$(($(date +%s) + ${RELEASE_BUDGET_S:-900}))
  release_kc() { timeout "${RELEASE_CALL_S:-60}" kubectl --request-timeout=30s --context "$ctx" "$@"; }
  # release_left: seconds left of the budget, which caps the long operations so none outlasts it.
  release_left() { echo $((end - $(date +%s))); }
  # release_cap N: N or the budget left if less, never 0, which timeout reads as no limit at all.
  release_cap() { local t; t=$(release_left); ((t < 1)) && t=1; echo $((t < $1 ? t : $1)); }
  mkdir -p "$dir" || { echo "could not make $dir"; return 1; }
  err=$(release_kc get namespace "$ns" -o name 2>&1 >/dev/null)
  (($? != 124)) || err="no answer in ${RELEASE_CALL_S:-60}s"
  if [[ -n "$err" ]]; then
    # Only NotFound means the study left nothing; any other error is an unanswered question, not an empty namespace.
    if [[ "$err" == *NotFound* ]]; then
      echo "the study left no $ns namespace"
      return 0
    fi
    echo "could not read namespace $ns: $err"
    return 1
  fi
  release_kc -n "$ns" get pods -o wide >"$dir/pods.txt" 2>&1
  release_kc -n "$ns" describe pods >"$dir/describe-pods.txt" 2>&1
  # A cell that failed while copying its rows off the collector leaves them there and nowhere else, so its /study is
  # archived before the namespace goes; a Pod that cannot be read is recorded, not fatal, as its rows were already lost.
  for p in $(release_kc -n "$ns" get pods --field-selector=status.phase=Running -o name 2>>"$dir/archive.log"); do
    p=${p#pod/}
    if (($(date +%s) >= end)); then
      echo "the release budget ran out before $p:/study was archived"
      return 1
    fi
    if timeout "$(release_cap 600)" kubectl --context "$ctx" -n "$ns" exec "$p" -- tar czf - -C / study >"$dir/$p-study.tar.gz" 2>>"$dir/archive.log"; then
      echo "archived $p:/study" >>"$dir/archive.log"
    else
      echo "could not archive $p:/study" >>"$dir/archive.log"
      rm -f "$dir/$p-study.tar.gz"
    fi
  done
  if (($(release_left) <= 0)); then
    echo "the release budget of ${RELEASE_BUDGET_S:-900}s ran out before namespace $ns was deleted"
    return 1
  fi
  timeout "$(release_cap 330)" kubectl --request-timeout=30s --context "$ctx" delete namespace "$ns" --wait=true --timeout=300s >>"$dir/delete.log" 2>&1
  # The delete's own wait can end early on a client timeout, so the namespace being gone is read, not assumed.
  for _ in $(seq 60); do
    if (($(date +%s) >= end)); then
      echo "namespace $ns is still present when the release budget of ${RELEASE_BUDGET_S:-900}s ran out"
      return 1
    fi
    err=$(release_kc get namespace "$ns" -o name 2>&1 >/dev/null)
    if [[ "$err" == *NotFound* ]]; then
      echo "the study's $ns namespace was archived to $(basename "$dir") and deleted"
      return 0
    fi
    sleep "${RELEASE_POLL_S:-5}"
  done
  echo "namespace $ns is still present after its delete and 60 reads"
  return 1
}
