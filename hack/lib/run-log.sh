# shellcheck shell=bash
# Gives a run a transcript of its own, so a run never writes over one that an earlier run left.
#
# Four kind scripts wrote to one fixed, tracked path each and emptied it as their first act.
# A run that stopped at its first refusal left the committed evidence holding a few lines of that refusal.
#
# Like hack/lib/kind-owned.sh it never calls `set`, never `cd`s and installs no traps: those belong to the caller.

# rl_new_log NAME [PATH]: prints the path of a new, empty transcript and returns 1, with the reason on stderr, when it cannot.
# With no PATH the transcript is tmp/NAME/<UTC time>-<pid>/evidence.log under the current directory, which git ignores.
# A PATH the caller names is used as it is, and refused when something is already there.
rl_new_log() {
  local name=$1 given=${2:-} dir log
  if [ -n "$given" ]; then
    log=$given
    dir=$(dirname "$given")
    if [ -e "$log" ]; then
      echo "run-log: refusing: $log exists, and a run does not write over a transcript; name a new LOG" >&2
      return 1
    fi
    mkdir -p "$dir" || { echo "run-log: could not create $dir" >&2; return 1; }
  else
    dir=${RUN_LOG_ROOT:-tmp}/$name/$(date -u +%Y%m%dT%H%M%SZ)-$$
    log=$dir/evidence.log
    mkdir -p "$(dirname "$dir")" || { echo "run-log: could not create $(dirname "$dir")" >&2; return 1; }
    # Without -p, so a directory that is already there is a refusal and not a place to write into.
    mkdir "$dir" || { echo "run-log: refusing: $dir exists or could not be created" >&2; return 1; }
  fi
  # Created with noclobber, so of two runs given one new path only the first gets it.
  # A plain redirection let both pass the check above, and the second emptied what the first had written.
  (set -o noclobber; : >"$log") 2>/dev/null || { echo "run-log: refusing: $log was created by another run a moment ago, or cannot be written" >&2; return 1; }
  printf '%s' "$log"
}
