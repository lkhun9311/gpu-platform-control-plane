# The client's load, run inside the client Pod by hack/billing-e2e-kind.sh with busybox sh and busybox wget.
# It is a file of its own so hack/billing-e2e-kind/test_long_streams.py can run the same bytes against the stub.
out=$1 n=$2 c=$3 prefix=$4 key=$5 model=$6 target=$7 maxtok=$8 dup=$9
# The index of the first attempt, so a second load can add its attempts beside a first one's under one prefix.
first=${10:-0}
n=$((first + n))
mkdir -p "$out"
w=0
while [ "$w" -lt "$c" ]; do
  (i=$((first + w))
  while [ "$i" -lt "$n" ]; do
    if [ "$dup" = 1 ]; then
      rid=$prefix-$((i / 2))
      case $((i % 2)) in 0) plen=4 ;; *) plen=400 ;; esac
    else
      rid=$prefix-$i
      case $((i % 4)) in 0) plen=4 ;; 1) plen=64 ;; 2) plen=400 ;; *) plen=1600 ;; esac
    fi
    content=$(head -c "$plen" /dev/zero | tr "\0" x)
    mt=""
    # A long stream asks for min_tokens equal to max_tokens, because vLLM otherwise ends it at end-of-sequence: on
    # 2026-12-13 Qwen2.5-3B answered in about 60 tokens with max_tokens 1500, and every cut cell's fault landed late.
    # The gateway's benchmark profile accepts min_tokens only equal to max_tokens, so this shape passes it too.
    [ "$maxtok" -gt 0 ] && mt=",\"max_tokens\":$maxtok,\"min_tokens\":$maxtok"
    body="{\"model\":\"$model\",\"messages\":[{\"role\":\"user\",\"content\":\"$content\"}],\"stream\":true,\"stream_options\":{\"include_usage\":true}$mt}"
    # Written before the request goes out, so one that ends with no response at all is still known to have been sent.
    echo "$i $rid" >>"$out/sent.$i"
    wget -S -T 120 -O "$out/$i.body" --header "Authorization: Bearer $key" --header "Content-Type: application/json" \
      --header "X-Request-Id: $rid" --post-data "$body" "$target" 2>"$out/$i.hdr"
    echo "$i $?" >>"$out/exit.$w"
    i=$((i + c))
  done) &
  w=$((w + 1))
done
wait
touch "$out/done"
