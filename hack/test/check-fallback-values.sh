#!/usr/bin/env bash
# Checks that a value read through a pipeline is either the value or the fallback, never both and never neither.
#   1. The queue study's device sampler records a scrape that failed as SCRAPE_FAILED, and keeps no rows of it.
#   2. The drill's fault injection takes the next offset when reading the last one fails after it was printed.
# Mutations that turn this red: pipe curl straight into grep in the sampler again, or restore `|| echo 0` in dcgm_inject.
set -uo pipefail
REPO=$(cd "$(dirname "$0")/../.." && pwd)
TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT
fail=0
ok() { echo "ok: $*"; }
bad() { echo "FAIL: $*"; fail=1; }
mkdir -p "$TMP/bin"

# The sampler runs on the instance, so its loop body is taken out of the user-data and run against a stand-in curl.
body=$(sed -n '/^      ts=\$(date -u +%s)$/,/^      sleep 2$/p' "$REPO/hack/queuelab-gpu-session.sh" | sed "s|/tmp/|$TMP/|g; /^      sleep 2\$/d")
[ "$(grep -c SCRAPE_FAILED <<<"$body")" = 1 ] || { echo "FAIL: the sampler's loop body was not found, so nothing was checked"; exit 1; }
cat >"$TMP/bin/curl" <<'STUB'
#!/usr/bin/env bash
out=/dev/stdout
while [ $# -gt 0 ]; do [ "$1" = -o ] && out=$2; shift; done
case "$CURL_MODE" in
  down) exit 7 ;;
  empty) echo 'DCGM_FI_DEV_FB_USED{gpu="0"} 1' >"$out" ;;
  *) printf 'DCGM_FI_DEV_GPU_UTIL{gpu="%s"} 50\n' 0 1 >"$out" ;;
esac
[ "$CURL_MODE" != cut ] || exit 18
STUB
chmod +x "$TMP/bin/curl"
# sample MODE OPTION: the kinds of row one pass writes, with pipefail as OPTION sets it.
# The user-data runs without pipefail today, and the record must not depend on that.
sample() {
  rm -f "$TMP/device-util.tsv"
  CURL_MODE=$1 SAMPLER_URL=http://x PATH="$TMP/bin:$PATH" bash "$2" pipefail -c "$body" 2>/dev/null
  cut -f2 "$TMP/device-util.tsv" 2>/dev/null | cut -d'{' -f1 | paste -sd' '
}
for opt in +o -o; do
  for want in "up:DCGM_FI_DEV_GPU_UTIL DCGM_FI_DEV_GPU_UTIL" down:SCRAPE_FAILED cut:SCRAPE_FAILED empty:SCRAPE_FAILED; do
    got=$(sample "${want%%:*}" "$opt")
    [ "$got" = "${want#*:}" ] && ok "sampler, pipefail $opt, exporter ${want%%:*}: $got" ||
      bad "sampler, pipefail $opt, exporter ${want%%:*}: recorded '$got', want '${want#*:}'"
  done
done

# inject MODE: the offset dcgm_inject sends after 900 was stored.
printf '#!/usr/bin/env bash\n[ "${1:-}" != exec ] || printf "%%s\\n" "$*" >>"%s"\n' "$TMP/sent" >"$TMP/bin/docker"
cat >"$TMP/bin/cat" <<'STUB'
#!/usr/bin/env bash
/bin/cat "$@" || exit 1
[ "$CAT_MODE" != fails-after ]
STUB
chmod +x "$TMP/bin/docker" "$TMP/bin/cat"
inject() {
  rm -f "$TMP/sent"
  (cd "$REPO" && PATH="$TMP/bin:$PATH" CAT_MODE=$1 DRILL_STATE="$TMP/state" bash -c \
    'set -uo pipefail; . hack/drill/lib.sh; sim_ip() { echo 192.0.2.1; }; dcgm_inject n1 230 79' >/dev/null 2>&1)
  grep -o 'offset=.*' "$TMP/sent" 2>/dev/null
}
rm -rf "$TMP/state"
got=$(inject reads)
[ "$got" = offset=900 ] && ok "the first injection takes offset 900" || bad "the first injection sent '$got', want offset=900"
got=$(inject reads)
[ "$got" = offset=1800 ] && ok "the second takes a larger one" || bad "the second injection sent '$got', want offset=1800"
got=$(inject fails-after)
[ "$got" = offset=2700 ] && ok "a read that failed after printing still gives one offset" ||
  bad "after a read that failed late the injection sent '$got', want offset=2700"

if [ "$fail" != 0 ]; then echo "check-fallback-values: FAILED"; exit 1; fi
