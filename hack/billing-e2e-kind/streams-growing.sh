# How many of the load's attempts in directory $1 received more content within the last $2 seconds (default 1).
# Run inside the client Pod by hack/billing-e2e-kind.sh with busybox sh, just before a fault, and by test_long_streams.py.
# A stream that has content and no [DONE] may still be one the engine has stopped generating for, so a cut there would
# not be a cut during generation; only a count that rose shows that tokens were still arriving.
d=$1
count() {
  for f in "$d"/*.body; do
    [ -e "$f" ] || continue
    i=${f##*/}
    echo "${i%.body} $(grep -c '"content":"[^"]' "$f")"
  done
}
before=$(count)
sleep "${2:-1}"
count | {
  n=0
  while read -r i now; do
    was=$(echo "$before" | sed -n "s/^$i //p")
    [ "$now" -gt "${was:-0}" ] && n=$((n + 1))
  done
  echo "$n"
}
