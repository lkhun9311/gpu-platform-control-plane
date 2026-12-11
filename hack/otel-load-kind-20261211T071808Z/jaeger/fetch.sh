#!/bin/sh
cd /jq || exit 1
missing=0
while read -r id; do
  [ -s "$id.json" ] && continue
  if wget -q -T 10 -O "$id.tmp" "http://jaeger:16686/api/traces/$id" 2>>fetch.err; then mv "$id.tmp" "$id.json"; else rm -f "$id.tmp"; missing=$((missing + 1)); fi
done <ids
echo "$missing"
