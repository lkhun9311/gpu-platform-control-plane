#!/usr/bin/env bash
# check-collector-export.sh: what export_collector (hack/eks-serve/gpu-case/collector-lib.sh) leaves of a stopped
# study's rows, for each case its header names.
#
# The collector holds the only copy of a stopped cell's live rows, and the session destroys it with the cluster.
# Four findings of one kind in this export each lost or misdescribed rows in one combination of stop, earlier copy,
# copy result and time, so every combination is a row of the table below rather than one test per finding.
#
# Each row runs the library's export against a collector that is a local directory: the listing runs the library's own
# script there, and a copy is a local copy that can fail or come back short.
# The replay's stop is the row's answer, and the clock jumps to the export's end during the listing when no time is left.
set -uo pipefail

cd "$(dirname "$0")/../.." || exit 1
LIB="${COLLECTOR_LIB:-hack/eks-serve/gpu-case/collector-lib.sh}"
fails=0
ok() { echo "   ok: $*"; }
bad() {
	echo "   FAIL: $*"
	fails=$((fails + 1))
}
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT
mkdir -p "$WORK/bin"
cat >"$WORK/bin/date" <<'EOF'
#!/usr/bin/env bash
if [[ "$*" == "+%s" ]]; then cat "$FAKE_CLOCK"; else exec /usr/bin/date "$@"; fi
EOF
chmod +x "$WORK/bin/date"

rows() {
	local i
	for ((i = 1; i <= $1; i++)); do printf 'row%d\n' "$i"; done
}

# run_row STOP EARLIER COPY TIME prints "RC PARTIAL ROWS": the export's status, whether PARTIAL is left, and how many
# rows the exported live-rows file holds.
# STOP: yes, the replay is confirmed stopped and the collector holds 3 rows; no, it is still appending and holds 4.
# EARLIER: none; partial, a PARTIAL export holding 2 rows; whole, an export confirmed stopped holding all 3.
# COPY: ok; fail, the copy exits non-zero after writing 1 row; short, it exits 0 with 1 row.
# TIME: yes; no, the clock reaches the export's end during the listing.
# A fifth argument replaces the collector's row count.
run_row() {
	local d="$WORK/$1-$2-$3-$4${5:+-$5}" rc held
	mkdir -p "$d/dest" "$d/study/cells" "$d/collector"
	echo 0 >"$d/clock"
	rows "${5:-$([[ $1 == yes ]] && echo 3 || echo 4)}" >"$d/collector/live-raw-c1.jsonl"
	echo "replay log" >"$d/collector/replay-c1.log"
	case "$2" in
	partial)
		rows 2 >"$d/dest/live-raw-c1.jsonl"
		echo "partial: earlier" >"$d/dest/PARTIAL"
		;;
	whole) rows 3 >"$d/dest/live-raw-c1.jsonl" ;;
	esac
	# An earlier export copied every file, the replay log beside the live rows.
	[[ $2 == none ]] || echo "replay log" >"$d/dest/replay-c1.log"
	PATH="$WORK/bin:$PATH" FAKE_CLOCK="$d/clock" STOP="$1" COPY="$3" TIME="$4" D="$d" timeout 60 bash -c '
		OUT=$D
		K_CAP=300
		CALL_END=1000
		. "$1"
		stop_replay() { [[ $STOP == yes ]]; }
		k() {
			echo "$*" >>"$D/calls"
			case "$*" in
			*"get pod collector"*) echo pod/collector ;;
			*"exec collector -- sh -c "*)
				[[ $TIME == no ]] && echo 1000 >"$FAKE_CLOCK"
				local script="${*: -1}"
				sh -c "${script//\/study/$D/collector}"
				;;
			*" cp collector:/study/"*)
				local src="${*: -2:1}" dst="${*: -1}"
				src="$D/collector/${src#collector:/study/}"
				case "$COPY" in
				ok) cp "$src" "$dst" ;;
				fail) head -1 "$src" >"$dst"; return 1 ;;
				faillive) [[ $src == */live-raw-* ]] && return 1; cp "$src" "$dst" ;;
				short) head -1 "$src" >"$dst" ;;
				esac
				;;
			*) return 1 ;;
			esac
		}
		export_collector ns "$D/dest" "$D/study" 1000
	' _ "$LIB" >>"$d/out" 2>&1
	rc=$?
	held=0
	[[ -e "$d/dest/live-raw-c1.jsonl" ]] && held=$(wc -l <"$d/dest/live-raw-c1.jsonl")
	echo "$rc $([[ -e "$d/dest/PARTIAL" ]] && echo PARTIAL || echo -) $held"
}

# STOP EARLIER COPY TIME -> RC PARTIAL ROWS, every combination, written out rather than derived, so the table states
# what the export guarantees and is not a second copy of its logic.
TABLE="$(
	cat <<'EOF'
yes none ok yes 0 - 3
yes none fail yes 1 - 0
yes none short yes 1 - 0
yes none ok no 3 - 0
yes none fail no 3 - 0
yes none short no 3 - 0
yes partial ok yes 0 - 3
yes partial fail yes 1 PARTIAL 2
yes partial short yes 1 PARTIAL 2
yes partial ok no 3 PARTIAL 2
yes partial fail no 3 PARTIAL 2
yes partial short no 3 PARTIAL 2
yes whole ok yes 0 - 3
yes whole fail yes 0 - 3
yes whole short yes 0 - 3
yes whole ok no 0 - 3
yes whole fail no 0 - 3
yes whole short no 0 - 3
no none ok yes 2 PARTIAL 4
no none fail yes 1 PARTIAL 0
no none short yes 1 PARTIAL 0
no none ok no 3 PARTIAL 0
no none fail no 3 PARTIAL 0
no none short no 3 PARTIAL 0
no partial ok yes 2 PARTIAL 4
no partial fail yes 1 PARTIAL 2
no partial short yes 1 PARTIAL 2
no partial ok no 3 PARTIAL 2
no partial fail no 3 PARTIAL 2
no partial short no 3 PARTIAL 2
no whole ok yes 2 PARTIAL 4
no whole fail yes 1 PARTIAL 3
no whole short yes 1 PARTIAL 3
no whole ok no 3 PARTIAL 3
no whole fail no 3 PARTIAL 3
no whole short no 3 PARTIAL 3
EOF
)"

echo "== export_collector, row by row"
while read -r stop earlier copy time want_rc want_partial want_rows; do
	[[ -n "$stop" ]] || continue
	got="$(run_row "$stop" "$earlier" "$copy" "$time" </dev/null)"
	want="$want_rc $want_partial $want_rows"
	name="stop $stop, earlier $earlier, copy $copy, time $time"
	[[ "$got" == "$want" ]] && ok "$name: $got" || bad "$name: got '$got', want '$want'"
done <<<"$TABLE"

echo "== a collector file shorter than the held copy"
# Rows only grow, so this is a collector that lost rows or was recreated; the copy is whole by its own listing, and the
# rows the held copy has beyond it would be lost by replacing it.
got="$(run_row yes partial ok yes 1 </dev/null)"
[[ "$got" == "1 PARTIAL 2" ]] && ok "the held 2 rows were kept over a 1-row copy: $got" || bad "a shrunk collector file: got '$got', want '1 PARTIAL 2'"

echo "== a failed copy does not cost the files after it"
got="$(run_row yes none faillive yes </dev/null)"
if [[ "$got" == "1 - 0" && -s "$WORK/yes-none-faillive-yes/dest/replay-c1.log" ]]; then
	ok "the live rows' copy failed, the replay log after it was still copied, and the export reports 1"
else
	bad "after a failed live rows' copy: '$got', replay log $([[ -s "$WORK/yes-none-faillive-yes/dest/replay-c1.log" ]] && echo copied || echo missing)"
fi

if ((fails > 0)); then
	echo "check-collector-export: $fails check(s) failed"
	exit 1
fi
echo "check-collector-export: every check passed"
