# shellcheck shell=sh
# The client's load for hack/meter-replicas/rehearse-kind.sh, run inside the client Pod with busybox sh and busybox wget.
# Each of c workers sends one streamed request after another until the file $out/stop exists.
# It writes one line before a request and one after it, so a request that ends with no answer is still known to be sent.
# The answer is reduced to the facts the scorer needs, because the bodies of a whole run would fill the Pod.
# It is a file of its own so test_meter.py can run the same bytes against a server of its own.
out=$1 c=$2 prefix=$3 key=$4 model=$5 target=$6 most=$7
mkdir -p "$out"
w=0
while [ "$w" -lt "$c" ]; do
  (n=0
  while [ ! -e "$out/stop" ] && [ "$(date +%s)" -lt "$most" ]; do
    rid=$prefix-$w-$n
    # Lengths that differ give the scorer token counts that differ, so two requests cannot stand in for each other.
    content=$(head -c $((4 + n % 7 * 40)) /dev/zero | tr "\0" x)
    body="{\"model\":\"$model\",\"messages\":[{\"role\":\"user\",\"content\":\"$content\"}],\"stream\":true,\"stream_options\":{\"include_usage\":true}}"
    start=$(date +%s)
    echo "{\"rid\":\"$rid\",\"sent\":$start}" >>"$out/worker.$w"
    wget -S -T 60 -O "$out/$w.body" --header "Authorization: Bearer $key" --header "Content-Type: application/json" \
      --header "X-Request-Id: $rid" --post-data "$body" "$target" 2>"$out/$w.hdr"
    rc=$?
    status=$(sed -n 's/^ *HTTP\/1\.[01] \([0-9]*\).*/\1/p' "$out/$w.hdr" | tail -n 1)
    done=$(grep -c '^data: \[DONE\]' "$out/$w.body" 2>/dev/null)
    usage=$(grep '"completion_tokens"' "$out/$w.body" 2>/dev/null | tail -n 1)
    in=$(echo "$usage" | sed -n 's/.*"prompt_tokens": *\([0-9]*\).*/\1/p')
    o=$(echo "$usage" | sed -n 's/.*"completion_tokens": *\([0-9]*\).*/\1/p')
    echo "{\"rid\":\"$rid\",\"start\":$start,\"end\":$(date +%s),\"exit\":$rc,\"status\":${status:-0},\"done\":${done:-0},\"input\":${in:-null},\"output\":${o:-null}}" >>"$out/worker.$w"
    rm -f "$out/$w.body"
    # A refused connection returns at once, and without this a killed replica would be answered by a burst of retries.
    [ "$rc" = 0 ] || sleep 0.2
    n=$((n + 1))
  done) &
  w=$((w + 1))
done
wait
echo "{\"end\":$(date +%s),\"workers\":$c}" >"$out/done"
