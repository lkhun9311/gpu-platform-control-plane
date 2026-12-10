# shellcheck shell=bash
# The registered constants of the GPU release gate, sourced by run.sh and by hack/eks-gitops-session.sh.
# They live in one file so the session's deadline covers exactly the waits the runner will make.
# The registration is hack/eks-serve/release-study/README.md; a change here is a change to what it registered.
# shellcheck disable=SC2034 # every value is read by the files that source this one.

# The candidates, in the order the registration fixes.
RELEASE_CANDIDATES=(healthy ttft-regression never-ready)

# The bounded wait for one release to be Ready at its own generation.
# A fresh engine on the card downloads its weights through the NAT every time, because the operator on EKS keeps the
# per-Pod emptyDir, and the 7B candidate's 15.2 GB may take minutes.
# 900 s is the startup probe's own allowance, so the wait never outlasts the probe that would have killed the engine.
RELEASE_WAIT_S=900

# One smoke's whole budget: the 30 s route settle, one warm-up and three judged requests of a 7,695-token prompt, each
# allowed its bound plus 15 s by smoke.py.
RELEASE_SMOKE_BUDGET_S=150

# The prober's period and its per-request limit.
# check_release.py's PROBE_MAX_GAP_S, 15 s, is the longest silence it accepts, so the limit must stay well under it.
RELEASE_PROBE_INTERVAL_S=1
RELEASE_PROBE_TIMEOUT_S=10

# After v1 and each restore, how long the runner waits for the prober to see three answers served in a row.
# The gateway routes a renamed model only once its route cache settles, which on kind took longer than the smoke
# after it; without the wait, the next candidate's apply raced the check that the restore was serving.
RELEASE_SERVED_DWELL_S=60

# Removing the GitOps engine, the client Pod and the key, before any card is bought.
RELEASE_PREPARE_S=600

# release_verify_s is one release's worst case: the wait, the smoke, the served dwell, and a minute for the replace and
# the copies.
release_verify_s() {
  echo $((RELEASE_WAIT_S + RELEASE_SMOKE_BUDGET_S + RELEASE_SERVED_DWELL_S + 60))
}

# release_budget is every bounded step of the run phase: v1, then each candidate and its restore, and 300 s to stop
# the prober and score.
release_budget() {
  echo $(((1 + 2 * ${#RELEASE_CANDIDATES[@]}) * $(release_verify_s) + 300))
}

# release_rehearsal_runs prints the kind runs a rehearsal of CARDS cards makes, from RUNS or the default, or fails.
# The corrupted saved spec is defined for one card only.
# On two cards the surge keeps whatever the restore before never-ready left serving, which a corrupted spec makes the
# slow 7B, so never-ready's smoke on it fails and the run cannot show what the one-card corruption shows.
# The restore check the corruption exists to exercise is the same code for both card counts, so the one-card corrupt
# run covers it, and the two-card purchase needs its normal run alone.
release_rehearsal_runs() {
  local cards=$1 runs=${2:-} r
  if [[ -z "$runs" ]]; then
    runs="normal corrupt"
    [[ "$cards" == 2 ]] && runs=normal
  fi
  for r in $runs; do
    case "$r" in
      normal) ;;
      corrupt) [[ "$cards" == 1 ]] || { echo "RUNS=corrupt is defined for one card only, not CARDS=$cards" >&2; return 1; } ;;
      *) echo "RUNS names '$r', which is not normal or corrupt" >&2; return 1 ;;
    esac
  done
  echo "$runs"
}
