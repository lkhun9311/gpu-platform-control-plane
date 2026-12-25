#!/usr/bin/env bash
#
# Re-derives the admission study's published verdicts from its published evidence, and exits 0 only when every
# one of them matches.
#
#   hack/verify-admission-evidence.sh [DIR]     DIR holds the release's assets; without it they are downloaded
#   hack/verify-admission-evidence.sh --self-test
#
# The evidence is the GitHub release evidence-admission-2026-10-10: the raw cells of the three paid sessions the
# design page reports, the admission diagnostic, v26 and v27's calibration
# (docs/superpowers/specs/2026-10-08-measuring-prospective-admission-design.md). Each asset is checked against the
# checksums committed beside the verdicts before anything is read, then scored by this checkout's
# hack/prospective-pilot/pilot_report.py, and the result is compared with the committed verdict files.
#
# What is compared: each study's verdict sentence; v26's pooled premium p99 per arm; the calibration's engine prefill
# medians and its size-aware spacings. A scorer changed since the verdicts were committed shows up here as a
# mismatch, which is the point: a published verdict that this checkout no longer reproduces is not one to cite.
#
# What it cannot do: it re-scores rows collected once. It does not re-run an experiment or touch a GPU, and the
# predicted claims on the design page come from the replay, not from this evidence.
set -euo pipefail
# A relative DIR names a place in the caller's directory, so it is resolved before moving to the repository root.
if [ -n "${1:-}" ] && [ "$1" != --self-test ]; then
  [ -d "$1" ] || { printf 'FAIL: %s is not a directory\n' "$1" >&2; exit 1; }
  set -- "$(cd "$1" && pwd)"
fi
cd "$(dirname "$0")/.."

TAG=evidence-admission-2026-10-10
SUMS=docs/superpowers/specs/data/admission-evidence-SHA256SUMS
say() { printf '== %s\n' "$*"; }
fail() { printf 'FAIL: %s\n' "$*" >&2; exit 1; }
# fail exits from inside verify, where a RETURN trap would not run, so every temporary directory is removed on exit.
TMPS=()
cleanup() { [ "${#TMPS[@]}" -eq 0 ] || rm -rf "${TMPS[@]}"; }
trap cleanup EXIT

verify() {
  local dir="$1" work
  [ -s "$SUMS" ] || fail "the committed checksum list $SUMS is missing"
  # Every listed asset must be there and match; an asset the list does not name is not read.
  (cd "$dir" && sha256sum --check --strict "$OLDPWD/$SUMS") >/dev/null 2>&1 \
    || fail "an asset in $dir is missing or does not match $SUMS"
  say "checksums match $SUMS"
  work=$(mktemp -d)
  TMPS+=("$work")
  local name study
  for name in admission-diagnostic-2026-10-09 admission-frontier-2026-10-10 admission-length-calibration-2026-10-10; do
    mkdir -p "$work/$name"
    tar -xzf "$dir/$name.tgz" -C "$work/$name" || fail "$name.tgz could not be unpacked"
  done
  for study in diagnostic frontier calibration; do
    local src
    case "$study" in
      diagnostic) src=admission-diagnostic-2026-10-09 ;;
      frontier) src=admission-frontier-2026-10-10 ;;
      calibration) src=admission-length-calibration-2026-10-10 ;;
    esac
    python3 hack/prospective-pilot/pilot_report.py "$study" "$work/$src/m5c-run" > "$work/$study.json" \
      || fail "the scorer could not score $study"
  done
  python3 - "$work" <<'PY' || fail "a re-derived verdict differs from the published one"
import json, sys
work = sys.argv[1]
D = "docs/superpowers/specs/data/"
pub = {"diagnostic": D + "2026-10-09-diagnostic-results/verdict.json",
       "frontier": D + "2026-10-10-frontier-results/verdict.json",
       "calibration": D + "2026-10-10-calibration-results/verdict.json"}
bad = []
for study, path in pub.items():
    got, want = json.load(open("%s/%s.json" % (work, study))), json.load(open(path))
    pairs = [("verdict", got["verdict"], want["verdict"])]
    if study == "frontier":
        for arm in want["pooled"]:
            pairs.append(("%s pooled premium p99" % arm, round(got["pooled"][arm]["premium_p99_sched_hi"], 1),
                          round(want["pooled"][arm]["premium_p99_sched_hi"], 1)))
    if study == "calibration":
        for l in want["measured"]:
            pairs.append(("%s engine prefill p50" % l, round(got["measured"][l]["engine_prefill_p50_ms"], 1),
                          round(want["measured"][l]["engine_prefill_p50_ms"], 1)))
        pairs.append(("size-aware spacings", got["size_aware_spacings_ms"], want["size_aware_spacings_ms"]))
    for name, g, w in pairs:
        if g != w:
            bad.append("%s %s: re-derived %r, published %r" % (study, name, g, w))
        else:
            print("ok   %s %s: %s" % (study, name, str(g)[:100]))
for b in bad:
    print("DIFF " + b)
sys.exit(1 if bad else 0)
PY
  say "every published admission verdict re-derives from the published evidence"
}

self_test() {
  # A checksum that does not match must fail, or a corrupted download would pass.
  local tmp compared
  tmp=$(mktemp -d)
  TMPS+=("$tmp")
  printf 'not the archive\n' > "$tmp/admission-diagnostic-2026-10-09.tgz"
  : > "$tmp/admission-frontier-2026-10-10.tgz"
  : > "$tmp/admission-length-calibration-2026-10-10.tgz"
  # Without the list no checksum is compared, and the verifier's refusal of that reads like a refusal of the asset.
  [ -s "$SUMS" ] || fail "self-test: the checksum list $SUMS is missing, so no checksum was compared"
  command -v sha256sum >/dev/null 2>&1 || fail "self-test: sha256sum is not installed, so no checksum was compared"
  # A tool that fails on every input would refuse the altered asset too, so it is first shown to accept a file that matches.
  (cd "$tmp" && printf 'control\n' >control && sha256sum control >control.sum && sha256sum --check --strict control.sum) >/dev/null 2>&1 \
    || fail "self-test: sha256sum does not accept a file that matches its own checksum, so a refusal from it proves nothing"
  # The subshell starts its own list, or its exit would remove $tmp and the output read below.
  if (TMPS=(); trap cleanup EXIT; verify "$tmp") >"$tmp/out" 2>&1; then fail "self-test: altered assets passed the checksum check"; fi
  # Any refusal satisfied the line above, so the reason is asserted by its text.
  grep -q "does not match $SUMS" "$tmp/out" || fail "self-test: refused for another reason: $(tail -1 "$tmp/out")"
  # The verifier's one refusal line also covers a list it could not read, so the comparison is read here by itself.
  # Only a line that names a file and ends in FAILED says that a checksum was compared and differed.
  compared=$( (cd "$tmp" && sha256sum --check --strict "$OLDPWD/$SUMS") 2>&1 ) || true
  grep -q ': FAILED$' <<<"$compared" || fail "self-test: no asset was compared with its checksum and found different: $(tail -n 1 <<<"$compared")"
  say "self-test: altered assets are refused by their checksums -- the check can fail"
}

case "${1:-}" in
  --self-test) self_test ;;
  "")
    dl=$(mktemp -d)
    TMPS+=("$dl")
    gh release download "$TAG" --dir "$dl" --pattern '*.tgz' || fail "could not download the assets of $TAG"
    verify "$dl" ;;
  *) verify "$1" ;;
esac
