#!/usr/bin/env bash
# check-harness-bin.sh — the studies replay with a harness built before anything is bought, of the commit they record.
#
# WHY THIS EXISTS
#
# The pool and prefix-route runners built benchharness themselves, after the session had scaled the GPU nodes up, and
# with no bound on go build.
# A cold module cache or a stalled proxy then spent card hours on a compiler, and a build that never ended held the
# cards until the session's deadline.
# The session now builds it in its preflight and passes BENCHHARNESS_BIN; hack/eks-serve/harness-bin.sh is what the
# runners take it through.
#
# WHAT IT REFUSES
#
#   - a prebuilt harness that is missing, not executable, records no commit, or records another commit than HEAD
#   - a build where the runner has to make one, with less time left before its end than a build is given
#   - a build that outlives the bound it was given
#
# WHAT IT DOES NOT ESTABLISH
#
# That the session builds before it buys; check-train-session-refusals.sh shows that.
# That no runner calls a build tool outside this file; check-bounded-calls.sh refuses that.
set -uo pipefail

cd "$(dirname "$0")/../.." || exit 1

failures=0
say() { echo; echo "== $*"; }
ok() { echo "   ok: $*"; }
bad() {
	echo "   FAIL: $*" >&2
	failures=$((failures + 1))
}

LIB="$PWD/hack/eks-serve/harness-bin.sh"
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT

# A repository of one tiny command at the path the runners build, so a real go build stamps a real commit quickly.
R="$WORK/repo"
mkdir -p "$R/cmd/benchharness"
printf 'module example.test/harness\n\ngo 1.22\n' >"$R/go.mod"
printf 'package main\n\nfunc main() {}\n' >"$R/cmd/benchharness/main.go"
git -C "$R" init -q && git -C "$R" -c user.name=t -c user.email=t@example.test add -A &&
	git -C "$R" -c user.name=t -c user.email=t@example.test commit -qm one || exit 1
head1="$(git -C "$R" rev-parse HEAD)"

# take [VAR=VALUE...] DEST END: harness_take in a fresh shell, its output and status on two lines.
take() {
	local rc out
	out="$(env "${@:1:$#-2}" bash -c '. "$1"; harness_take "$2" "$3" "$4"' _ "$LIB" "$R" "${@: -2:1}" "${@: -1}" 2>&1)"
	rc=$?
	printf '%s\n%s\n' "$rc" "$out"
}

say "a prebuilt harness of HEAD is taken as it is, and nothing is built"
(cd "$R" && CGO_ENABLED=0 go build -buildvcs=true -o "$WORK/prebuilt" ./cmd/benchharness) || bad "the fixture did not build"
mkdir -p "$WORK/nogo"
printf '#!/bin/sh\n[ "$1" = version ] && exec "%s" "$@"\necho "go $*" >>"%s/go-calls"\nexit 1\n' "$(command -v go)" "$WORK" >"$WORK/nogo/go"
chmod +x "$WORK/nogo/go"
res="$(take PATH="$WORK/nogo:$PATH" BENCHHARNESS_BIN="$WORK/prebuilt" "$WORK/taken" $(($(date +%s) + 3600)))"
if [[ "$(head -1 <<<"$res")" == 0 ]] && cmp -s "$WORK/prebuilt" "$WORK/taken" && [[ ! -e "$WORK/go-calls" ]] &&
	grep -q "$head1" <<<"$res"; then
	ok "taken, and it names $head1"
else
	bad "a prebuilt harness of HEAD was not taken as it is: $(tail -n +2 <<<"$res" | head -2); go called: $(cat "$WORK/go-calls" 2>/dev/null)"
fi

say "a prebuilt harness is refused when it cannot say it is HEAD's"
check_refused() {
	local name="$1" want="$2" res
	shift 2
	res="$(take "$@" "$WORK/taken-$name" $(($(date +%s) + 3600)))"
	if [[ "$(head -1 <<<"$res")" != 0 && "$res" == *"$want"* && ! -e "$WORK/taken-$name" ]]; then
		ok "$name: $(tail -n +2 <<<"$res" | head -1 | cut -c1-140)"
	else
		bad "$name: not refused with '$want': $(tail -n +2 <<<"$res" | head -2)"
	fi
}
check_refused missing "is not an executable file" BENCHHARNESS_BIN="$WORK/no-such-harness"
cp "$WORK/prebuilt" "$WORK/not-exec" && chmod -x "$WORK/not-exec"
check_refused not-executable "is not an executable file" BENCHHARNESS_BIN="$WORK/not-exec"
(cd "$R" && CGO_ENABLED=0 go build -buildvcs=false -o "$WORK/unstamped" ./cmd/benchharness) || bad "the fixture did not build"
check_refused unstamped "records no commit" BENCHHARNESS_BIN="$WORK/unstamped"
printf '// two\n' >>"$R/cmd/benchharness/main.go"
git -C "$R" -c user.name=t -c user.email=t@example.test commit -qam two || exit 1
check_refused another-commit "was built from $head1, not from the checkout's $(git -C "$R" rev-parse HEAD)" \
	BENCHHARNESS_BIN="$WORK/prebuilt"

say "without a prebuilt harness the runner builds one, only under a bound taken from its end"
res="$(take "$WORK/built" $(($(date +%s) + 3600)))"
if [[ "$(head -1 <<<"$res")" == 0 && -x "$WORK/built" ]] && grep -q "$(git -C "$R" rev-parse HEAD)" <<<"$res"; then
	ok "built: $(tail -n +2 <<<"$res" | head -1)"
else
	bad "no harness was built with an hour left: $(tail -n +2 <<<"$res" | head -2)"
fi
mkdir -p "$WORK/slowgo"
printf '#!/bin/sh\necho "go $*" >>"%s/slow-calls"\nexec sleep 60\n' "$WORK" >"$WORK/slowgo/go"
chmod +x "$WORK/slowgo/go"
res="$(take PATH="$WORK/slowgo:$PATH" "$WORK/near" $(($(date +%s) + 80)))"
if [[ "$(head -1 <<<"$res")" != 0 && ! -e "$WORK/slow-calls" && "$res" == *"too little to build"* ]]; then
	ok "with 80 s left it builds nothing: $(tail -n +2 <<<"$res" | head -1)"
else
	bad "with 80 s left: $(tail -n +2 <<<"$res" | head -2); go called: $(cat "$WORK/slow-calls" 2>/dev/null)"
fi
mkdir -p "$WORK/badgo"
printf '#!/bin/sh\n[ "$1" = build ] && { echo "badgo: cmd/benchharness does not compile" >&2; exit 1; }\nexit 0\n' >"$WORK/badgo/go"
chmod +x "$WORK/badgo/go"
res="$(take PATH="$WORK/badgo:$PATH" "$WORK/broken" $(($(date +%s) + 3600)))"
if [[ "$(head -1 <<<"$res")" != 0 && "$res" == *"badgo: cmd/benchharness does not compile"* && ! -e "$WORK/broken" ]]; then
	ok "a build that fails is refused with the compiler's words: $(tail -n +2 <<<"$res" | head -1 | cut -c1-120)"
else
	bad "a failed build: $(tail -n +2 <<<"$res" | head -2)"
fi
t0=$SECONDS
res="$(take PATH="$WORK/slowgo:$PATH" "$WORK/stalled" $(($(date +%s) + 100)))"
took=$((SECONDS - t0))
if [[ "$(head -1 <<<"$res")" != 0 && -s "$WORK/slow-calls" ]] && ((took <= 55)); then
	ok "a build that stalls is cut at its bound, after $took s: $(tail -n +2 <<<"$res" | head -1 | cut -c1-120)"
else
	bad "a stalled build ran $took s with 100 s left: $(tail -n +2 <<<"$res" | head -2)"
fi

say "a go.work above the checkout does not reach the build"
# A workspace file can replace dependencies without touching any file the launch gate compares, and the binary still
# records HEAD, so the build runs with workspace mode off.
# Here the go.work lists another module only, so a build that read it would refuse the checkout outright.
# Mutation that turns it red: drop GOWORK=off from harness_build.
mkdir -p "$WORK/other" && printf 'module example.test/other\n\ngo 1.22\n' >"$WORK/other/go.mod"
printf 'go 1.22\n\nuse ./other\n' >"$WORK/go.work"
out="$(bash -c '. "$1"; harness_build "$2" "$3" 120' _ "$LIB" "$R" "$WORK/workbuilt" 2>&1)" &&
	ok "built with a foreign go.work above the checkout" || bad "a go.work above the checkout reached the build: ${out:0:200}"
rm -f "$WORK/go.work"

say "an untracked vendor directory does not reach the build"
# go build reads vendor/ by default, which the launch gate does not compare and the commit does not record.
# This modules.txt names a module go.mod does not require, so a build that read it would refuse.
# Mutation that turns it red: drop -mod=readonly from harness_build.
mkdir -p "$R/vendor" && printf '# example.test/bogus v1.0.0\n## explicit; go 1.22\nexample.test/bogus\n' >"$R/vendor/modules.txt"
out="$(bash -c '. "$1"; harness_build "$2" "$3" 120' _ "$LIB" "$R" "$WORK/vendorbuilt" 2>&1)" &&
	ok "built with a foreign vendor directory in the checkout" || bad "a vendor directory reached the build: ${out:0:200}"
rm -rf "$R/vendor"

say "the preflight build compiles HEAD even when the checkout is edited"
# The launch gate reads the checkout at one moment and the build reads it at another, so an edit reverted in between
# would ship code no commit holds; building a detached copy of HEAD leaves nothing to race.
# Mutation that turns it red: make harness_build_head build REPO itself.
headnow="$(git -C "$R" rev-parse HEAD)"
printf 'package main\n\nfunc main() { println("edited") }\n' >"$R/cmd/benchharness/main.go"
out="$(bash -c '. "$1"; harness_build_head "$2" "$3" 120' _ "$LIB" "$R" "$WORK/headbuilt" 2>&1)" || bad "the HEAD build failed: ${out:0:200}"
info="$(go version -m "$WORK/headbuilt" 2>&1)"
[[ "$info" == *"vcs.revision=$headnow"* && "$info" == *"vcs.modified=false"* ]] &&
	ok "the binary records $headnow and vcs.modified=false with the checkout edited" ||
	bad "the HEAD build did not compile HEAD unmodified: $(grep vcs <<<"$info" | tr '\n' ' ')"
left="$(git -C "$R" worktree list | wc -l)"
[[ "$left" == 1 ]] && ok "the build's copy of HEAD is removed" || bad "the build left $((left - 1)) worktree(s) behind"
git -C "$R" checkout -q -- cmd/benchharness/main.go
# Mutation that turns it red: have the session's gated preflight call harness_build on its own checkout.
grep -q 'why="$(harness_build_head "$PWD" "$EXDIR/benchharness" ' "$(dirname "$LIB")/../eks-gitops-session.sh" &&
	ok "the gated preflight builds a copy of HEAD" || bad "the gated preflight does not build through harness_build_head"

echo
if ((failures)); then
	echo "check-harness-bin: $failures failure(s)"
	exit 1
fi
echo "check-harness-bin: every check passed"
