# shellcheck shell=bash
# The benchharness binary the studies replay with: built before anything is bought, and checked where it is used.
#
# A runner that builds it after the session has scaled the GPU nodes up spends card hours on a compiler and on module
# downloads, and an unbounded build that stalls holds the cards until the session's deadline.
# So the paid session builds it in its preflight (hack/eks-gitops-session.sh) and passes it on as BENCHHARNESS_BIN.
# A runner started without one, as a kind rehearsal is, builds it here under a bound taken from its own end.
# hack/test/check-harness-bin.sh drives these functions, and check-bounded-calls.sh keeps every build tool under timeout.

# harness_build REPO DEST SECS: REPO's ./cmd/benchharness built into DEST, or a failure once SECS seconds have passed.
# -buildvcs=true makes a build that cannot record its commit fail, since harness_check refuses a binary without one.
# GOWORK=off keeps a go.work in or above the checkout from replacing dependencies the recorded commit does not name.
# -mod=readonly does the same for a vendor directory, which go build would otherwise read by default.
harness_build() {
  (cd "$1" && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 GOWORK=off timeout -k 10 "$3" go build -mod=readonly -buildvcs=true -o "$2" ./cmd/benchharness)
}

# harness_build_head REPO DEST SECS: harness_build of a detached copy of REPO's HEAD, which is removed afterwards.
# The launch gate reads the checkout at one moment and a build of the checkout reads it at another, so an edit made
# and reverted in between would ship code no commit holds; a copy of HEAD has nothing to race.
harness_build_head() {
  local tmp rc=0
  tmp="$(mktemp -d)" || return 1
  timeout 120 git -C "$1" worktree add -q --detach "$tmp/head" HEAD || {
    rm -rf "$tmp"
    return 1
  }
  harness_build "$tmp/head" "$2" "$3" || rc=$?
  timeout 120 git -C "$1" worktree remove --force "$tmp/head" || {
    echo "could not remove the build's copy of HEAD at $tmp/head"
    ((rc)) || rc=1
  }
  rm -rf "$tmp"
  return "$rc"
}

# harness_check REPO BIN: prints the commit BIN was built from, and fails unless that is REPO's HEAD.
# The commit is read from the binary itself, so a stale build left at the same path cannot pass for a new one.
# Whether the tree was modified is reported and not compared: terraform init can rewrite a tracked lock file between
# the preflight build and the runner, and refusing there would waste the cards over a file the harness never reads.
harness_check() {
  local head info rev mod
  [[ -f "$2" && -x "$2" ]] || {
    echo "$2 is not an executable file"
    return 1
  }
  head="$(git -C "$1" rev-parse HEAD 2>&1)" || {
    echo "could not read the checkout's commit: ${head:0:200}"
    return 1
  }
  info="$(timeout 60 go version -m "$2" 2>&1)" || {
    echo "could not read the build information of $2: ${info:0:200}"
    return 1
  }
  rev="$(sed -n 's/^[[:space:]]*build[[:space:]]*vcs\.revision=//p' <<<"$info")"
  mod="$(sed -n 's/^[[:space:]]*build[[:space:]]*vcs\.modified=//p' <<<"$info")"
  [[ -n "$rev" ]] || {
    echo "$2 records no commit, so which code it would run is unknown"
    return 1
  }
  [[ "$rev" == "$head" ]] || {
    echo "$2 was built from $rev, not from the checkout's $head"
    return 1
  }
  echo "$rev (vcs.modified=${mod:-unrecorded})"
}

# harness_take REPO DEST END: puts at DEST the harness this run replays with, and prints where it came from.
# A build here keeps 60 s before END for what follows it and is given at most 600 s.
# With under 30 s left nothing is built, since a build cut short leaves no harness and has only spent the time.
harness_take() {
  local why left
  if [[ -n "${BENCHHARNESS_BIN:-}" ]]; then
    why="$(harness_check "$1" "$BENCHHARNESS_BIN")" || {
      echo "$why"
      return 1
    }
    cp "$BENCHHARNESS_BIN" "$2" || {
      echo "could not copy $BENCHHARNESS_BIN to $2"
      return 1
    }
    echo "the session's preflight build of $why"
    return 0
  fi
  left=$(($3 - $(date +%s) - 60))
  ((left > 600)) && left=600
  ((left >= 30)) || {
    echo "no BENCHHARNESS_BIN, and ${left} s before the end less 60 s is too little to build one"
    return 1
  }
  why="$(harness_build "$1" "$2" "$left" 2>&1)" || {
    rm -f "$2"
    echo "the harness did not build within ${left} s: $(tail -c 300 <<<"$why")"
    return 1
  }
  why="$(harness_check "$1" "$2")" || {
    echo "$why"
    return 1
  }
  echo "built here within ${left} s from $why"
}
