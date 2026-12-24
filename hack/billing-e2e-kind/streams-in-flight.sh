# How many of the load's attempts in directory $1 a fault can still cut: each has received a content chunk, has not
# received [DONE], and its wget has not exited.
# Run inside the client Pod by hack/billing-e2e-kind.sh with busybox sh, and by test_long_streams.py beside this file.
# A count of attempts with content alone also counts streams that already finished, and on EKS that count reached
# 8 of 8 after every stream had ended, so the fault landed on nothing and both cut cells were not exercised.
# The exit check is there because a stream the network dropped has no [DONE] either, and no fault can cut it again.
d=$1
n=0
for f in "$d"/*.body; do
  [ -e "$f" ] || continue
  i=${f##*/}
  i=${i%.body}
  grep -q '"content":"[^"]' "$f" 2>/dev/null || continue
  grep -q '^data: \[DONE\]' "$f" 2>/dev/null && continue
  cat "$d"/exit.* 2>/dev/null | grep -q "^$i " && continue
  n=$((n + 1))
done
echo "$n"
