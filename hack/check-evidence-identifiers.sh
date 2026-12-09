#!/usr/bin/env bash
# Refuses an evidence archive that would publish the operator's identifiers, or that lists a file it does not commit.
#
#   hack/check-evidence-identifiers.sh --staged          # what the next commit adds (the pre-commit hook)
#   hack/check-evidence-identifiers.sh --range A...B     # what a pull request adds (CI)
#
# An evidence archive is a directory that holds SHA256SUMS or NOT-COMMITTED.sha256, as a paid session's copy does.
# Only files added or modified inside one are read, so the ECR pins the manifests carry elsewhere are not this check's business.
#
# It exists because gitleaks' default rules look for secrets, and these are not secrets.
# On 2026-12-08 the 2026-12-08 GPU case archive reached a pushed branch with the AWS account ID, the SSO role name,
# the home directory, the node names and the resource IDs in it, and the review that caught them ran only when the PR
# was opened, after four pushes.
# The same archive listed four files in SHA256SUMS that .gitignore kept out of the commit, so its checksums failed on a
# clean checkout while passing in the working tree.
set -uo pipefail

mode="${1:-}"
case "$mode" in
--staged)
	changed() { git diff --cached --name-status --no-renames -z; }
	read_file() { git show ":$1"; }
	exists() { git cat-file -e ":$1" 2>/dev/null; }
	files_under() { git ls-files -z -- "$1"; }
	;;
--range)
	range="${2:?--range needs A...B}"
	head="${range##*...}"
	changed() { git diff --name-status --no-renames -z "$range"; }
	read_file() { git show "$head:$1"; }
	exists() { git cat-file -e "$head:$1" 2>/dev/null; }
	files_under() { git ls-tree -r -z --name-only "$head" -- "$1"; }
	;;
*)
	echo "usage: $0 --staged | --range A...B" >&2
	exit 2
	;;
esac

# The archive a path belongs to: the nearest ancestor directory that holds SHA256SUMS or NOT-COMMITTED.sha256.
archive_of() {
	local d
	d="$(dirname "$1")"
	while [[ "$d" != "." && "$d" != "/" ]]; do
		if exists "$d/SHA256SUMS" || exists "$d/NOT-COMMITTED.sha256"; then
			# A cell's own SHA256SUMS sits inside the session's archive, so the outermost one is the archive.
			local outer
			outer="$(archive_of "$d")"
			echo "${outer:-$d}"
			return
		fi
		d="$(dirname "$d")"
	done
}

# Each kind is one extended regular expression.
# A private address is not here: it names nothing outside a destroyed VPC, and the archives' analyses need them.
kinds=(
	"aws account id|arn:aws:[a-z0-9-]+:[a-z0-9-]*:[0-9]{12}:|[0-9]{12}\.dkr\.ecr\.|\"Account\"[[:space:]]*:[[:space:]]*\"[0-9]{12}\"|s3://[A-Za-z0-9.-]*[0-9]{12}|[Aa]ccount[_ -]?([Ii][Dd])?[=: \"]{1,3}[0-9]{12}([^0-9]|$)"
	"home directory|/home/[A-Za-z0-9._-]+|/Users/[A-Za-z0-9._-]+"
	"sso role|AWSReservedSSO_"
	"ec2 host name|(^|[^A-Za-z0-9])ip-[0-9]{1,3}-[0-9]{1,3}-[0-9]{1,3}-[0-9]{1,3}([^0-9]|$)"
	"aws resource id|(^|[^A-Za-z0-9_-])(i|vpc|subnet|sg|eni|vol|nat|igw|rtb|eipalloc|acl|vpce)-([0-9a-f]{8}|[0-9a-f]{17})([^0-9a-f]|$)"
)

# The list is taken before the loop, so a git that cannot produce it stops the check instead of reading as nothing changed.
# --no-renames turns a move into a deletion and an addition, so a file moved into an archive is read like a new one.
# Names are read NUL-separated: git quotes a non-ASCII name otherwise, and a quoted name matched no archive and was skipped.
tmp="$(mktemp)"
trap 'rm -f "$tmp"' EXIT
if ! changed >"$tmp"; then
	echo "check-evidence-identifiers: git could not list the changes, so nothing was checked" >&2
	exit 2
fi
statuses=()
paths=()
while IFS= read -r -d '' st && IFS= read -r -d '' f; do
	statuses+=("$st")
	paths+=("$f")
done <"$tmp"

failures=0
declare -A archives=()
for i in "${!paths[@]}"; do
	status="${statuses[$i]}"
	f="${paths[$i]}"
	a="$(archive_of "$f")"
	[[ -n "$a" ]] || continue
	archives["$a"]=1
	# A deleted file has no content to read, but its archive's manifests must still list only what is committed.
	[[ "$status" == D ]] && continue
	# A gzipped file is read decompressed, because the rows an archive compresses are what would carry an identifier.
	# A .gz that does not decompress is refused rather than read as empty, which would pass every kind.
	if [[ "$f" == *.gz ]]; then
		if ! content="$(set -o pipefail; read_file "$f" 2>/dev/null | gzip -dc 2>/dev/null | tr -d '\0')"; then
			echo "FAIL: $f does not decompress, so its content could not be checked"
			failures=$((failures + 1))
			continue
		fi
	else
		content="$(read_file "$f" 2>/dev/null | tr -d '\0')"
	fi
	for k in "${kinds[@]}"; do
		name="${k%%|*}"
		re="${k#*|}"
		# The value is cut to its first four characters, so the refusal does not print what it refuses to publish.
		hits="$(grep -noE "$re" <<<"$content" | head -3 | sed -E 's/^([0-9]+):(.{0,4}).*/\1: \2…/')"
		if [[ -n "$hits" ]]; then
			while IFS= read -r h; do echo "FAIL: $f:$h ($name)"; done <<<"$hits"
			failures=$((failures + 1))
		fi
	done
done

# Every SHA256SUMS inside a touched archive is read, a cell's included, since each is checked on its own on a checkout.
for a in "${!archives[@]}"; do
	if ! files_under "$a" >"$tmp"; then
		echo "check-evidence-identifiers: git could not list $a, so its manifests were not checked" >&2
		exit 2
	fi
	while IFS= read -r -d '' m; do
		[[ "$m" == */SHA256SUMS || "$m" == SHA256SUMS ]] || continue
		d="$(dirname "$m")"
		while read -r _ p; do
			p="${p#./}"
			[[ -n "$p" ]] || continue
			# A study lists its rows as raw.jsonl and the archive commits them gzipped, which the scorers read in its place.
			if ! exists "$d/$p" && ! exists "$d/$p.gz"; then
				echo "FAIL: $m lists $p, which is not committed (a .gitignore rule may hide it: git add -f)"
				failures=$((failures + 1))
			fi
		done < <(read_file "$m")
	done <"$tmp"
done

if ((failures)); then
	echo "check-evidence-identifiers: $failures finding(s) in ${#archives[@]} evidence archive(s)" >&2
	echo "Replace the value with a placeholder (<account>, ~, node-a, vpc-redacted1), regenerate SHA256SUMS, and say so in the README." >&2
	exit 1
fi
echo "check-evidence-identifiers: ${#archives[@]} evidence archive(s) checked, nothing found"
