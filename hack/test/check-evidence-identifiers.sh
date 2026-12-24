#!/usr/bin/env bash
# Tests hack/check-evidence-identifiers.sh on a throwaway repository: every kind it names is refused, a redacted
# archive passes, a file outside an archive is not read, and a listed file .gitignore kept out of the commit is refused.
# Every refusal case also checks that the printed value is cut, so the check never prints what it refuses to publish.
set -uo pipefail

SRC="$(cd "$(dirname "$0")/../.." && pwd)/hack/check-evidence-identifiers.sh"
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT
failures=0
ok() { echo "   ok: $1"; }
bad() { echo "   FAIL: $1"; failures=$((failures + 1)); }

repo() {
	rm -rf "$WORK/r"
	mkdir -p "$WORK/r/ev/cell"
	git -C "$WORK/r" init -q
	git -C "$WORK/r" config user.email t@example.invalid
	git -C "$WORK/r" config user.name t
	git -C "$WORK/r" config core.hooksPath /dev/null
	printf 'ev.log\n' >"$WORK/r/.gitignore"
	printf 'clean\n' >"$WORK/r/ev/session.log"
	(cd "$WORK/r/ev" && sha256sum ./session.log >SHA256SUMS)
	git -C "$WORK/r" add -A
	git -C "$WORK/r" commit -q -m base
}

# run MODE FILE CONTENT: writes CONTENT to FILE, stages it, and runs the check in MODE; prints its output, returns its exit code.
run() {
	printf '%s\n' "$3" >"$WORK/r/$2"
	git -C "$WORK/r" add -f "$2"
	if [[ "$1" == range ]]; then
		git -C "$WORK/r" commit -q -m change
		(cd "$WORK/r" && "$SRC" --range HEAD~1...HEAD 2>&1)
	else
		(cd "$WORK/r" && "$SRC" --staged 2>&1)
	fi
}

# The fixtures are made up: an account ID of twelve digits that is no one's, and names of no real host or person.
ACCT=123456789012
declare -A cases=(
	["aws account id, in an ARN"]="arn:aws:eks:ap-northeast-2:$ACCT:cluster/x"
	["aws account id, in an ECR host"]="$ACCT.dkr.ecr.ap-northeast-2.amazonaws.com/x@sha256:00"
	["aws account id, in an identity's Account field"]="{\"UserId\": \"x\", \"Account\": \"$ACCT\"}"
	["aws account id, in an S3 bucket"]="upload: s3://verready-gpu-$ACCT/run/log.txt"
	["home directory"]="wrote /home/someone/workspace/ex/run.log"
	["sso role"]="arn:aws:iam::<account>:role/AWSReservedSSO_AdministratorAccess_0000"
	["ec2 host name"]="node ip-10-0-61-170.ap-northeast-2.compute.internal Ready"
	["aws resource id"]="instance i-0123456789abcdef0 terminated"
)

echo "== each kind is refused, staged and in a range, without printing the value whole"
for name in "${!cases[@]}"; do
	for mode in staged range; do
		repo
		out="$(run "$mode" ev/cell/x.txt "${cases[$name]}")"
		rc=$?
		if ((rc == 1)) && grep -q "(${name%%,*})" <<<"$out"; then
			if grep -qF "${cases[$name]}" <<<"$out" || grep -qF "$ACCT" <<<"$out" || grep -qF someone <<<"$out"; then
				bad "$name ($mode): refused, but the value was printed"
			else
				ok "$name ($mode): refused"
			fi
		else
			bad "$name ($mode): exit $rc, output: $out"
		fi
	done
done

echo "== what is not an identifier passes"
repo
out="$(run staged ev/cell/x.txt "arn:aws:eks:ap-northeast-2:<account>:cluster/x node-a vpc-redacted1 ~/workspace 10.0.61.170 multi-deadbeef")"
(($? == 0)) && ok "placeholders and a private address pass" || bad "a redacted file was refused: $out"

echo "== a file outside any archive is not read"
repo
mkdir -p "$WORK/r/manifests"
out="$(run staged manifests/kustomization.yaml "image: $ACCT.dkr.ecr.ap-northeast-2.amazonaws.com/gateway@sha256:00")"
(($? == 0)) && ok "an ECR pin outside an archive passes" || bad "a file outside an archive was refused: $out"

echo "== a listed file that is not committed is refused"
repo
printf 'card\n' >"$WORK/r/ev/card.md"
(cd "$WORK/r/ev" && sha256sum ./session.log ./card.md >SHA256SUMS)
printf '*.md\n' >>"$WORK/r/.gitignore"
out="$(cd "$WORK/r" && git add ev/SHA256SUMS .gitignore && "$SRC" --staged 2>&1)"
rc=$?
((rc == 1)) && grep -q 'lists card.md, which is not committed' <<<"$out" && ok "card.md, kept out by .gitignore, is refused" ||
	bad "a missing listed file: exit $rc, output: $out"
out="$(cd "$WORK/r" && git add -f ev/card.md && "$SRC" --staged 2>&1)"
(($? == 0)) && ok "once added with -f it passes" || bad "after git add -f: $out"

echo "== a move, a deletion and a cell's own manifest are not ways around the check"
# The three were found on 2026-12-08 by review, each passing the first version of the check.
repo
printf 'see /home/someone/x\n' >"$WORK/r/outside.txt"
git -C "$WORK/r" add outside.txt && git -C "$WORK/r" commit -q -m outside
git -C "$WORK/r" mv outside.txt ev/cell/moved.txt
out="$(cd "$WORK/r" && "$SRC" --staged 2>&1)"
(($? == 1)) && grep -q '(home directory)' <<<"$out" && ok "a file moved into an archive is read" || bad "a move into an archive passed: $out"
repo
git -C "$WORK/r" rm -q ev/session.log
out="$(cd "$WORK/r" && "$SRC" --staged 2>&1)"
(($? == 1)) && grep -q 'lists session.log, which is not committed' <<<"$out" && ok "deleting a listed file is refused" ||
	bad "a deleted listed file passed: $out"
repo
printf 'a\n' >"$WORK/r/ev/cell/a.txt"
printf 'b\n' >"$WORK/r/ev/cell/b.txt"
(cd "$WORK/r/ev/cell" && sha256sum ./a.txt ./b.txt >SHA256SUMS)
out="$(cd "$WORK/r" && git add ev/cell/a.txt ev/cell/SHA256SUMS && "$SRC" --staged 2>&1)"
(($? == 1)) && grep -q 'ev/cell/SHA256SUMS lists b.txt, which is not committed' <<<"$out" && ok "a cell's own manifest is checked" ||
	bad "a cell manifest listing an uncommitted file passed: $out"
repo
out="$(cd "$WORK/r" && "$SRC" --range no-such-rev...HEAD 2>&1)"
rc=$?
((rc == 2)) && grep -q 'nothing was checked' <<<"$out" && ok "a range git cannot read stops the check (exit 2)" ||
	bad "an unreadable range: exit $rc, output: $out"

echo "== a non-ASCII file name is read, not skipped as git quotes it"
for mode in staged range; do
	repo
	out="$(run "$mode" "ev/cell/결과.txt" "wrote /home/someone/x")"
	(($? == 1)) && grep -q '(home directory)' <<<"$out" && ok "결과.txt ($mode) is read" || bad "a non-ASCII name ($mode) passed: $out"
done

echo "== gzipped rows are read decompressed, and stand in for the file a manifest lists"
# The 2026-12-09 HoldCap archives commit each cell's raw.jsonl as raw.jsonl.gz, as the October one did.
repo
printf '{"note":"wrote /home/someone/x"}\n' | gzip -n >"$WORK/r/ev/cell/raw.jsonl.gz"
out="$(cd "$WORK/r" && git add ev/cell/raw.jsonl.gz && "$SRC" --staged 2>&1)"
(($? == 1)) && grep -q 'raw.jsonl.gz:1: /hom… (home directory)' <<<"$out" && ok "an identifier inside a .gz is refused" ||
	bad "an identifier inside a .gz passed: $out"
repo
printf 'not gzip\n' >"$WORK/r/ev/cell/raw.jsonl.gz"
out="$(cd "$WORK/r" && git add ev/cell/raw.jsonl.gz && "$SRC" --staged 2>&1)"
(($? == 1)) && grep -q 'raw.jsonl.gz does not decompress' <<<"$out" && ok "a .gz that does not decompress is refused" ||
	bad "a corrupt .gz passed: $out"
repo
printf '{"ok":1}\n' >"$WORK/r/ev/cell/raw.jsonl"
(cd "$WORK/r/ev/cell" && sha256sum ./raw.jsonl >SHA256SUMS && gzip -n raw.jsonl)
out="$(cd "$WORK/r" && git add ev/cell/raw.jsonl.gz ev/cell/SHA256SUMS && "$SRC" --staged 2>&1)"
(($? == 0)) && ok "a manifest listing raw.jsonl passes with raw.jsonl.gz committed" ||
	bad "raw.jsonl.gz did not stand in for raw.jsonl: $out"

# The whole-tree scan knows the lab account only where the LAB_ACCOUNT_ID secret reaches it.
# A fork's pull request gets no secrets and runs the pattern scan, so a push to dev or main runs it again with the account,
# and there an empty account fails the job rather than letting the scan run without it.
wf="$(dirname "$SRC")/../.github/workflows/evidence-identifiers.yml"
step="$(python3 - "$wf" <<'PY'
import sys, yaml
w = yaml.safe_load(open(sys.argv[1]))
on = w.get("on", w.get(True))
push = (on or {}).get("push") or {}
assert {"dev", "main"} <= set(push.get("branches", [])), f"push branches: {push}"
assert "pull_request" in on, "pull_request trigger dropped"
steps = w["jobs"]["evidence-identifiers"]["steps"]
rng = [s for s in steps if "--range" in s.get("run", "")]
assert rng and all(s.get("if") == "github.event_name == 'pull_request'" for s in rng), "range step is not pull_request-only"
scan = [s for s in steps if "check-lab-identifiers.py" in s.get("run", "")]
assert len(scan) == 1 and "if" not in scan[0], "the account scan must run on every event"
env = scan[0].get("env", {})
assert env.get("LAB_ACCOUNT") == "${{ secrets.LAB_ACCOUNT_ID }}" and env.get("EVENT") == "${{ github.event_name }}", env
print(scan[0]["run"])
PY
)" && ok "the account scan runs on pushes to dev and main with the secret, and the range check only on pull requests" ||
	bad "evidence-identifiers.yml: $step"
mkdir -p "$WORK/wfbin"
printf '#!/bin/sh\necho "scanned account=${LAB_ACCOUNT:+known}"\n' >"$WORK/wfbin/python3"
chmod +x "$WORK/wfbin/python3"
secret="9999$(printf %08d "$RANDOM")"
out="$(env PATH="$WORK/wfbin:$PATH" EVENT=push LAB_ACCOUNT= bash -euo pipefail -c "$step" 2>&1)"
(($? != 0)) && [[ "$out" == *"::error::"*"LAB_ACCOUNT_ID"* && "$out" != *"scanned account="* ]] &&
	ok "a push without the account fails before scanning" || bad "push, no account: $out"
out="$(env PATH="$WORK/wfbin:$PATH" EVENT=push LAB_ACCOUNT="$secret" bash -euo pipefail -c "$step" 2>&1)"
(($? == 0)) && [[ "$out" == *"scanned account=known"* && "$out" != *"$secret"* ]] &&
	ok "a push with the account scans with it and never prints it" || bad "push, account: $out"
# A secret saved with a trailing space is not empty, and the scanner would read it as unknown; the push refuses it as written.
acct="1111""22223333"
before=$failures
for v in "$acct " "${acct}0" "acct-$acct"; do
	out="$(env PATH="$WORK/wfbin:$PATH" EVENT=push LAB_ACCOUNT="$v" bash -euo pipefail -c "$step" 2>&1)"
	(($? != 0)) && [[ "$out" == *"::error::"*"LAB_ACCOUNT_ID"* && "$out" != *"scanned account="* && "$out" != *"$acct"* ]] ||
		bad "push, malformed account (${#v} chars): $out"
done
((failures == before)) && ok "a push with a malformed account fails before scanning, without printing it"
out="$(env PATH="$WORK/wfbin:$PATH" EVENT=pull_request LAB_ACCOUNT= bash -euo pipefail -c "$step" 2>&1)"
(($? == 0)) && [[ "$out" == *"scanned account="* && "$out" != *known* ]] &&
	ok "a fork's pull request runs the pattern scan without the account" || bad "fork pr: $out"

echo
if ((failures)); then
	echo "check-evidence-identifiers (test): $failures failure(s)" >&2
	exit 1
fi
echo "check-evidence-identifiers (test): every check passed"
