#!/bin/bash
# Offline rehearsal of the #719 kit: the whole plan against fake engines, clean and with one fault at a time.
# Nothing here buys or launches anything; no number it prints is a result.
#   PY=/path/to/python-with-aiohttp bash experiments/pd-719/test/rehearse.sh [OUTDIR]
# Each fault must change the outcome it targets, or the rehearsal fails: a check that cannot fail is worse than none.
set -uo pipefail
HERE=$(cd "$(dirname "$0")" && pwd)
KIT=$HERE/../kit
PY=${PY:?set PY to a Python 3.12 with aiohttp 3.14}
OUT=${1:-$(mktemp -d)}
mkdir -p "$OUT"
fail=0
check() { if eval "$2"; then echo "ok   $1"; else echo "FAIL $1"; fail=1; fi; }
q() { "$PY" -I -c "import json,sys; d=json.load(open(sys.argv[1])); print(eval(sys.argv[2]))" "$@"; }

"$PY" -I "$HERE/test_kit.py" > "$OUT/unit.txt" 2>&1; check "unit tests" "[ $? = 0 ]"

run_pilot() { local d=$OUT/$1; shift; "$PY" -I "$KIT/plan.py" --stage pilot --mode offline --out "$d" --budget-s 3000 --port-base 18000 \
  --ladder-a 15 --ladder-b 30 "$@" > "$d.stdout" 2>&1; echo $?; }

rc=$(run_pilot pilot); check "clean pilot exits 0" "[ $rc = 0 ]"
check "clean pilot: both blocks go" "[ \"\$(q $OUT/pilot/pilot.json \"[d['go'][b]['go'] for b in 'AB']\")\" = '[True, True]' ]"
check "clean pilot: PD11 and PD31 gates PASSED" \
  "[ \"\$(q $OUT/pilot/pilot.json \"sorted(v['word'] for v in d['gates'].values())\")\" = \"['PASSED', 'PASSED']\" ]"
"$PY" -I "$KIT/score.py" registration "$OUT/pilot" > "$OUT/registration.json"
for s in 1 2 3; do
  "$PY" -I "$KIT/plan.py" --stage main --seed $s --registration "$OUT/registration.json" --mode offline \
    --out "$OUT/main$s" --budget-s 3000 --port-base 18000 > "$OUT/main$s.stdout" 2>&1
  check "main seed $s exits 0" "[ $? = 0 ]"
done
"$PY" -I "$KIT/score.py" rules "$OUT/registration.json" "$OUT/main1" "$OUT/main2" "$OUT/main3" --price=3.34 > "$OUT/rules.json"
check "rules scored" "[ -s $OUT/rules.json ]"
for s in 1 2 3; do
  check "main seed $s ran the whole grid (12 cells)" "[ \$(ls $OUT/main$s/cells/*.json | grep -vc samples) = 12 ]"
done
check "every main cell valid" "[ \"\$(q $OUT/rules.json \"all(c is not None and c['valid'] for b in d['blocks'].values() for cs in b.get('cells',{}).values() for c in cs.values())\")\" = True ]"

# Faults: each must be seen.
rc=$(run_pilot no_kv --fault producer:no_kv)
check "no_kv: PD11 gate REMOTE TRANSFER FAILED" "[ \"\$(q $OUT/no_kv/pilot.json \"d['gates']['PD11 cuda']['word']\")\" = 'REMOTE TRANSFER FAILED' ]"
check "no_kv: block A does not go" "[ \"\$(q $OUT/no_kv/pilot.json \"d['go']['A']['go']\")\" = False ]"
rc=$(run_pilot wrong --fault consumer:wrong_tokens)
check "wrong_tokens: OUTPUT MISMATCH" "[ \"\$(q $OUT/wrong/pilot.json \"d['gates']['PD11 cuda']['word']\")\" = 'OUTPUT MISMATCH' ]"
rc=$(run_pilot nonixl --fault consumer:no_nixl)
check "no_nixl: NOT CONFIRMABLE" "[ \"\$(q $OUT/nonixl/pilot.json \"d['gates']['PD11 cuda']['word']\")\" = 'NOT CONFIRMABLE' ]"
rc=$(run_pilot failx --fault consumer:fail_transfer)
check "fail_transfer: REMOTE TRANSFER FAILED" "[ \"\$(q $OUT/failx/pilot.json \"d['gates']['PD11 cuda']['word']\")\" = 'REMOTE TRANSFER FAILED' ]"
rc=$(run_pilot short --fault agg:short_output)
check "short_output: the pilot stops at the SLO requests, before any ladder" \
  "[ \"\$(q $OUT/short/pilot.json \"'SLO requests' in (d['stopped'] or '') and 'ladders' not in d\")\" = True ]"
"$PY" -I "$KIT/plan.py" --stage main --seed 1 --registration "$OUT/registration.json" --mode offline --out "$OUT/stall" \
  --budget-s 3000 --port-base 18000 --fault consumer:stall > "$OUT/stall.stdout" 2>&1
check "stall: a PD11 cell's worst-gap p99 is at least 1.5 s" \
  "[ \"\$(\"$PY\" -I -c \"import json,glob; print(any((json.load(open(p))['summary']['worst_gap_p99'] or 0) >= 1.5 for p in glob.glob('$OUT/stall/cells/PD11-*.json')))\")\" = True ]"
echo "rehearsal records: $OUT"
exit $fail
