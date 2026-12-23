#!/usr/bin/env bash
#
# Pins the observable behaviour of a single-instance GPU runner so a refactor can be shown to have
# changed nothing.
#
# WHY THIS EXISTS
#
# hack/m5b-scheduler-microtest.sh and the price-of-protection runner share about 150 lines of EC2
# lifecycle: results bucket, instance profile, AMI and subnet discovery, Spot launch with cross-zone
# retry, completion polling, teardown. That is being extracted into hack/lib/spot-run.sh. The obvious
# check -- diff the generated user-data before and after -- proves only that the remote workload is
# unchanged, and the remote workload is not the part being moved. Launch arguments, zone retry, stale
# completion markers and teardown are, and they are the parts that cost money when they break.
#
# So each scenario runs the real script with `aws` and `sleep` replaced by recording stubs, and
# compares the resulting call transcript against a golden file. A refactor that preserves behaviour
# produces no diff.
#
# WHAT IT CANNOT DO
#
# Everything past the AWS API boundary: cloud-init, IAM propagation delay, real Spot capacity, GPU
# readiness, whether the instance can actually reach S3. A green run here is a necessary condition for
# a safe refactor and not a substitute for one real launch.
set -uo pipefail

cd "$(dirname "$0")/../../.." || exit 1
ROOT=$(pwd)
HERE="hack/test/spot-lifecycle"

# The script under test. Overridable so the same driver can pin more than one runner.
TARGET="${TARGET:-hack/m5b-scheduler-microtest.sh}"
# One golden directory per runner, named after it. Two runners sharing a directory would collide on
# scenario names that mean different things, and a stale golden from the other runner would either fail
# for the wrong reason or, worse, pass.
SUITE=$(basename "$TARGET" .sh)
GOLDEN="$HERE/golden/$SUITE"
mkdir -p "$GOLDEN"

# Without the stubs this script runs the REAL aws against whatever credentials are loaded.
#
# It only prepends a directory to PATH, so a missing or non-executable stub is not an error, it is a
# silent change of subject: every scenario would launch real instances or fail with real API errors, and
# the transcript would be empty rather than wrong. The stubs also live under a path that .gitignore's
# "bin/" rule swallowed, so "the files are simply absent" is a state this has actually been in.
for stub in aws sleep; do
  [ -x "$(dirname "$0")/bin/$stub" ] || {
    printf 'FAIL: %s/bin/%s is missing or not executable; refusing to run against the real one\n' \
      "$(dirname "$0")" "$stub" >&2
    exit 2
  }
done

UPDATE=0
# Whether this --update run has already refreshed the shared user-data golden; see run_scenario.
ud_shared_refreshed=0
ONLY=""
for a in "$@"; do
  case "$a" in
    --update) UPDATE=1 ;;
    --only=*) ONLY="${a#--only=}" ;;
    *) printf 'usage: %s [--update] [--only=<scenario>]\n' "$0" >&2; exit 2 ;;
  esac
done

pass=0; fail=0
# Counted so that --only with a misspelled scenario name cannot report "0 passed, 0 failed" and exit 0,
# which is the same sentence a completely green run would print if there were no scenarios left.
selected=0

# Each scenario is a name followed by the stub environment that defines it.
#
# The names say what condition is being pinned, not what the script is expected to do -- the golden
# file is what says that, and it was recorded from the script rather than written by hand.
run_scenario() {
  local name="$1"; shift
  if [ -n "$ONLY" ] && [ "$ONLY" != "$name" ]; then return 0; fi
  selected=$((selected + 1))

  local work; work=$(mktemp -d)
  local out="$work/run"
  mkdir -p "$out"
  # A run directory that an earlier run left files in, for the scenario that reuses one.
  [ -z "${STUB_OUT_HOLDS:-}" ] || echo "an earlier run's file" > "$out/$STUB_OUT_HOLDS"

  export STUB_STATE="$work/state"
  export STUB_TRANSCRIPT="$work/transcript.txt"
  export STUB_OUT="$out"
  : > "$STUB_TRANSCRIPT"

  # The stubs shadow the real binaries by sitting first on PATH.
  local rc=0
  (
    export PATH="$ROOT/$HERE/bin:$PATH"
    export OUT="$out"
    export AWS_REGION=ap-northeast-2
    export BUCKET=stub-bucket
    # Every runner refuses without the owner's approval, so each scenario carries it except the one that pins the refusal.
    if [ -n "${STUB_NO_CONFIRM:-}" ]; then unset SESSION_CONFIRM; else export SESSION_CONFIRM=yes; fi
    # A credential cache with a long life, because the runners refuse to launch on credentials that would
    # expire before the run finishes, and that refusal reads the cache on disk rather than the stubbed CLI.
    #
    # Supplied here rather than weakened there. A skip switch inside a check that exists to stop a GPU
    # billing unattended is a switch that eventually gets set in the wrong place. AWS_CLI_CACHE_DIR only
    # says WHERE to look; the check still runs and still refuses. HOME is left alone because the runners
    # build Go binaries and the build cache lives under it.
    export AWS_CLI_CACHE_DIR="$work/awscache"
    # The lab account comes from outside the repository, so the stub's documented fake one is named and no lab file is read.
    export LAB_ACCOUNT="${STUB_ACCOUNT:-111122223333}" GPUAAS_LAB_ENV="$work/no-lab.env"
    mkdir -p "$AWS_CLI_CACHE_DIR"
    # The entry carries an AccountId, because an entry without one is deliberately not trusted.
    #
    # hack/m5c-gpu-session.sh skips cache entries that carry neither an assumed-role ARN nor an account id:
    # this check exists for the moments when something about the account is wrong, and those are the moments
    # an unidentified entry is most likely to be the wrong one. Planting an identity-less entry therefore
    # made the fallback find nothing and RETURN SUCCESS -- the outcome that runner's own comment calls
    # "worse than the hole it was closing: a guard that refuses to answer always passes". The id matches the
    # stub's sts account so the fallback can actually evaluate what it found.
    #
    # STUB_CACHE_EXPIRES_IN sets that expiry, so a scenario can make the guard refuse rather than pass.
    printf '{"Credentials":{"Expiration":"%s","AccountId":"%s"}}\n' \
      "$(date -u -d "+${STUB_CACHE_EXPIRES_IN:-12 hours}" +%Y-%m-%dT%H:%M:%SZ 2>/dev/null || date -u -v+12H +%Y-%m-%dT%H:%M:%SZ)" \
      "${STUB_ACCOUNT:-111122223333}" \
      > "$AWS_CLI_CACHE_DIR/stub.json"
    "$@" >"$work/stdout.txt" 2>"$work/stderr.txt"
  ) || rc=$?

  # The shipped binary's checksum changes with every Go edit, so it is normalized out of the user-data
  # golden and the property it exists for is asserted directly: the checksum the instance will verify must
  # be the checksum of the binary that was actually uploaded. Goldening the digit string instead would make
  # any change to cmd/benchharness break this suite for no behavioural reason, and a golden that breaks for
  # no reason is one that gets regenerated without being read.
  if [ -f "$out/user-data.sh" ] && [ -f "$out/benchharness" ]; then
    local embedded built
    embedded=$(grep -oE 'HARNESS_SHA="[0-9a-f]{64}"' "$out/user-data.sh" | head -1 | cut -d'"' -f2)
    built=$(sha256sum "$out/benchharness" | cut -d' ' -f1)
    if [ -n "$embedded" ] && [ "$embedded" = "$built" ]; then
      printf 'harness checksum: user-data matches the uploaded binary\n' >> "$STUB_TRANSCRIPT"
    else
      printf 'harness checksum: MISMATCH (user-data %s, binary %s)\n' "${embedded:-none}" "$built" >> "$STUB_TRANSCRIPT"
    fi
    sed -i 's/HARNESS_SHA="[0-9a-f]\{64\}"/HARNESS_SHA="<SHA>"/' "$out/user-data.sh"
  fi

  # The same property for the gateway, which hack/m5c-gpu-session.sh also builds here and ships.
  #
  # Added after its digit string landed in the goldens unnormalized, which would have broken this suite on
  # every unrelated change to cmd/gateway. What is worth pinning is that the checksum the instance will
  # verify is the checksum of the binary that was uploaded, not the value itself.
  if [ -f "$out/user-data.sh" ] && [ -f "$out/gateway" ]; then
    local gembedded gbuilt
    gembedded=$(grep -oE 'GATEWAY_SHA="[0-9a-f]{64}"' "$out/user-data.sh" | head -1 | cut -d'"' -f2)
    gbuilt=$(sha256sum "$out/gateway" | cut -d' ' -f1)
    if [ -n "$gembedded" ] && [ "$gembedded" = "$gbuilt" ]; then
      printf 'gateway checksum: user-data matches the uploaded binary\n' >> "$STUB_TRANSCRIPT"
    else
      printf 'gateway checksum: MISMATCH (user-data %s, binary %s)\n' "${gembedded:-none}" "$gbuilt" >> "$STUB_TRANSCRIPT"
    fi
    sed -i 's/GATEWAY_SHA="[0-9a-f]\{64\}"/GATEWAY_SHA="<SHA>"/' "$out/user-data.sh"
  fi

  # The same property for the other runner's binary: queuelab ships queuelabrun rather than building it on a
  # box that has no Go, and what the instance verifies must be what was uploaded.
  if [ -f "$out/user-data.sh" ] && [ -f "$out/queuelabrun" ]; then
    local rembedded rbuilt
    rembedded=$(grep -oE 'RUNNER_SHA="[0-9a-f]{64}"' "$out/user-data.sh" | head -1 | cut -d'"' -f2)
    rbuilt=$(sha256sum "$out/queuelabrun" | cut -d' ' -f1)
    if [ -n "$rembedded" ] && [ "$rembedded" = "$rbuilt" ]; then
      printf 'queuelabrun checksum: user-data matches the uploaded binary\n' >> "$STUB_TRANSCRIPT"
    else
      printf 'queuelabrun checksum: MISMATCH (user-data %s, binary %s)\n' "${rembedded:-none}" "$rbuilt" >> "$STUB_TRANSCRIPT"
    fi
    sed -i 's/RUNNER_SHA="[0-9a-f]\{64\}"/RUNNER_SHA="<SHA>"/' "$out/user-data.sh"
  fi

  # A commit hash and the checksum of an archive of it change with every commit, and neither is behaviour.
  # The goldens recorded before this normalization existed encoded the tree state of the machine that
  # recorded them, so a clean checkout failed all nine scenarios twice over -- a golden that fails for a
  # reason unrelated to what it pins is one that gets regenerated without being read.
  if [ -f "$out/user-data.sh" ]; then
    # PREFIX carries a per-run nonce, which is not behaviour and cannot be goldened.
    #
    # hack/m5c-gpu-session.sh builds RUN_ID as `basename $OUT`-`openssl rand -hex 4`, so the payload reads
    # PREFIX="run-ec9f4b39" with eight fresh hex digits every time. A golden recorded from one run disagreed
    # with the very next execution of the same scenario, which is how that suite stayed red after being
    # re-recorded. What the golden should pin is that a prefix IS rendered, not which nonce it drew.
    #
    # LADDER is deliberately NOT normalized. It is empty or a fixed list per scenario, so a change to it is a
    # change to the payload and belongs in the diff.
    # The completion marker carries the same per-run nonce, bare, and is elided ANCHORED TO ITS LINE.
    #
    # Not to the shape of eight hex digits: an earlier normalization here matched any 64 hex characters
    # and erased the engine image digest out of a log, the one string identifying what was measured.
    # `echo "$RUN_NONCE" > /tmp/DONE` is what the runner reads back to prove the evidence is this
    # launch's (hack/m5c-gpu-session.sh:836), so the value is per-run and the line it sits on is unique.
    #
    # The pilot's matrix deadline is an absolute epoch the wrapper computes at run time, so it is elided the same way.
    #
    # The comment that says this was briefly INSIDE the sed arguments, where `#` starts an argument
    # rather than a comment. `bash -n` passed it, because it is syntactically fine and semantically wrong.
    sed -i -e 's/SOURCE_SHA="[0-9a-f]\{64\}"/SOURCE_SHA="<SHA256>"/' \
           -e 's/COMMIT="[0-9a-f]\{40\}"/COMMIT="<COMMIT>"/' \
           -e 's/PREFIX="\([A-Za-z0-9_-]*\)-[0-9a-f]\{8\}"/PREFIX="\1-<NONCE>"/' \
           -e 's#echo "[0-9a-f]\{8\}" > /tmp/DONE#echo "<NONCE>" > /tmp/DONE#' \
           -e 's/^PILOT_MATRIX_DEADLINE="[0-9]\{10\}"$/PILOT_MATRIX_DEADLINE="<EPOCH>"/' \
           -e 's/^PILOT_BACKSTOP_EPOCH="[0-9]\{10\}"$/PILOT_BACKSTOP_EPOCH="<EPOCH>"/' \
           "$out/user-data.sh"
  fi

  # What the script SAID is part of the golden, not only what it called and what it returned.
  #
  # Without this, replacing the results check `[ -s ]` with `[ -f ]` -- accepting an empty results file
  # as a result -- produced no diff at all: the run still exited non-zero, because the reading printer
  # then died on the empty file instead. Same exit status, completely different meaning, and the run
  # would have printed a table from nothing on any input that merely parsed. An exit code is a very
  # coarse description of what a script did.
  #
  # Volatile substrings are replaced so two runs of one scenario agree.
  # The shipped binary's checksum is elided here for the third and last time: it is in the user-data, in
  # the upload line, and in what the runner prints. It changes with every Go edit and is not behaviour, and
  # the property it stands for -- that the checksum the instance verifies is the checksum of the binary
  # that was uploaded -- is asserted directly above and stays in the golden.
  #
  # Anchored to the line that carries it, NOT to the shape of a hex digest. The first version matched any
  # 64 hex characters and erased the engine image digest out of the microtest's messages, which is the one
  # string in that log identifying what was measured. The other suite failed immediately, which is the
  # harness catching an over-broad normalization in itself.
  # The per-run nonce is not behaviour, and it reaches the messages as well as the payload.
  # Go's module-download progress is a fact about this machine's cache, not about the runner's behaviour.
  #
  # The runners build their binaries here, and `go build` writes `go: downloading <module> <version>` to
  # stderr for every module it has to fetch. A warm cache prints none of them; a cold one -- a fresh CI
  # runner, or GOMODCACHE pointed somewhere empty -- printed 54 lines into the transcript and failed three
  # suites' `pilot` on additions alone, with nothing removed. That is the golden depending on the machine.
  #
  # Anchored to `^go: downloading `, not to `go:`, because the same chain once matched any 64 hex characters
  # and erased the engine image digest. A real build failure says `go: cannot find module` or `go: <pkg>:
  # ...`, and those must still reach the transcript -- a session whose build broke is behaviour.
  grep -v '^go: downloading ' "$work/stdout.txt" > "$work/stdout.clean" || true
  grep -v '^go: downloading ' "$work/stderr.txt" > "$work/stderr.clean" || true
  sed -e "s#$out#<OUT>#g" \
      -e "s#run-[0-9a-f]\{8\}#run-<NONCE>#g" \
      -e "s#this launch's nonce is '[0-9a-f]\{8\}'#this launch's nonce is '<NONCE>'#g" \
      -e "s#this run's nonce is '[0-9a-f]\{8\}'#this run's nonce is '<NONCE>'#g" \
      -e "s#reconciling the launch token [A-Za-z0-9]*-[0-9a-f]\{8,\}-#reconciling the launch token <TOKEN>-#g" \
      -e "s#UNRESOLVED for token [A-Za-z0-9]*-[0-9a-f]\{8,\}-#UNRESOLVED for token <TOKEN>-#g" \
      -e "s#Values=\([A-Za-z0-9]*\)-[0-9a-f]\{8,\}-#Values=\1-<RUN>-#g" \
      -e "s#Key=study-deadline,Value=[0-9T:-]*Z#Key=study-deadline,Value=<DEADLINE>#g" \
      -e "s#${TMPDIR:-/tmp}/tmp\.[A-Za-z0-9]*#<TMP>#g" \
      -e "s#/tmp/tmp\.[A-Za-z0-9]*#<TMP>#g" \
      -e "s#harness sha256 [0-9a-f]\{64\}#harness sha256 <SHA256>#g" \
      -e "s#^== queuelabrun .*, sha256 [0-9a-f]\{12\}\$#== queuelabrun <SIZE>, sha256 <SHA12>#" \
      -e "s#^==   gateway [0-9a-f]\{12\}, benchharness [0-9a-f]\{12\}\$#==   gateway <SHA12>, benchharness <SHA12>#" \
      -e "s#^== source [0-9a-f]\{40\}.*#== source <COMMIT> <TREE STATE>#" \
      "$work/stdout.clean" "$work/stderr.clean" > "$work/messages.txt"

  # The transcript alone would hide a script that recorded every AWS call correctly and then exited
  # non-zero, or one that stopped writing its run directory. Both are behaviour.
  {
    # Repeating poll cycles are folded to one copy plus a count, so a 120-poll timeout is readable in
    # a diff without losing the count itself.
    # The nonce is elided from the CALLS too, which is where it actually sat.
    #
    # Normalizing user-data.sh alone left `s3://stub-bucket/run-ee4ef574/src/source.tgz` against
    # `run-4b77cdbb` on the next run, so the suite failed twice with the same COUNT and I read that as
    # determinism restored. Two runs failing identically for different nonces is not two runs agreeing.
    # The pilot's study-deadline tag is a wall-clock time, and it sits in the launch call.
    sed -e "s#run-[0-9a-f]\{8\}#run-<NONCE>#g" \
        -e "s#Key=study-deadline,Value=[0-9T:-]*Z#Key=study-deadline,Value=<DEADLINE>#g" "$STUB_TRANSCRIPT" \
      | python3 "$ROOT/$HERE/collapse.py"
    # A retry under one client token must repeat its request exactly, deadline included, or EC2 answers
    # IdempotentParameterMismatch instead of returning the instance it made. The deadline is normalised away above, so
    # the comparison is made here on the raw transcript, and a line is printed only when it fails (bare codex review of
    # the r5 fixes).
    awk '/ run-instances / { tok = ""; tags = ""
        for (i = 1; i < NF; i++) { if ($i == "--client-token") tok = $(i + 1); if ($i == "--tag-specifications") tags = $(i + 1) }
        if (tok != "") { if ((tok in seen) && seen[tok] != tags) print "idempotency: MISMATCH, tags changed under one client token"; seen[tok] = tags } }' \
      "$STUB_TRANSCRIPT"
    printf -- '--- exit %s\n' "$rc"
    printf -- '--- messages\n'
    cat "$work/messages.txt"
    printf -- '--- files\n'
    ( cd "$out" && find . -type f | LC_ALL=C sort )
  } > "$work/actual.txt"

  local golden="$GOLDEN/$name.txt"
  if [ "$UPDATE" = "1" ]; then
    cp "$work/actual.txt" "$golden"
    printf 'RECORDED %s\n' "$name"
  elif [ ! -f "$golden" ]; then
    printf 'FAIL     %s (no golden; run with --update to record)\n' "$name"
    fail=$((fail + 1))
  elif diff -u "$golden" "$work/actual.txt" > "$work/diff.txt"; then
    printf 'ok       %s\n' "$name"
    pass=$((pass + 1))
  else
    printf 'FAIL     %s\n' "$name"
    sed -n '1,60p' "$work/diff.txt"
    fail=$((fail + 1))
  fi

  # The generated user-data is goldened separately, because it is the one artifact whose exact bytes
  # reach the instance, and because the transcript deliberately reduces it to a placeholder path.
  #
  # One file for every scenario, not one per scenario: the remote workload does not depend on which
  # zone answered or whether the bucket already existed, so eight copies would only mean eight places
  # for a real change to hide in a diff nobody reads.
  #
  # Except when a scenario changes the workload ON PURPOSE. The idling study renders a different STUDY into
  # the user-data, and under one shared golden that is indistinguishable from a regression: the suite failed
  # with "user-data changed" and the change was the thing being tested. A scenario that produces different
  # bytes gets its own file, named after it, and every scenario that does not keeps sharing one -- so the
  # property the comment above describes survives for the scenarios it was written about.
  if [ -f "$out/user-data.sh" ]; then
    local udg="$GOLDEN/user-data.sh"
    if [ -f "$GOLDEN/user-data-$name.sh" ]; then
      udg="$GOLDEN/user-data-$name.sh"
    fi
    if [ "$UPDATE" = "1" ]; then
      # A scenario whose user-data differs from the shared golden records its own, and one that matches does
      # not -- so a scenario stops having a private golden the moment it stops needing one.
      #
      # THE FIRST SCENARIO OF AN UPDATE REFRESHES THE SHARED GOLDEN instead, and that exception is what makes
      # the rule work. Without it, a change to the runner leaves the shared golden stale, every scenario then
      # differs from it, and every scenario gets a private copy -- seven near-identical files plus an orphan
      # nothing reads. That happened twice while this suite was being written, and both times the stale file
      # was the one an operator would have opened to check the payload.
      if [ "$udg" = "$GOLDEN/user-data.sh" ] && [ -f "$udg" ] \
         && ! diff -q "$udg" "$out/user-data.sh" >/dev/null; then
        if [ "$ud_shared_refreshed" = "0" ]; then
          ud_shared_refreshed=1
          rm -f "$GOLDEN"/user-data-*.sh
        else
          udg="$GOLDEN/user-data-$name.sh"
        fi
      fi
      cp "$out/user-data.sh" "$udg"
    elif [ ! -f "$udg" ]; then
      # Absent is not "nothing to compare". Deleting the golden used to turn this check off without
      # saying so, which is the difference between a check that passed and a check that did not run.
      printf 'FAIL     %s (no user-data golden; run with --update to record)\n' "$name"
      fail=$((fail + 1))
    elif ! diff -u "$udg" "$out/user-data.sh" > "$work/ud.diff"; then
      printf 'FAIL     %s (user-data changed)\n' "$name"
      sed -n '1,40p' "$work/ud.diff"
      fail=$((fail + 1))
    fi
  fi

  rm -rf "$work"
}

# --- the scenarios ---------------------------------------------------------------------------------
#
# One set per runner. Selected by suite rather than run unconditionally, because the scenarios encode what
# a particular runner does: pointing TARGET at something else and running the microtest's scenarios against
# it would compare a runner to another runner's expectations and call the difference a regression.

scenarios_microtest() {
# The approval is absent: the runner refuses and the transcript holds no call, which is the whole scenario.
STUB_NO_CONFIRM=1 run_scenario no-confirmation bash "$TARGET"

# Nothing exists yet: the bucket and the instance profile are both created on the way through.
STUB_BUCKET_EXISTS=0 STUB_PROFILE_EXISTS=0 STUB_DONE_AFTER=2 \
  STUB_PRESENT_KEYS="results.json log.txt stderr.txt" \
  run_scenario fresh bash "$TARGET"

# The steady state after the first run: both already exist, so neither is touched.
STUB_BUCKET_EXISTS=1 STUB_PROFILE_EXISTS=1 STUB_DONE_AFTER=2 \
  STUB_PRESENT_KEYS="results.json log.txt stderr.txt" \
  run_scenario existing bash "$TARGET"

# Spot has no capacity in the first zone. "No capacity right now" is a normal answer, not a fault, and
# the run has to continue into the next zone rather than abort.
STUB_BUCKET_EXISTS=1 STUB_PROFILE_EXISTS=1 STUB_DONE_AFTER=2 \
  STUB_LAUNCH_FAIL_ZONES="ap-northeast-2a" STUB_PRESENT_KEYS="results.json log.txt stderr.txt" \
  run_scenario zone-retry bash "$TARGET"

# The terminate call is refused, the way it is when credentials lapse mid-run.
#
# spot_terminate used to end in `>/dev/null 2>&1 || true`, so this scenario would have printed "terminating
# i-0stub" and said nothing else while the instance went on billing. That happened on 2026-09-08 with a real
# instance. The golden transcript is what makes the fix's failure branch executed rather than asserted.
STUB_BUCKET_EXISTS=1 STUB_PROFILE_EXISTS=1 STUB_DONE_AFTER=2 \
  STUB_TERMINATE_FAILS=1 STUB_PRESENT_KEYS="results.json log.txt stderr.txt" \
  run_scenario terminate-refused bash "$TARGET"

# The terminate call is ACCEPTED and the instance keeps running.
#
# This is the case the refusal above does not cover, and the expensive one: the API took the
# request, the old code returned 0 on that alone, and an instance that never went away was
# reported as terminated. The polling that now follows an accepted call is only honest if this
# path is executed.
STUB_BUCKET_EXISTS=1 STUB_PROFILE_EXISTS=1 STUB_DONE_AFTER=2 \
  STUB_TERMINATE_LINGERS=1 SPOT_TERMINATE_TRIES=12 STUB_PRESENT_KEYS="results.json log.txt stderr.txt" \
  run_scenario terminate-accepted-but-still-running bash "$TARGET"

# The instance is accepted, passes through `shutting-down`, and only then reaches `terminated`.
#
# This is the normal shape of a real terminate, and nothing executed it. `shutting-down` stopped counting
# as done -- because an instance in that state is still on the bill -- and no scenario turned the stub's
# STUB_SHUTTING_DOWN_FOR knob on, so reverting that change left all four suites green. A distinction the
# tests cannot see is a distinction the next edit will quietly remove.
STUB_BUCKET_EXISTS=1 STUB_PROFILE_EXISTS=1 STUB_DONE_AFTER=2 \
  STUB_SHUTTING_DOWN_FOR=3 SPOT_TERMINATE_TRIES=12 STUB_PRESENT_KEYS="results.json log.txt stderr.txt" \
  run_scenario terminate-shuts-down-then-terminated bash "$TARGET"

# The credentials lapse in the MIDDLE of the termination poll, so the state can no longer be asked for.
#
# The stub grew STUB_STATE_UNKNOWN_AFTER to make this reachable -- "makes every read from the Nth onwards
# fail the way an expired token does" -- and then no scenario set it. That left the harness guarding the
# money-spending scripts with a dead path exactly where the money is: an instance whose state nobody can
# read is the one case where "not terminated" and "could not ask" must not be reported as the same thing.
STUB_BUCKET_EXISTS=1 STUB_PROFILE_EXISTS=1 STUB_DONE_AFTER=2 \
  STUB_TERMINATE_LINGERS=1 STUB_STATE_UNKNOWN_AFTER=2 SPOT_TERMINATE_TRIES=12 \
  STUB_PRESENT_KEYS="results.json log.txt stderr.txt" \
  run_scenario terminate-then-state-unreadable bash "$TARGET"

# No zone will take it. This must fail loudly and must not leave an instance behind.
STUB_BUCKET_EXISTS=1 STUB_PROFILE_EXISTS=1 \
  STUB_LAUNCH_FAIL_ZONES="ap-northeast-2a ap-northeast-2c" \
  run_scenario all-zones-fail bash "$TARGET"

# One of the zones offers the instance type but has no default public subnet, so it is skipped.
STUB_BUCKET_EXISTS=1 STUB_PROFILE_EXISTS=1 STUB_DONE_AFTER=2 \
  STUB_NO_SUBNET_ZONES="ap-northeast-2a" STUB_PRESENT_KEYS="results.json log.txt stderr.txt" \
  run_scenario no-subnet-in-zone bash "$TARGET"

# The instance dies before it writes its completion marker -- a reclaimed Spot node.
# Only the log made it up, via the remote trap. There are no results to download, and a harness that
# invented some would report a dead instance as a completed run.
STUB_BUCKET_EXISTS=1 STUB_PROFILE_EXISTS=1 STUB_DONE_AFTER=-1 STUB_TERMINATED_AFTER=2 \
  STUB_PRESENT_KEYS="log.txt" \
  run_scenario instance-died bash "$TARGET"

# The marker arrives but the results file is empty. The run produced nothing and must say so.
STUB_BUCKET_EXISTS=1 STUB_PROFILE_EXISTS=1 STUB_DONE_AFTER=2 STUB_RESULTS_EMPTY=1 \
  STUB_PRESENT_KEYS="results.json log.txt stderr.txt" \
  run_scenario empty-results bash "$TARGET"

# The marker never arrives and the instance stays up: the poll loop runs to exhaustion.
#
# Added because none of the other scenarios reaches the end of the loop, so its length was untested --
# replacing 120 attempts with 2 left every transcript identical while killing a real run that was still
# pulling fifteen gigabytes of weights.
STUB_BUCKET_EXISTS=1 STUB_PROFILE_EXISTS=1 STUB_DONE_AFTER=-1 \
  STUB_PRESENT_KEYS="log.txt" \
  run_scenario poll-exhausted bash "$TARGET"

# THE ONE THAT MATTERS: the completion marker is already in the bucket from a PREVIOUS run.
#
# The results bucket keeps objects for 30 days and the keys are fixed at the root, so a second run of
# this script finds the first run's DONE on its first poll. Whatever this scenario records is what the
# script does today; it is pinned here so that fixing it is a visible, deliberate diff.
STUB_BUCKET_EXISTS=1 STUB_PROFILE_EXISTS=1 STUB_DONE_PRESENT_AT_START=1 \
  run_scenario stale-done bash "$TARGET"

  # AWS accepted the launch and the answer never came back.
  #
  # The runner used to clear IID and try the next zone, so an instance it already owned kept billing while a
  # second one was bought, and cleanup terminated the one id it had -- which was not the first. The retry now
  # reuses the token, and EC2's zonal idempotency hands back the same instance rather than making another.
  STUB_BUCKET_EXISTS=1 STUB_PROFILE_EXISTS=1 STUB_DONE_AFTER=2 \
    STUB_LAUNCH_ACCEPTED_BUT_SILENT_ZONES="ap-northeast-2a" STUB_SILENT_ZONE_RECOVERS_AFTER=2 \
    run_scenario launch-accepted-but-answer-lost bash "$TARGET"

  # The same, and the answer is lost every time: retries are exhausted, so the run must reconcile the token
  # and stop rather than move on. Zero launches in the second zone is the assertion.
  STUB_BUCKET_EXISTS=1 STUB_PROFILE_EXISTS=1 \
    STUB_LAUNCH_ACCEPTED_BUT_SILENT_ZONES="ap-northeast-2a ap-northeast-2c" \
    run_scenario launch-answer-lost-every-time bash "$TARGET"

  # Refused as a duplicate of an earlier request under the same token, with that request's instance there to
  # be found. AWS answers IdempotentParameterMismatch only after a request under this token SUCCEEDED, so it
  # is evidence an instance exists: one token-scoped describe, one terminate, and no second zone.
  STUB_BUCKET_EXISTS=1 STUB_PROFILE_EXISTS=1 \
    STUB_LAUNCH_FAIL_ZONES="ap-northeast-2a" STUB_LAUNCH_FAILURE=idempotent-mismatch \
    STUB_MISMATCH_LEAVES_INSTANCE=1 \
    run_scenario launch-refused-as-a-duplicate-token bash "$TARGET"
# The marker is there and its body is not this run's nonce.
#
# The prefix now carries a nonce, so this cannot be an earlier run's marker by accident.
# It is pinned because the comparison is the only thing that says whose records sit under the prefix.
STUB_BUCKET_EXISTS=1 STUB_PROFILE_EXISTS=1 STUB_DONE_AFTER=2 STUB_DONE_NONCE=deadbeef \
  STUB_PRESENT_KEYS="results.json log.txt stderr.txt" \
  run_scenario done-marker-wrong-nonce bash "$TARGET"

# The run directory already holds a file, as it does when a name is typed twice.
# The runner used to go on, find the earlier run's marker and collect that run's results as its own.
STUB_BUCKET_EXISTS=1 STUB_PROFILE_EXISTS=1 STUB_OUT_HOLDS=results.json \
  run_scenario reused-out bash "$TARGET"
}

scenarios_price_of_protection() {
  # The approval is absent: the runner refuses and the transcript holds no call, which is the whole scenario.
  STUB_NO_CONFIRM=1 run_scenario no-confirmation bash "$TARGET"

  # The pilot's four arms, everything present, results returned.
  STUB_BUCKET_EXISTS=1 STUB_PROFILE_EXISTS=1 STUB_DONE_AFTER=2 \
    STUB_PRESENT_KEYS="evidence.tgz run.json log.txt stderr.txt" \
    run_scenario pilot bash "$TARGET"

  # First run in a fresh account: bucket and profile are created, and the profile must carry GetObject
  # because this runner's instance downloads the binary it was sent.
  STUB_BUCKET_EXISTS=0 STUB_PROFILE_EXISTS=0 STUB_DONE_AFTER=2 \
    STUB_PRESENT_KEYS="evidence.tgz run.json log.txt stderr.txt" \
    run_scenario fresh bash "$TARGET"

  # Spot has no capacity in the first zone.
  STUB_BUCKET_EXISTS=1 STUB_PROFILE_EXISTS=1 STUB_DONE_AFTER=2 \
    STUB_LAUNCH_FAIL_ZONES="ap-northeast-2a" \
    STUB_PRESENT_KEYS="evidence.tgz run.json log.txt stderr.txt" \
    run_scenario zone-retry bash "$TARGET"

  # The instance dies before finishing. Only the log made it up, so there is no archive to unpack and the
  # run must refuse rather than report on an empty directory.
  STUB_BUCKET_EXISTS=1 STUB_PROFILE_EXISTS=1 STUB_DONE_AFTER=-1 STUB_TERMINATED_AFTER=2 \
    STUB_PRESENT_KEYS="log.txt" \
    run_scenario instance-died bash "$TARGET"

  # The marker never arrives and the instance stays up: the poll runs to exhaustion.
  STUB_BUCKET_EXISTS=1 STUB_PROFILE_EXISTS=1 STUB_DONE_AFTER=-1 \
    STUB_PRESENT_KEYS="log.txt" \
    run_scenario poll-exhausted bash "$TARGET"

  # The marker arrives but the archive is empty: the instance said it finished and sent nothing usable.
  STUB_BUCKET_EXISTS=1 STUB_PROFILE_EXISTS=1 STUB_DONE_AFTER=2 STUB_EMPTY_ARCHIVE=1 \
    STUB_PRESENT_KEYS="evidence.tgz run.json log.txt stderr.txt" \
    run_scenario empty-archive bash "$TARGET"

  # A previous run's marker sits at the bucket root. This runner scopes its keys, so it must not see it.
  STUB_BUCKET_EXISTS=1 STUB_PROFILE_EXISTS=1 STUB_DONE_PRESENT_AT_START=1 \
    STUB_PRESENT_KEYS="log.txt" \
    run_scenario stale-done bash "$TARGET"

  # The terminate call is ACCEPTED and the instance keeps running.
  #
  # This wrapper gained the `exit 1` it performs when termination cannot be confirmed, and no
  # scenario here reached it. A gate whose failure path nothing executes is a gate on paper.
  # The keys are the ones THIS runner downloads, so the scenario fails for the reason it is named for.
  #
  # With only log.txt it stopped at "no evidence archive was written" before it ever reached the terminate
  # path, so deleting the wrapper's `exit 1` would not have changed this golden by a byte -- the gate the
  # scenario exists to pin was pinned by nothing. REQUIRE_CLEAN_TREE is gone because this wrapper never
  # read it; only m5c and queuelab have that variable.
  STUB_BUCKET_EXISTS=1 STUB_PROFILE_EXISTS=1 STUB_DONE_AFTER=2 STUB_TERMINATE_LINGERS=1 \
    SPOT_TERMINATE_TRIES=12 STUB_PRESENT_KEYS="evidence.tgz run.json log.txt stderr.txt" \
    run_scenario terminate-accepted-but-still-running bash "$TARGET"

  # AWS accepted the launch and the answer never came back.
  #
  # The runner used to clear IID and try the next zone, so an instance it already owned kept billing while a
  # second one was bought, and cleanup terminated the one id it had -- which was not the first. The retry now
  # reuses the token, and EC2's zonal idempotency hands back the same instance rather than making another.
  STUB_BUCKET_EXISTS=1 STUB_PROFILE_EXISTS=1 STUB_DONE_AFTER=2 \
    STUB_LAUNCH_ACCEPTED_BUT_SILENT_ZONES="ap-northeast-2a" STUB_SILENT_ZONE_RECOVERS_AFTER=2 \
    STUB_PRESENT_KEYS="evidence.tgz run.json log.txt stderr.txt" \
    run_scenario launch-accepted-but-answer-lost bash "$TARGET"

  # The same, and the answer is lost every time.
  #
  # The half that costs money: retries are exhausted, so the run must reconcile the token and stop rather than
  # move on. Zero launches in the second zone is the assertion.
  STUB_BUCKET_EXISTS=1 STUB_PROFILE_EXISTS=1 \
    STUB_LAUNCH_ACCEPTED_BUT_SILENT_ZONES="ap-northeast-2a ap-northeast-2c" \
    STUB_PRESENT_KEYS="log.txt" \
    run_scenario launch-answer-lost-every-time bash "$TARGET"

  # Refused as a duplicate of an earlier request under the same token, with that request's instance there to
  # be found. AWS answers IdempotentParameterMismatch only after a request under this token SUCCEEDED, so it
  # is evidence an instance exists: one token-scoped describe, one terminate, and no second zone.
  STUB_BUCKET_EXISTS=1 STUB_PROFILE_EXISTS=1 \
    STUB_LAUNCH_FAIL_ZONES="ap-northeast-2a" STUB_LAUNCH_FAILURE=idempotent-mismatch \
    STUB_MISMATCH_LEAVES_INSTANCE=1 \
    STUB_PRESENT_KEYS="log.txt" \
    run_scenario launch-refused-as-a-duplicate-token bash "$TARGET"
  # The marker is there and its body is not this run's nonce.
  #
  # The prefix now carries a nonce, so this cannot be an earlier run's marker by accident.
  # It is pinned because the comparison is the only thing that says whose records sit under the prefix.
  STUB_BUCKET_EXISTS=1 STUB_PROFILE_EXISTS=1 STUB_DONE_AFTER=2 STUB_DONE_NONCE=deadbeef \
    STUB_PRESENT_KEYS="evidence.tgz run.json log.txt stderr.txt" \
    run_scenario done-marker-wrong-nonce bash "$TARGET"

  # The run directory already holds a file, as it does when a name is typed twice.
  # The runner used to go on, find the earlier run's marker and collect that run's results as its own.
  STUB_BUCKET_EXISTS=1 STUB_PROFILE_EXISTS=1 STUB_OUT_HOLDS=results.json \
    run_scenario reused-out bash "$TARGET"
}

scenarios_m5c_gpu_session() {
  # The archive this runner unpacks holds one raw file per arm, and the session refuses a run whose arms did
  # not all come back. The stub is told which arms to produce so that it makes what the instance makes.
  export STUB_EVIDENCE_ARMS="R1 shared timeSlicing mps"
  # The commit the session will ship, so its evidence-identity check has something that matches.
  STUB_COMMIT=$(git -C "$ROOT" rev-parse HEAD); export STUB_COMMIT

  # The purchase purpose, exported ONCE rather than repeated on every scenario.
  #
  # REPS is per-scenario because `no-reps` captures its refusal and every other scenario has to carry it.
  # PURPOSE is the same kind of mandatory variable, but there are nineteen scenarios here and exactly one is
  # about the refusal -- so it is exported and that one CLEARS it. Same coverage, eighteen fewer places to
  # forget it, and the refusal is still exercised rather than assumed.
  export PURPOSE=new-measurement
  export HYPOTHESIS="characterization run: no question is asked of a card"
  export STOPPING_RULE="the stubs answer immediately and nothing is rented"

  # This runner rents ONE card and builds a kind cluster on it, so its scenarios are about the lifecycle
  # around that: what it refuses before spending, and what it does when the instance does not come back.
  #
  # REPS is set on every scenario because the runner refuses without it -- a pilot is one repetition and a
  # confirmatory run is three, and neither is a thing to arrive at by forgetting a variable. The refusal
  # itself is the first scenario, because it is the only guard that runs before AWS is touched at all.
  run_scenario no-reps bash "$TARGET"

  # The purchase-purpose refusal, which runs after REPS and before AWS is touched.
  #
  # It is the guard the 2026-10-02 registration asked for and nothing implemented: a purchase has to declare
  # a reproduction attempt or a new measurement, and the run that spent $2.16 under a name it did not match
  # would have been stopped here.
  REPS=1 PURPOSE= run_scenario no-purpose bash "$TARGET"

  # The approval is absent: the runner refuses and the transcript holds no call, which is the whole scenario.
  # REPS and the purpose are given, because their refusals stand before this one and would answer instead.
  REPS=1 REQUIRE_CLEAN_TREE=0 STUB_NO_CONFIRM=1 run_scenario no-confirmation bash "$TARGET"

  # The provenance guard, made to fire rather than assumed to. A probe file makes the tree dirty and is
  # removed whatever happens; without it this scenario means nothing on a clean checkout.
  local probe="$ROOT/.characterize-dirty-probe"
  printf 'written by the characterization harness to make the tree dirty on purpose\n' > "$probe"
  REPS=1 STUB_BUCKET_EXISTS=1 STUB_PROFILE_EXISTS=1 \
    run_scenario dirty-tree bash "$TARGET"
  rm -f "$probe"

  # The pilot: one repetition of every arm, everything present, evidence comes back.
  REPS=1 REQUIRE_CLEAN_TREE=0 STUB_BUCKET_EXISTS=1 STUB_PROFILE_EXISTS=1 STUB_DONE_AFTER=2 \
    STUB_PRESENT_KEYS="evidence.tgz log.txt commit.txt nodes.txt preflight-nvidia-smi.csv preflight-node-cards.txt" \
    run_scenario pilot bash "$TARGET"

  # The instrument-validation study end to end: no load variable reaches the instance, and every arm comes back.
  #
  # The plan check calls the matrix directly, so it never saw this script's load defaults; a RATE of 9.85
  # written into user-data would have been refused by the matrix on the paid instance. Pinned here, where the
  # user-data the instance would receive is recorded.
  REPS=1 REQUIRE_CLEAN_TREE=0 STUB_BUCKET_EXISTS=1 STUB_PROFILE_EXISTS=1 STUB_DONE_AFTER=2 \
    STUDY=instrument-validation-2026-10-05 \
    ARMS="serial-log serial-nolog burst-log burst-nolog stagger-log stagger-nolog serial-async burst-async stagger-async" \
    STUB_EVIDENCE_ARMS="serial-log serial-nolog burst-log burst-nolog stagger-log stagger-nolog serial-async burst-async stagger-async" \
    STUB_PRESENT_KEYS="evidence.tgz log.txt commit.txt nodes.txt preflight-nvidia-smi.csv preflight-node-cards.txt" \
    run_scenario instrument-validation bash "$TARGET"

  # The prospective-admission pilot's stage A: its rates and stage reach the instance, and no RATE or ARMS does.
  # The matrix on the instance refuses a weighted RATE or a caller's ARMS beside the pilot, so a default leaking
  # into user-data would be refused only after the card was rented.
  REPS=3 REQUIRE_CLEAN_TREE=0 STUB_BUCKET_EXISTS=1 STUB_PROFILE_EXISTS=1 STUB_DONE_AFTER=2 \
    STUDY=prospective-pilot-2026-10-08 PILOT_STAGE=A PREMIUM_RATE=9.25 PILOT_NOISY_RATE=0.5 SEEDS="11 12 13" \
    PREMIUM_PROMPT_CHARS=200 NOISY_PROMPT_CHARS=40000 REQUEST_TIMEOUT_MS=30000 PREMIUM_OUTPUT_TOKENS=64 NOISY_OUTPUT_TOKENS=16 \
    STUB_EVIDENCE_ARMS="R1 off prospective" STUB_EVIDENCE_REPS=3 STUB_EVIDENCE_RECORDS=1 \
    STUB_PRESENT_KEYS="evidence.tgz log.txt commit.txt nodes.txt preflight-nvidia-smi.csv preflight-node-cards.txt matrix-returned.txt" \
    run_scenario prospective-pilot-stage-a bash "$TARGET"

  # The pilot's strict credential check: with no exportable expiry, the only cache entry names just an account, which
  # another session takes and the pilot refuses (design page, build item 13).
  REPS=3 REQUIRE_CLEAN_TREE=0 STUB_BUCKET_EXISTS=1 STUB_PROFILE_EXISTS=1 STUB_CREDENTIALS_EXPIRE_IN_MIN= \
    STUDY=prospective-pilot-2026-10-08 PILOT_STAGE=A PREMIUM_RATE=9.25 PILOT_NOISY_RATE=0.5 SEEDS="11 12 13" \
    PREMIUM_PROMPT_CHARS=200 NOISY_PROMPT_CHARS=40000 REQUEST_TIMEOUT_MS=30000 PREMIUM_OUTPUT_TOKENS=64 NOISY_OUTPUT_TOKENS=16 \
    run_scenario prospective-pilot-account-only-credential bash "$TARGET"

  # The admission diagnostic's stage D: its own study, its five arms, R1 once, and its 4 h 14 m limits.
  REPS=3 REQUIRE_CLEAN_TREE=0 STUB_BUCKET_EXISTS=1 STUB_PROFILE_EXISTS=1 STUB_DONE_AFTER=2 \
    STUDY=admission-diagnostic-2026-10-10 PILOT_STAGE=D PREMIUM_RATE=9.25 PILOT_NOISY_RATE=0.5 SEEDS="851 852 853" \
    PREMIUM_PROMPT_CHARS=200 NOISY_PROMPT_CHARS=40000 REQUEST_TIMEOUT_MS=30000 PREMIUM_OUTPUT_TOKENS=64 NOISY_OUTPUT_TOKENS=16 \
    STUB_EVIDENCE_ARMS="R1 off hold cap hold-cap" STUB_EVIDENCE_REPS=3 STUB_EVIDENCE_R1_ONCE=1 STUB_EVIDENCE_RECORDS=1 \
    STUB_PRESENT_KEYS="evidence.tgz log.txt commit.txt nodes.txt preflight-nvidia-smi.csv preflight-node-cards.txt matrix-returned.txt" \
    run_scenario admission-diagnostic-stage-d bash "$TARGET"

  # v26's stage E: its own study, R1 and six arms in three blocks, its frozen seeds, and its 6 h 9 m limits.
  REPS=3 REQUIRE_CLEAN_TREE=0 STUB_BUCKET_EXISTS=1 STUB_PROFILE_EXISTS=1 STUB_DONE_AFTER=2 \
    STUDY=admission-frontier-2026-10-10 PILOT_STAGE=E PREMIUM_RATE=9.25 PILOT_NOISY_RATE=0.5 SEEDS="861 862 863" \
    PREMIUM_PROMPT_CHARS=200 NOISY_PROMPT_CHARS=40000 REQUEST_TIMEOUT_MS=30000 PREMIUM_OUTPUT_TOKENS=64 NOISY_OUTPUT_TOKENS=16 \
    STUB_EVIDENCE_ARMS="R1 off hold-cap fixed-1.62 fixed-1.66 fixed-1.70 fixed-1.74" STUB_EVIDENCE_REPS=3 STUB_EVIDENCE_R1_ONCE=1 STUB_EVIDENCE_RECORDS=1 \
    STUB_PRESENT_KEYS="evidence.tgz log.txt commit.txt nodes.txt preflight-nvidia-smi.csv preflight-node-cards.txt matrix-returned.txt" \
    run_scenario admission-frontier-stage-e bash "$TARGET"

  # Stage E whose instance stays shutting-down past the first terminate-first call: the evidence is still downloaded
  # and judged, and the termination confirmed by a second bounded call (v26's result, apparatus note).
  REPS=3 REQUIRE_CLEAN_TREE=0 STUB_BUCKET_EXISTS=1 STUB_PROFILE_EXISTS=1 STUB_DONE_AFTER=2 STUB_SHUTTING_DOWN_FOR=70 \
    STUDY=admission-frontier-2026-10-10 PILOT_STAGE=E PREMIUM_RATE=9.25 PILOT_NOISY_RATE=0.5 SEEDS="861 862 863" \
    PREMIUM_PROMPT_CHARS=200 NOISY_PROMPT_CHARS=40000 REQUEST_TIMEOUT_MS=30000 PREMIUM_OUTPUT_TOKENS=64 NOISY_OUTPUT_TOKENS=16 \
    STUB_EVIDENCE_ARMS="R1 off hold-cap fixed-1.62 fixed-1.66 fixed-1.70 fixed-1.74" STUB_EVIDENCE_REPS=3 STUB_EVIDENCE_R1_ONCE=1 STUB_EVIDENCE_RECORDS=1 \
    STUB_PRESENT_KEYS="evidence.tgz log.txt commit.txt nodes.txt preflight-nvidia-smi.csv preflight-node-cards.txt matrix-returned.txt" \
    run_scenario admission-frontier-slow-termination bash "$TARGET"

  # v27's calibration stage F: its own study, one block, R1 and six arms at three lengths, and its 2 h 19 m limits.
  REPS=1 REQUIRE_CLEAN_TREE=0 STUB_BUCKET_EXISTS=1 STUB_PROFILE_EXISTS=1 STUB_DONE_AFTER=2 \
    STUDY=admission-length-calibration-2026-10-10 PILOT_STAGE=F PREMIUM_RATE=9.25 PILOT_NOISY_RATE=0.5 SEEDS=871 \
    PREMIUM_PROMPT_CHARS=200 NOISY_PROMPT_CHARS=40000 REQUEST_TIMEOUT_MS=30000 PREMIUM_OUTPUT_TOKENS=64 NOISY_OUTPUT_TOKENS=16 \
    STUB_EVIDENCE_ARMS="R1 off-short off-ref off-long hold-cap-short hold-cap-ref hold-cap-long" STUB_EVIDENCE_REPS=1 STUB_EVIDENCE_R1_ONCE=1 STUB_EVIDENCE_RECORDS=1 \
    STUB_PRESENT_KEYS="evidence.tgz log.txt commit.txt nodes.txt preflight-nvidia-smi.csv preflight-node-cards.txt matrix-returned.txt" \
    run_scenario length-calibration-stage-f bash "$TARGET"

  # C3's calibration stage G: stage F's cells and limits under its own study, seed 891 and the contender at 0.375/s.
  REPS=1 REQUIRE_CLEAN_TREE=0 STUB_BUCKET_EXISTS=1 STUB_PROFILE_EXISTS=1 STUB_DONE_AFTER=2 \
    STUDY=admission-headroom-calibration-2026-10-24 PILOT_STAGE=G PREMIUM_RATE=9.25 PILOT_NOISY_RATE=0.375 SEEDS=891 \
    PREMIUM_PROMPT_CHARS=200 NOISY_PROMPT_CHARS=40000 REQUEST_TIMEOUT_MS=30000 PREMIUM_OUTPUT_TOKENS=64 NOISY_OUTPUT_TOKENS=16 \
    STUB_EVIDENCE_ARMS="R1 off-short off-ref off-long hold-cap-short hold-cap-ref hold-cap-long" STUB_EVIDENCE_REPS=1 STUB_EVIDENCE_R1_ONCE=1 STUB_EVIDENCE_RECORDS=1 \
    STUB_PRESENT_KEYS="evidence.tgz log.txt commit.txt nodes.txt preflight-nvidia-smi.csv preflight-node-cards.txt matrix-returned.txt" \
    run_scenario headroom-calibration-stage-g bash "$TARGET"

  # Stage G at v27's contender rate: refused by name before anything is rented.
  REPS=1 REQUIRE_CLEAN_TREE=0 \
    STUDY=admission-headroom-calibration-2026-10-24 PILOT_STAGE=G PREMIUM_RATE=9.25 PILOT_NOISY_RATE=0.5 SEEDS=891 \
    run_scenario headroom-calibration-stage-g-at-the-old-rate bash "$TARGET"

  # C3's main study stage H, block 1: one block of 16 cells on seed 882, the block carried to the instance, and
  # its 5 h 12 m limits. Block 1, because the committed launch ledger records no launch yet.
  REPS=1 REQUIRE_CLEAN_TREE=0 STUB_BUCKET_EXISTS=1 STUB_PROFILE_EXISTS=1 STUB_DONE_AFTER=2 \
    STUDY=admission-headroom-main-2026-10-25 PILOT_STAGE=H PILOT_BLOCK=1 PREMIUM_RATE=9.25 PILOT_NOISY_RATE=0.375 SEEDS=882 \
    PREMIUM_PROMPT_CHARS=200 NOISY_PROMPT_CHARS=40000 REQUEST_TIMEOUT_MS=30000 PREMIUM_OUTPUT_TOKENS=64 NOISY_OUTPUT_TOKENS=16 \
    STUB_EVIDENCE_ARMS="R1 off-short off-ref off-long caponly-short caponly-ref caponly-long hold-cap-short hold-cap-ref hold-cap-long fixedS-short fixedS-ref fixedS-long sizeaware-short sizeaware-ref sizeaware-long" \
    STUB_EVIDENCE_REPS=1 STUB_EVIDENCE_R1_ONCE=1 STUB_EVIDENCE_RECORDS=1 \
    STUB_PRESENT_KEYS="evidence.tgz log.txt commit.txt nodes.txt preflight-nvidia-smi.csv preflight-node-cards.txt matrix-returned.txt" \
    run_scenario headroom-main-stage-h-block-1 bash "$TARGET"

  # Stage H's block 2 while the ledger records no complete block 1: refused before anything is built or rented.
  REPS=1 REQUIRE_CLEAN_TREE=0 \
    STUDY=admission-headroom-main-2026-10-25 PILOT_STAGE=H PILOT_BLOCK=2 PREMIUM_RATE=9.25 PILOT_NOISY_RATE=0.375 SEEDS=892 \
    run_scenario headroom-main-stage-h-block-2-before-block-1 bash "$TARGET"

  # Stage H's block 1 again, after the ledger (bin/git's fixed one) records it complete: refused, a block is bought once.
  REPS=1 REQUIRE_CLEAN_TREE=0 STUB_LAUNCH_LEDGER='1 i-0123456789abcdef0 completed\n' \
    STUDY=admission-headroom-main-2026-10-25 PILOT_STAGE=H PILOT_BLOCK=1 PREMIUM_RATE=9.25 PILOT_NOISY_RATE=0.375 SEEDS=882 \
    run_scenario headroom-main-stage-h-block-1-again bash "$TARGET"

  # Stage H's block 2 on block 1's seed: refused by name before anything is built or rented.
  REPS=1 REQUIRE_CLEAN_TREE=0 \
    STUDY=admission-headroom-main-2026-10-25 PILOT_STAGE=H PILOT_BLOCK=2 PREMIUM_RATE=9.25 PILOT_NOISY_RATE=0.375 SEEDS=882 \
    run_scenario headroom-main-stage-h-on-another-blocks-seed bash "$TARGET"

  # Stage H without its block: refused, since every session would otherwise order and name its cells as block 1.
  REPS=1 REQUIRE_CLEAN_TREE=0 \
    STUDY=admission-headroom-main-2026-10-25 PILOT_STAGE=H PREMIUM_RATE=9.25 PILOT_NOISY_RATE=0.375 SEEDS=882 \
    run_scenario headroom-main-stage-h-without-a-block bash "$TARGET"

  # Stage B without the R stage A fitted: refused before anything is rented.
  REPS=3 REQUIRE_CLEAN_TREE=0 \
    STUDY=prospective-pilot-2026-10-08 PILOT_STAGE=B PREMIUM_RATE=9.25 PILOT_NOISY_RATE=0.5 SEEDS="11 12 13" \
    run_scenario prospective-pilot-stage-b-without-r bash "$TARGET"

  # A fresh account: the bucket and the profile are created, and the profile must carry GetObject because
  # this instance downloads the source archive and both binaries it was sent.
  REPS=1 REQUIRE_CLEAN_TREE=0 STUB_BUCKET_EXISTS=0 STUB_PROFILE_EXISTS=0 STUB_DONE_AFTER=2 \
    STUB_PRESENT_KEYS="evidence.tgz log.txt commit.txt nodes.txt preflight-nvidia-smi.csv preflight-node-cards.txt" \
    run_scenario fresh bash "$TARGET"

  # No capacity in the first zone, which is a normal answer and must not abort the run.
  REPS=1 REQUIRE_CLEAN_TREE=0 STUB_BUCKET_EXISTS=1 STUB_PROFILE_EXISTS=1 STUB_DONE_AFTER=2 \
    STUB_LAUNCH_FAIL_ZONES="ap-northeast-2a" \
    STUB_PRESENT_KEYS="evidence.tgz log.txt commit.txt nodes.txt preflight-nvidia-smi.csv preflight-node-cards.txt" \
    run_scenario zone-retry bash "$TARGET"

  # AWS accepted the launch in the first zone and the caller never learned the instance id.
  #
  # This records the CURRENT behaviour, and the current behaviour is the defect: an ambiguous failure is
  # indistinguishable from "no instance was created", so the runner clears IID, moves to the next zone, and
  # launches a second instance. Cleanup terminates the id it retained, which is not the first one. The tags
  # carry no run nonce, so nothing afterwards can tell that orphan from a previous session's.
  #
  # It is recorded before the fix rather than after, which is this suite's whole premise: "the only honest way
  # to claim a refactor changed nothing is to have a recording of what it did before". When the runner learns
  # to reconcile by nonce before moving zones, THIS golden is the thing that must change, and a diff that
  # touches nothing else is the evidence that only the ambiguous path moved.
  #
  # Found by an adversarial security review, which put the bounded loss at roughly $2.50 per occurrence -- the
  # in-instance backstop is 9000 s -- and refused to inflate it beyond that. The probability is unestablished.
  REPS=1 REQUIRE_CLEAN_TREE=0 STUB_BUCKET_EXISTS=1 STUB_PROFILE_EXISTS=1 STUB_DONE_AFTER=2 \
    STUB_LAUNCH_ACCEPTED_BUT_SILENT_ZONES="ap-northeast-2a" \
    STUB_PRESENT_KEYS="evidence.tgz log.txt commit.txt nodes.txt preflight-nvidia-smi.csv preflight-node-cards.txt" \
    run_scenario launch-accepted-but-answer-lost bash "$TARGET"

  # Every attempt loses its answer, including the retries -- the zone never recovers.
  #
  # The scenario above lets the retry succeed, so it pins the happy half of the repair: the same token comes
  # back and no second instance is bought. This one pins the half that costs money if it is wrong. The runner
  # must retry the SAME zone to its limit, never launch in another, reconcile by client token, terminate what
  # it finds, and exit non-zero. What must NOT appear is a second `run-instances`, an `i-0stub`, any result
  # polling or any evidence download: all of those would mean the session carried on with an instance it had
  # lost track of.
  #
  # Asked for by the review that found the defect, on the grounds that "accepted once and then recovered" and
  # "accepted and never heard from again" are different failures and only the second one strands an instance
  # the script never names.
  REPS=1 REQUIRE_CLEAN_TREE=0 STUB_BUCKET_EXISTS=1 STUB_PROFILE_EXISTS=1 STUB_DONE_AFTER=2 \
    STUB_LAUNCH_ACCEPTED_BUT_SILENT_ZONES="ap-northeast-2a ap-northeast-2c" \
    STUB_SILENT_ZONE_RECOVERS_AFTER=-1 \
    STUB_PRESENT_KEYS="evidence.tgz log.txt commit.txt nodes.txt preflight-nvidia-smi.csv preflight-node-cards.txt" \
    run_scenario launch-answer-lost-every-time bash "$TARGET"

  # The marker is there and carries SOMEBODY ELSE'S nonce.
  #
  # The marker's body is what distinguishes this launch's evidence from a previous run's under a reused
  # prefix, and the stub grew STUB_DONE_NONCE to make the mismatch testable -- then no scenario set it, so
  # only the matching path was ever executed. The refusal that protects a session from reporting another
  # run's numbers as its own was pinned by nothing.
  REPS=1 REQUIRE_CLEAN_TREE=0 STUB_BUCKET_EXISTS=1 STUB_PROFILE_EXISTS=1 STUB_DONE_AFTER=2 \
    STUB_DONE_NONCE=deadbeef \
    STUB_PRESENT_KEYS="evidence.tgz log.txt commit.txt nodes.txt preflight-nvidia-smi.csv preflight-node-cards.txt" \
    run_scenario done-marker-wrong-nonce bash "$TARGET"

  # The CLI reports no expiry, the cache is scanned, and what it finds is TOO SHORT -- so nothing launches.
  #
  # An empty STUB_CREDENTIALS_EXPIRE_IN_MIN omits the Expiration field, which is the whole reason that knob
  # takes an empty value -- and nothing set it, so the fallback was reachable in principle and reached by
  # nothing. The first version of this scenario stopped there and pinned the wrong half: with an identity-less
  # cache entry the fallback found nothing, returned success, and the golden recorded "skipping the check"
  # followed by run-instances and exit 0. That made fixing the fail-open a test failure. What is worth
  # pinning is the fallback doing its job: it reads an expiry it can trust and refuses before a dollar moves.
  REPS=1 REQUIRE_CLEAN_TREE=0 STUB_BUCKET_EXISTS=1 STUB_PROFILE_EXISTS=1 STUB_DONE_AFTER=2 \
    STUB_CREDENTIALS_EXPIRE_IN_MIN= STUB_CACHE_EXPIRES_IN="20 minutes" \
    STUB_PRESENT_KEYS="evidence.tgz log.txt commit.txt nodes.txt preflight-nvidia-smi.csv preflight-node-cards.txt" \
    run_scenario credentials-expiry-too-short bash "$TARGET"

  # The same fallback, with enough life left: it evaluates the expiry and lets the run proceed.
  #
  # Without this one the suite would only ever show the fallback refusing, and a fallback that refuses
  # everything passes that test too.
  REPS=1 REQUIRE_CLEAN_TREE=0 STUB_BUCKET_EXISTS=1 STUB_PROFILE_EXISTS=1 STUB_DONE_AFTER=2 \
    STUB_CREDENTIALS_EXPIRE_IN_MIN= \
    STUB_PRESENT_KEYS="evidence.tgz log.txt commit.txt nodes.txt preflight-nvidia-smi.csv preflight-node-cards.txt" \
    run_scenario credentials-expiry-from-cache bash "$TARGET"

  # The terminate call is refused, the way it is when credentials lapse mid-run. The transcript is what
  # makes the SHOUTING branch executed rather than asserted; on 2026-09-08 the silent version of this let a
  # real instance bill until somebody noticed.
  REPS=1 REQUIRE_CLEAN_TREE=0 STUB_BUCKET_EXISTS=1 STUB_PROFILE_EXISTS=1 STUB_DONE_AFTER=2 \
    STUB_TERMINATE_FAILS=1 STUB_PRESENT_KEYS="evidence.tgz log.txt commit.txt nodes.txt preflight-nvidia-smi.csv preflight-node-cards.txt" \
    run_scenario terminate-refused bash "$TARGET"

 # The terminate call is ACCEPTED and the instance keeps running.
 #
 # This is the case the refusal above does not cover, and the expensive one: the API took the
 # request, the old code returned 0 on that alone, and an instance that never went away was
 # reported as terminated. The polling that now follows an accepted call is only honest if this
 # path is executed.
 # REPS and REQUIRE_CLEAN_TREE are set so this scenario REACHES the terminate path.
 #
 # Without them the run died on `REPS is unset` before it launched anything: the golden recorded a
 # refusal with no run-instances and no terminate-instances in it, so removing the wrapper's `exit 1`
 # would not have changed a byte. A scenario that never reaches the branch it is named for is worse
 # than no scenario, because the suite counts it as covered.
 REPS=1 REQUIRE_CLEAN_TREE=0 STUB_BUCKET_EXISTS=1 STUB_PROFILE_EXISTS=1 STUB_DONE_AFTER=2 \
    STUB_TERMINATE_LINGERS=1 SPOT_TERMINATE_TRIES=12 STUB_PRESENT_KEYS="evidence.tgz log.txt commit.txt nodes.txt preflight-nvidia-smi.csv preflight-node-cards.txt" \
    run_scenario terminate-accepted-but-still-running bash "$TARGET"

  # The instance is reclaimed before it writes its marker. Only the log made it up, so there is no archive
  # to unpack and the run must refuse rather than report on an empty directory.
  REPS=1 REQUIRE_CLEAN_TREE=0 STUB_BUCKET_EXISTS=1 STUB_PROFILE_EXISTS=1 STUB_DONE_AFTER=-1 \
    STUB_TERMINATED_AFTER=2 STUB_PRESENT_KEYS="log.txt" \
    run_scenario instance-died bash "$TARGET"

  # The marker never arrives and the instance stays up: the poll runs to exhaustion. A 25-minute bring-up
  # means this loop is longer here than anywhere else, and its length has to be exercised rather than
  # trusted -- shortening it would kill a run that is still pulling fifteen gigabytes of weights.
  REPS=1 REQUIRE_CLEAN_TREE=0 STUB_BUCKET_EXISTS=1 STUB_PROFILE_EXISTS=1 STUB_DONE_AFTER=-1 \
    STUB_PRESENT_KEYS="log.txt" \
    run_scenario poll-exhausted bash "$TARGET"

  # A previous run's marker at the bucket root. This runner scopes its keys under the run id, so it must
  # not see it -- the failure it protects against is downloading the previous run's evidence and reporting
  # it as this run's.
  REPS=1 REQUIRE_CLEAN_TREE=0 STUB_BUCKET_EXISTS=1 STUB_PROFILE_EXISTS=1 STUB_DONE_PRESENT_AT_START=1 \
    STUB_PRESENT_KEYS="log.txt" \
    run_scenario stale-done bash "$TARGET"

  # A policy denial in the FIRST zone must stop the run, not walk to the second.
  #
  # Only 2a is made to fail, and it fails with UnauthorizedOperation. Read this against zone-retry above,
  # which plants the same shape with a capacity refusal and expects the loop to move on and succeed in 2c:
  # the pair is what makes "only a zone's shortage may move zones" an assertion rather than a sentence in a
  # comment. Before LAUNCH_DEFINITIVE the two behaved identically -- `break` left the inner retry loop and
  # the outer `for z` re-sent a request the account is not allowed to make.
  #
  # The run ends refused, and the refusal must be the one that names the service control policy, since the
  # denial is the only error in launch-errors.txt.
  REPS=1 REQUIRE_CLEAN_TREE=0 STUB_BUCKET_EXISTS=1 STUB_PROFILE_EXISTS=1 \
    STUB_LAUNCH_FAIL_ZONES="ap-northeast-2a" STUB_LAUNCH_FAILURE=unauthorized \
    run_scenario launch-refused-by-policy-stops-at-the-first-zone bash "$TARGET"

  # The launch is refused as a duplicate of an earlier request under the same token.
  #
  # AWS answers IdempotentParameterMismatch only when that token was already used by a request that
  # SUCCEEDED, so it is evidence an instance exists. It used to sit in the definitive list beside the
  # authorization errors, where it cleared the uncertain token and moved to the next zone -- reading
  # "something was created" as "nothing was created", which is the defect the whole loop was rewritten to
  # close. What the golden pins is that the token is reconciled and the run stops.
  REPS=1 REQUIRE_CLEAN_TREE=0 STUB_BUCKET_EXISTS=1 STUB_PROFILE_EXISTS=1 \
    STUB_LAUNCH_FAIL_ZONES="ap-northeast-2a" STUB_LAUNCH_FAILURE=idempotent-mismatch \
    run_scenario launch-refused-as-a-duplicate-token bash "$TARGET"

  # The same refusal, with the instance that earlier request created actually there to be found.
  #
  # The scenario above pins the half where the token-filtered read comes back empty and the runner refuses
  # without claiming nothing exists. That half cannot show a termination, so on its own it would let a
  # reconcile that never terminates anything pass as covered. Here the instance is discoverable, and what the
  # golden pins is the whole path: one launch, one token-filtered describe, one terminate of the instance the
  # token names, and still no second zone.
  REPS=1 REQUIRE_CLEAN_TREE=0 STUB_BUCKET_EXISTS=1 STUB_PROFILE_EXISTS=1 \
    STUB_LAUNCH_FAIL_ZONES="ap-northeast-2a" STUB_LAUNCH_FAILURE=idempotent-mismatch \
    STUB_MISMATCH_LEAVES_INSTANCE=1 \
    run_scenario launch-refused-as-a-duplicate-token-that-exists bash "$TARGET"

  # Two instances answer the same token, and BOTH must be terminated.
  #
  # One row cannot tell a loop over every match from code that takes the first and stops, so the reconciler's
  # "terminate every id the filter returned" was untested by construction. The scenario also pins that the run
  # still refuses: finding two instances under one launch token is an invariant violation, not a recovery.
  REPS=1 REQUIRE_CLEAN_TREE=0 STUB_BUCKET_EXISTS=1 STUB_PROFILE_EXISTS=1 \
    STUB_LAUNCH_ACCEPTED_BUT_SILENT_ZONES="ap-northeast-2a ap-northeast-2c" \
    STUB_SECOND_ORPHAN_ID=i-0twin \
    run_scenario launch-answer-lost-with-two-instances-under-one-token bash "$TARGET"
}

scenarios_queuelab_gpu_session() {
  # The approval is absent: the runner refuses and the transcript holds no call, which is the whole scenario.
  STUB_NO_CONFIRM=1 run_scenario no-confirmation bash "$TARGET"

  # Every scenario below dirty-tree sets REQUIRE_CLEAN_TREE=0, so none of them depends on whether the
  # person running the suite has uncommitted work. The provenance line they print is normalized for the
  # same reason: what it says about a commit belongs to the run, not to this suite.

  # The refusal that protects the provenance, asserted first because it is the one thing this runner does
  # before it touches AWS at all. Everything below overrides it, and the override prints a line saying so.
  #
  # The scenario MAKES the tree dirty rather than assuming it is. The first version of this suite was
  # recorded on a working tree that happened to be dirty, so the goldens encoded that fact and a clean
  # checkout failed all nine of them -- and this scenario in particular cannot mean anything on a clean
  # tree, because there would be nothing for the guard to refuse. A probe file is written into the
  # repository and removed whatever happens.
  #
  # WHAT THIS SCENARIO CANNOT DISTINGUISH. The probe is UNTRACKED, and the guard's two candidate
  # implementations differ only on untracked files: `git diff --quiet` does not see them, `git status
  # --porcelain` does. So this scenario separates the two only when the probe is the tree's ONLY change.
  # Run it while tracked files are also modified -- which is most of the time during development -- and
  # both implementations refuse, for different reasons, and the golden cannot tell them apart. The weaker
  # implementation shipped and was found by hand rather than here.
  local probe="$ROOT/.characterize-dirty-probe"
  printf 'written by the characterization harness to make the tree dirty on purpose\n' > "$probe"
  STUB_BUCKET_EXISTS=1 STUB_PROFILE_EXISTS=1 \
    run_scenario dirty-tree bash "$TARGET"
  rm -f "$probe"

  # The pilot: everything present, records come back.
  REQUIRE_CLEAN_TREE=0 STUB_BUCKET_EXISTS=1 STUB_PROFILE_EXISTS=1 STUB_DONE_AFTER=2 \
    STUB_PRESENT_KEYS="session.tgz commit.txt log.txt runs" \
    run_scenario pilot bash "$TARGET"

  # A fresh account. The instance profile must carry GetObject, because this instance downloads the source
  # archive it was sent.
  REQUIRE_CLEAN_TREE=0 STUB_BUCKET_EXISTS=0 STUB_PROFILE_EXISTS=0 STUB_DONE_AFTER=2 \
    STUB_PRESENT_KEYS="session.tgz commit.txt log.txt runs" \
    run_scenario fresh bash "$TARGET"

  # Spot has no capacity in the first zone, which at a placement score of 3 is the expected answer rather
  # than a fault.
  REQUIRE_CLEAN_TREE=0 STUB_BUCKET_EXISTS=1 STUB_PROFILE_EXISTS=1 STUB_DONE_AFTER=2 \
    STUB_LAUNCH_FAIL_ZONES="ap-northeast-2a" \
    STUB_PRESENT_KEYS="session.tgz commit.txt log.txt runs" \
    run_scenario zone-retry bash "$TARGET"

  # THE ONE THIS RUNNER EXISTS TO SURVIVE: the instance is reclaimed partway. The watcher shipped records
  # as they landed, so the refusal must report how many were recovered rather than treating the session as
  # a total loss.
  REQUIRE_CLEAN_TREE=0 STUB_BUCKET_EXISTS=1 STUB_PROFILE_EXISTS=1 STUB_DONE_AFTER=-1 STUB_TERMINATED_AFTER=2 \
    STUB_PRESENT_KEYS="log.txt runs" \
    run_scenario interrupted-with-records bash "$TARGET"

  # Reclaimed with nothing shipped at all.
  REQUIRE_CLEAN_TREE=0 STUB_BUCKET_EXISTS=1 STUB_PROFILE_EXISTS=1 STUB_DONE_AFTER=-1 STUB_TERMINATED_AFTER=2 \
    STUB_PRESENT_KEYS="log.txt" \
    run_scenario interrupted-with-nothing bash "$TARGET"

  # The marker never arrives and the instance stays up: the hard stop is what ends this.
  REQUIRE_CLEAN_TREE=0 STUB_BUCKET_EXISTS=1 STUB_PROFILE_EXISTS=1 STUB_DONE_AFTER=-1 \
    STUB_PRESENT_KEYS="log.txt" \
    run_scenario poll-exhausted bash "$TARGET"

  # The marker arrives and the archive is empty.
  REQUIRE_CLEAN_TREE=0 STUB_BUCKET_EXISTS=1 STUB_PROFILE_EXISTS=1 STUB_DONE_AFTER=2 STUB_EMPTY_ARCHIVE=1 \
    STUB_PRESENT_KEYS="session.tgz commit.txt log.txt runs" \
    run_scenario empty-archive bash "$TARGET"

  # The idling study's own path, pinned so a paid session is not the first thing to execute it.
  #
  # It changes the banner, the arms gpu-session.sh will run, and the STUDY value embedded in the user-data.
  # None of those is exercised by the default session, and the last one is the kind of substitution that
  # silently renders an empty value.
  REQUIRE_CLEAN_TREE=0 STUB_BUCKET_EXISTS=1 STUB_PROFILE_EXISTS=1 STUDY=idling \
    run_scenario idling-study bash "$TARGET"

  # An unknown study is refused before anything is uploaded or launched.
  REQUIRE_CLEAN_TREE=0 STUB_BUCKET_EXISTS=1 STUB_PROFILE_EXISTS=1 STUDY=sideways \
    run_scenario unknown-study bash "$TARGET"

  # The user-data outgrew what EC2 accepts, and the runner has to say so before it calls RunInstances.
  #
  # It did not, once: comments pushed the encoded script past 25600 bytes, three zones each answered
  # InvalidParameterValue, and the refusal that fired said only that the errors named neither authorization
  # nor capacity. True, and no help. UD_LIMIT drives the guard here rather than inflating the script.
  REQUIRE_CLEAN_TREE=0 STUB_BUCKET_EXISTS=1 STUB_PROFILE_EXISTS=1 UD_LIMIT=100 \
    run_scenario user-data-too-large bash "$TARGET"

  # No zone will take it, for the two reasons that end the same way and call for opposite responses. The
  # real session hit the first of these and the refusal named the second, attributing a policy denial to
  # Spot capacity. Both are pinned now.
  REQUIRE_CLEAN_TREE=0 STUB_BUCKET_EXISTS=1 STUB_PROFILE_EXISTS=1 \
    STUB_LAUNCH_FAIL_ZONES="ap-northeast-2a ap-northeast-2c" STUB_LAUNCH_FAILURE=unauthorized \
    run_scenario all-zones-unauthorized bash "$TARGET"

  REQUIRE_CLEAN_TREE=0 STUB_BUCKET_EXISTS=1 STUB_PROFILE_EXISTS=1 \
    STUB_LAUNCH_FAIL_ZONES="ap-northeast-2a ap-northeast-2c" STUB_LAUNCH_FAILURE=capacity \
    run_scenario all-zones-no-capacity bash "$TARGET"

  # A previous session's marker at the bucket root. This runner scopes its keys and must not see it.
  REQUIRE_CLEAN_TREE=0 STUB_BUCKET_EXISTS=1 STUB_PROFILE_EXISTS=1 STUB_DONE_PRESENT_AT_START=1 \
    STUB_PRESENT_KEYS="log.txt" \
    run_scenario stale-done bash "$TARGET"

  # The terminate call is ACCEPTED and the instance keeps running.
  #
  # This wrapper gained the `exit 1` it performs when termination cannot be confirmed, and no
  # scenario here reached it. A gate whose failure path nothing executes is a gate on paper.
  # REQUIRE_CLEAN_TREE is set so this scenario REACHES the terminate path rather than refusing first,
  # and the keys are the ones this runner downloads so it does not stop at a missing archive instead.
  REQUIRE_CLEAN_TREE=0 STUB_BUCKET_EXISTS=1 STUB_PROFILE_EXISTS=1 STUB_DONE_AFTER=2 STUB_TERMINATE_LINGERS=1 \
    SPOT_TERMINATE_TRIES=12 \
    STUB_PRESENT_KEYS="session.tgz commit.txt log.txt preflight.txt preflight-nodes.txt preflight-nvidia-smi.csv preflight-why.txt" \
    run_scenario terminate-accepted-but-still-running bash "$TARGET"

  # AWS accepted the launch and the answer never came back.
  #
  # The expensive shape: the runner used to clear IID and try the next zone, so an instance it already owned
  # kept billing while a second one was bought, and cleanup terminated the one id it had -- which was not the
  # first. What the golden pins is that the same zone is retried under the same token, that no second zone is
  # tried, and that anything the lost launch created is found by the token and terminated.
  REQUIRE_CLEAN_TREE=0 STUB_BUCKET_EXISTS=1 STUB_PROFILE_EXISTS=1 \
    STUB_LAUNCH_ACCEPTED_BUT_SILENT_ZONES="ap-northeast-2a" STUB_SILENT_ZONE_RECOVERS_AFTER=2 \
    run_scenario launch-accepted-but-answer-lost bash "$TARGET"

  # The same, and the answer is lost every time.
  #
  # This is the half that costs money: the retries are exhausted, so the run must reconcile and stop rather
  # than move on. Zero launches in the second zone is the assertion, and the run ends refused.
  REQUIRE_CLEAN_TREE=0 STUB_BUCKET_EXISTS=1 STUB_PROFILE_EXISTS=1 \
    STUB_LAUNCH_ACCEPTED_BUT_SILENT_ZONES="ap-northeast-2a ap-northeast-2c" \
    run_scenario launch-answer-lost-every-time bash "$TARGET"

  # Refused as a duplicate of an earlier request under the same token, with that request's instance there to
  # be found. AWS answers IdempotentParameterMismatch only after a request under this token SUCCEEDED, so it
  # is evidence an instance exists: one token-scoped describe, one terminate, and no second zone.
  REQUIRE_CLEAN_TREE=0 STUB_BUCKET_EXISTS=1 STUB_PROFILE_EXISTS=1 \
    STUB_LAUNCH_FAIL_ZONES="ap-northeast-2a" STUB_LAUNCH_FAILURE=idempotent-mismatch \
    STUB_MISMATCH_LEAVES_INSTANCE=1 \
    run_scenario launch-refused-as-a-duplicate-token bash "$TARGET"
  # The marker is there and its body is not this run's nonce.
  #
  # The prefix now carries a nonce, so this cannot be an earlier run's marker by accident.
  # It is pinned because the comparison is the only thing that says whose records sit under the prefix.
  REQUIRE_CLEAN_TREE=0 STUB_BUCKET_EXISTS=1 STUB_PROFILE_EXISTS=1 STUB_DONE_AFTER=2 STUB_DONE_NONCE=deadbeef \
    STUB_PRESENT_KEYS="session.tgz commit.txt log.txt runs" \
    run_scenario done-marker-wrong-nonce bash "$TARGET"

  # The run directory already holds a file, as it does when a name is typed twice.
  # The runner used to go on, find the earlier run's marker and collect that run's results as its own.
  STUB_BUCKET_EXISTS=1 STUB_PROFILE_EXISTS=1 STUB_OUT_HOLDS=results.json \
    run_scenario reused-out bash "$TARGET"
}

# The cleanup trap must be armed BEFORE anything can launch an instance.
#
# This is a source-order assertion rather than a scenario, and deliberately so: the window it guards is the
# one where the script DIES between run-instances returning an id and the trap being armed, and a golden
# transcript cannot see it. Moving the trap back below the launch leaves every scenario passing -- the AWS
# calls and the messages are identical -- while a SIGPIPE, a failed write of the instance-id file, or a
# Ctrl-C in that window strands a GPU instance with nothing to terminate it. So the order is checked where
# the order lives.
trap_armed_before_launch() {
  local f="$ROOT/$TARGET" t l n_traps resumes
  # EVERY trap that arms cleanup has to be in place before the launch, not just one line matching one shape.
  #
  # This looked for the literal `trap cleanup EXIT INT TERM`. When the wrappers split that into three traps --
  # so a signal exits 130/143 instead of running cleanup and resuming -- the assertion stopped finding
  # anything and reported "no trap found" for scripts whose traps were all correctly placed. A check that
  # fails when the thing it guards is improved is a check that gets deleted; the property it defends is that
  # the LAST of them still precedes the launch.
  # Placement was the only property asserted, and the pattern that asserted it also matched the shape the
  # split replaced: `trap cleanup EXIT INT TERM` satisfied it, so reverting the fix -- or deleting INT and
  # TERM outright -- still reported ok. A widened pattern accepts the bug it was widened around.
  #
  # Placement and shape are therefore separate assertions now. A handler trapped on a signal without an
  # exit RESUMES the script where the signal arrived, which is the defect, so that shape is named rather
  # than matched; and the two signal handlers must be present at all, not merely well placed.
  resumes=$(grep -cE "^trap cleanup .*(INT|TERM)" "$f" || true)
  t=$(grep -nE "^trap ('cleanup; exit (130|143)'|cleanup) (EXIT|INT|TERM)" "$f" | cut -d: -f1 | sort -n | tail -1)
  n_traps=$(grep -cE "^trap ('cleanup; exit (130|143)'|cleanup) (EXIT|INT|TERM)" "$f" || true)
  l=$(grep -n 'spot_launch "$REGION"' "$f" | head -1 | cut -d: -f1)
  if [ -z "$t" ] || [ -z "$l" ]; then
    printf 'FAIL     trap-before-launch (no trap or no launch found in %s)\n' "$TARGET"
    fail=$((fail + 1))
  elif [ "$resumes" != "0" ]; then
    printf 'FAIL     %s traps cleanup on a signal with no exit, so the handler returns and the script carries on past it\n' "$TARGET"
    fail=$((fail + 1))
  elif ! grep -qE "^trap 'cleanup; exit 130' INT" "$f" || ! grep -qE "^trap 'cleanup; exit 143' TERM" "$f"; then
    printf 'FAIL     %s has no INT/TERM handler that exits; a Ctrl-C would clean up and then keep going\n' "$TARGET"
    fail=$((fail + 1))
  elif [ "$t" -lt "$l" ]; then
    printf 'ok       all %s cleanup trap(s) are armed before the launch, and INT/TERM exit rather than resume\n' "$n_traps"
    pass=$((pass + 1))
  else
    printf 'FAIL     the cleanup trap is armed at line %s, AFTER the launch at line %s; an exit in between strands the instance\n' "$t" "$l"
    fail=$((fail + 1))
  fi
}
trap_armed_before_launch

case "$SUITE" in
  m5b-scheduler-microtest)  scenarios_microtest ;;
  m5b-price-of-protection)  scenarios_price_of_protection ;;
  queuelab-gpu-session)     scenarios_queuelab_gpu_session ;;
  m5c-gpu-session)          scenarios_m5c_gpu_session ;;
  *) printf 'FAIL: no scenarios defined for %s\n' "$SUITE" >&2; exit 2 ;;
esac

if [ "$selected" -eq 0 ]; then
  printf 'FAIL: --only=%s matched no scenario\n' "$ONLY" >&2
  exit 2
fi

printf '\n%s: %d passed, %d failed\n' "$SUITE" "$pass" "$fail"
[ "$fail" -eq 0 ]
