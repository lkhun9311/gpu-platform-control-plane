#!/bin/bash
# SGLang unified allocator profile_range patch: an ITL A/B on one A10G, for hack/gpu-kit-session.sh (INSTANCE_TYPE=g5.2xlarge).
# Spec: storage commit 7bdd4052, open-source/contributions/sglang/unified-memory-host-sync/2026-12-07-profile-range-itl-spec.md.
# The session runs this unmodified as root with OUT set; analyze.py applies the spec's pass rule to OUT afterwards, on a CPU.
#
# WHAT RUNS.
# The image, the 55a0b6d1c overlay, the ShareGPT file and the server flags are stage 1 arm B's (hack/sglang-um-stage1/run.sh), qwen tiny only.
# Both arms run --enable-unified-memory.
# U0 is 55a0b6d1c as is; U1 is the same tree with profile-range.patch, which touches only band.py, chain.py and id_space.py under mem_cache/kv/alloc.
# The three U1 files ship in patched/, made by `git apply profile-range.patch` on 55a0b6d1c; the three U0 files come from the 55a0b6d1c tarball.
# Before each server start the arm's three files are copied into the checkout and held to their sha256, so a start cannot run the other arm's code.
#
# ORDER, AND WHAT IS CUT.
# Six server starts in the spec's order U0 U1 U1 U0 U0 U1, each one rep of each arm: one discarded warm-up, then C=64 and C=1 timed reps.
# No profiler is attached.
# Before each start the kit checks that the start still fits, from the step times it has measured so far, and stops cleanly if not.
set -uo pipefail
HERE=$(cd "$(dirname "$0")" && pwd)
OUT=${OUT:?OUT must be set}
for v in IMG SRC_SHA ROOT; do [ -z "${!v+x}" ] || { echo "$v is set in the environment; the kit's pins are fixed" >&2; exit 1; }; done

IMG=lmsysorg/sglang@sha256:5fc79a341f50727b1f397d1eaba4081278bab263eb26b59f5f49fcb605114e22
IMG_TAG=nightly-dev-20261206-291fbfcc
IMG_COMMIT=291fbfccf25aa22cf2237de75536bd8eb658bb38
SRC_SHA=55a0b6d1cd7b34c08e11d79f29fad50d4e6572df
SRC_TREE_SHA=03898e56cedb1d3f73f368a92db3ada9fc000b3faa88919d7c6660672a9dd524
SRC_TREE_FILES=7469
SHAREGPT_REPO=anon8231489123/ShareGPT_Vicuna_unfiltered
SHAREGPT_REV=192ab2185289094fc556ec8ce5ce1e8e587154ca
SHAREGPT_FILE=ShareGPT_V3_unfiltered_cleaned_split.json
SHAREGPT_SHA=35f0e213ce091ed9b9af2a1f0755e9d39f9ccec34ab281cd4ca60d70f6479ba4
SHORT=qwen
REPO=yujiepan/qwen3.5-tiny-random
REV=3a13bbea23b6df303d83c6127b4a40f1260598d5
WSHA=79ff9b96408d5cb72557878c56de1df2db583b830fa4ad88d0e456dbdfd188dd
ALLOC=python/sglang/srt/mem_cache/kv/alloc
# file U0-sha256 U1-sha256
FILES="band.py 751fffb7dec0a632d1e96b912a1a4fb4817f71f41f741d46a76546fa77c4b8f2 983610d7b5b06a34f787bee0aca07b228b8e5bb997f36d89993ee2c08a5e507b
chain.py bc157e27b3d2175a902f270a6373d8d6dcdd7a407e5ad27e144b88d8a0b6cb3d 727e1bd2f6667f9d54a499ee426d05281d9b9a19d44c4fb0e66a02cc5e6b694a
id_space.py de80cddfa18bb2c5232fc187edc3a3e76c8e7034b2e06b0562b0bfa38ad11935 8a9a69f7f9458830f4ef13fe7870d1089b8eb0b5e6da112b91d715bf1a315ca4"
ROOT=${KIT_DRY_RUN_ROOT:-/opt/um}
CTR=umk
PORT=30000
DOCKER=${KIT_DOCKER:-docker}
NVSMI=${KIT_NVSMI:-nvidia-smi}
DST=/sgl-workspace/sglang

START=$(date +%s)
mkdir -p "$OUT" || exit 1
: > "$OUT/status.txt"
# The session writes LaunchTime beside OUT before the kit starts, and on a one-GPU type stops the kit at LaunchTime plus 4,800 s.
L=$(sed -n 's/^launch_time_epoch=//p' "$OUT/../instance-provenance.txt" 2>/dev/null | head -1)
if [[ ${L:-} =~ ^[0-9]+$ ]] && [ "$L" -le "$START" ] && [ $(( START - L )) -lt 900 ]; then
  DL=$(( L + 4800 - 75 ))
else
  # Without LaunchTime the kit counts from its own start, which comes at most the 300 s bring-up after LaunchTime.
  DL=$(( START + 4800 - 300 - 75 ))
fi
[ -n "${KIT_DEADLINE_S:-}" ] && DL=$(( START + KIT_DEADLINE_S ))

log() { echo "$(date -u +%Y-%m-%dT%H:%M:%SZ) t=$(( $(date +%s) - START )) left=$(( DL - $(date +%s) )) $*" | tee -a "$OUT/status.txt"; }
left() { echo $(( DL - $(date +%s) )); }
bound() { local l=$(( $(left) - 20 )); [ "$l" -lt "$1" ] && echo $(( l > 1 ? l : 1 )) || echo "$1"; }
finish() {
  $DOCKER rm -f "$CTR" > /dev/null 2>&1
  ( cd "$OUT" && find . -type f ! -name SHA256SUMS | LC_ALL=C sort | xargs -d '\n' sha256sum > SHA256SUMS )
}
stop() { log "STOPPED: $*"; echo "$*" > "$OUT/STOPPED"; finish; exit 3; }
log "kit start; deadline $(date -u -d "@$DL" +%Y-%m-%dT%H:%M:%SZ) (launch_time_epoch=${L:-unread})"

# ---------------------------------------------------------------- environment, pull, overlay, downloads
mkdir -p "$OUT/env" "$ROOT/models" "$ROOT/data" "$ROOT/src" "$ROOT/hf" || stop "cannot create directories"
{ $NVSMI; $NVSMI -q; } > "$OUT/env/nvidia-smi.txt" 2>&1
{ uname -a; nproc; free -m; df -h /; } > "$OUT/env/host.txt" 2>&1
log "pull $IMG ($IMG_TAG)"
timeout --kill-after=15 "$(bound 1500)" $DOCKER pull "$IMG" > "$OUT/env/pull.log" 2>&1 || stop "pull failed"
$DOCKER image inspect "$IMG" --format '{{json .RepoDigests}} {{json .Config.Labels}}' > "$OUT/env/image-identity.txt" 2>&1
grep -q "$IMG_COMMIT" "$OUT/env/image-identity.txt" || stop "the image's labels do not name $IMG_COMMIT"
log "pulled"

log "fetch sglang $SRC_SHA"
timeout "$(bound 180)" curl -fsSL -o "$ROOT/src.tgz" "https://codeload.github.com/sgl-project/sglang/tar.gz/$SRC_SHA" > "$OUT/env/src-fetch.log" 2>&1 ||
  stop "the source tarball fetch failed"
sha256sum "$ROOT/src.tgz" > "$OUT/env/src-tarball.sha256"
tar -xzf "$ROOT/src.tgz" -C "$ROOT/src" "sglang-$SRC_SHA/python/sglang" "sglang-$SRC_SHA/python/pyproject.toml" || stop "the source tarball did not extract"
SRC=$ROOT/src/sglang-$SRC_SHA

$DOCKER rm -f "$CTR" > /dev/null 2>&1
$DOCKER run -d --init --name "$CTR" --gpus all --ipc host --network host --shm-size 16g \
  -e HF_HOME="$ROOT/hf" -e PYTHONDONTWRITEBYTECODE=1 \
  -v "$ROOT:$ROOT" -v "$OUT:/out" -v "$HERE:/kit:ro" \
  --entrypoint sleep "$IMG" infinity > "$OUT/env/container-id.txt" 2>&1 || stop "the container did not start"
cx() { $DOCKER exec "$CTR" bash -c "$1"; }
cxt() { timeout --kill-after=10 "$1" $DOCKER exec "$CTR" bash -c "$2"; }
timeout "$(bound 180)" $DOCKER exec "$CTR" python3 /kit/overlay.py "$SRC/python/sglang" "$DST/python/sglang" \
  "$SRC_TREE_SHA" "$SRC_TREE_FILES" /out/env/overlay.txt > "$OUT/env/overlay.log" 2>&1 || stop "the overlay failed: $(tail -1 "$OUT/env/overlay.log")"
cx "cmp $SRC/python/pyproject.toml $DST/python/pyproject.toml && echo pyproject_same=yes || echo pyproject_same=no" > "$OUT/env/pyproject.txt" 2>&1
cxt "$(bound 60)" "python3 -c 'import sglang, sglang.srt.server_args as s; print(sglang.__file__); print(getattr(sglang, \"__version__\", \"?\"))'" \
  > "$OUT/env/import.txt" 2>&1 || stop "sglang does not import after the overlay"
grep -q "^$DST/python/sglang/__init__.py" "$OUT/env/import.txt" || stop "sglang imports from $(head -1 "$OUT/env/import.txt"), not the overlaid checkout"
log "overlay ok: $(head -1 "$OUT/env/overlay.log")"
cxt "$(bound 120)" "
  echo build_commit=\$SGLANG_BUILD_COMMIT image_tag=\$SGLANG_IMAGE_TAG
  python3 --version; nvidia-smi --query-gpu=name,driver_version,memory.total --format=csv
  uv pip freeze --python /opt/sglang/bin/python 2>/dev/null || python3 -m pip freeze
" > "$OUT/env/versions.txt" 2>&1

# U1's change against U0, as the spec asks: git diff --stat between the tarball's three files and the shipped patched ones.
while read -r f _ _; do
  cx "git diff --no-index --stat=200 $SRC/$ALLOC/$f /kit/patched/$f; true"
done <<< "$FILES" > "$OUT/env/u1-diff-stat.txt" 2>&1
cp "$HERE/profile-range.patch" "$OUT/env/profile-range.patch"

log "fetch the model and the ShareGPT file"
cxt "$(bound 240)" "python3 -c \"
from huggingface_hub import snapshot_download
print(snapshot_download('$REPO', revision='$REV', local_dir='$ROOT/models/$SHORT'))\"" > "$OUT/env/model-$SHORT.log" 2>&1 || stop "the $SHORT download failed"
have=$(sha256sum "$ROOT/models/$SHORT/model.safetensors" | cut -d' ' -f1)
[ "$have" = "$WSHA" ] || stop "$SHORT weights are $have, not $WSHA"
cxt "$(bound 300)" "python3 -c \"
from huggingface_hub import hf_hub_download
print(hf_hub_download('$SHAREGPT_REPO', '$SHAREGPT_FILE', repo_type='dataset', revision='$SHAREGPT_REV', local_dir='$ROOT/data'))\"" \
  > "$OUT/env/sharegpt.log" 2>&1 || stop "the ShareGPT download failed"
DATASET=$ROOT/data/$SHAREGPT_FILE
[ "$(sha256sum "$DATASET" | cut -d' ' -f1)" = "$SHAREGPT_SHA" ] || stop "the ShareGPT file does not match $SHAREGPT_SHA"
log "downloads ok"

# ---------------------------------------------------------------- arms
# use_arm ARM: copies the arm's three files into the checkout and checks every one by sha256; a mismatch stops the run.
use_arm() {
  local arm=$1 f s0 s1 want src have
  while read -r f s0 s1; do
    if [ "$arm" = U0 ]; then src=$SRC/$ALLOC/$f; want=$s0; else src=/kit/patched/$f; want=$s1; fi
    cx "cp $src $DST/$ALLOC/$f && rm -f $DST/$ALLOC/__pycache__/${f%.py}.*.pyc" || stop "copying $arm's $f failed"
    have=$(cx "sha256sum $DST/$ALLOC/$f" | cut -d' ' -f1)
    [ "$have" = "$want" ] || stop "$arm's $f is $have in the checkout, not $want"
    echo "$arm $f $have" >> "$OUT/env/arm-files.txt"
  done <<< "$FILES"
  # The patch imports profile_range; U1's imports are checked here, before the server would fail on them.
  cxt "$(bound 60)" "python3 -c 'import sglang.srt.mem_cache.kv.alloc.band, sglang.srt.mem_cache.kv.alloc.chain, sglang.srt.mem_cache.kv.alloc.id_space'" \
    > "$OUT/env/import-$arm.txt" 2>&1 || stop "$arm's allocator modules do not import: $(tail -1 "$OUT/env/import-$arm.txt")"
}

# ---------------------------------------------------------------- servers and benches
# Step times: stage 1's qwen arm B measurements until a step is measured here, then the largest measurement.
EST_START=170; EST_WARM=30; EST_C64=40; EST_C1=80; EST_STOP=25
raise() { [ "$2" -gt "${!1}" ] && printf -v "$1" '%s' "$2"; }
FLAGS="--tp 1 --attention-backend triton --mamba-backend triton --mem-fraction-static 0.8 --max-running-requests 64 --port $PORT --enable-unified-memory"
srv_stop() {
  local t0=$(date +%s)
  cx "pg=\$(cat $ROOT/server.pid 2>/dev/null); [ -n \"\$pg\" ] && kill -TERM -- -\$pg 2>/dev/null
      for i in \$(seq 30); do kill -0 -- -\$pg 2>/dev/null || break; sleep 1; done
      kill -KILL -- -\$pg 2>/dev/null; pkill -KILL -f 'sglang[.]launch_server|sglang[:][:]' 2>/dev/null; rm -f $ROOT/server.pid; true" > /dev/null 2>&1
  for _ in $(seq 30); do
    [ -z "$($NVSMI --query-compute-apps=pid --format=csv,noheader 2>/dev/null)" ] && ! curl -s -o /dev/null "http://127.0.0.1:$PORT/health" && break
    sleep 1
  done
  raise EST_STOP $(( $(date +%s) - t0 ))
}
srv_start() {
  local logf=$1 t0 pid
  t0=$(date +%s)
  cx "cd $ROOT && setsid nohup python3 -m sglang.launch_server --model-path $ROOT/models/$SHORT $FLAGS > $logf 2>&1 < /dev/null & echo \$! > $ROOT/server.pid"
  local lim=$(bound 420)
  while [ $(( $(date +%s) - t0 )) -lt "$lim" ]; do
    curl -sf -o /dev/null "http://127.0.0.1:$PORT/health" && { raise EST_START $(( $(date +%s) - t0 )); return 0; }
    pid=$(cx "cat $ROOT/server.pid" 2>/dev/null)
    cx "kill -0 $pid" 2>/dev/null || return 1
    sleep 3
  done
  return 1
}
bench() {  # C N FILE SECS
  cx "cd $ROOT && timeout --kill-after=10 $4 python3 -m sglang.benchmark.serving --backend sglang --port $PORT \
      --dataset-name random --dataset-path $DATASET --random-input-len 512 --random-output-len 256 --random-range-ratio 1.0 \
      --max-concurrency $1 --num-prompts $2 --seed 1 --disable-tqdm --output-file $3" > "$OUT/${3#/out/}.log" 2>&1
}
nprompts() { local n=$(( 8 * $1 )); [ "$n" -lt 64 ] && n=64; echo "$n"; }
timed() {  # ARM C REP
  local est=EST_C$2 t0 rc
  mkdir -p "$OUT/$1/c$2"
  t0=$(date +%s)
  bench "$2" "$(nprompts "$2")" "/out/$1/c$2/rep$3.json" "$(bound $(( 3 * ${!est} + 120 )))"
  rc=$?
  raise "$est" $(( $(date +%s) - t0 ))
  log "$1 c$2 rep$3 exit=$rc $(( $(date +%s) - t0 ))s"
}

RC_OVERALL=0
for s in U0:1 U1:1 U1:2 U0:2 U0:3 U1:3; do
  arm=${s%:*}; rep=${s#*:}
  need=$(( EST_START + EST_WARM + EST_C64 + EST_C1 + EST_STOP + 60 ))
  if [ $(( $(left) - 30 )) -lt "$need" ]; then log "CUT: $arm rep$rep and later starts ($need s needed)"; RC_OVERALL=3; break; fi
  mkdir -p "$OUT/$arm"
  use_arm "$arm"
  log "$arm rep$rep: start ($FLAGS)"
  if ! srv_start "/out/$arm/server-rep$rep.log"; then
    log "REFUSED: $arm rep$rep did not start: $(grep -m1 -iE 'error|assert|refus' "$OUT/$arm/server-rep$rep.log" | cut -c1-300)"
    srv_stop; RC_OVERALL=3; continue
  fi
  log "$arm rep$rep: up"
  t0=$(date +%s)
  bench 64 64 "/out/$arm/warmup-rep$rep.json" "$(bound 240)"
  raise EST_WARM $(( $(date +%s) - t0 ))
  timed "$arm" 64 "$rep"
  timed "$arm" 1 "$rep"
  srv_stop
  log "$arm rep$rep: stopped; estimates start=$EST_START warm=$EST_WARM c64=$EST_C64 c1=$EST_C1 stop=$EST_STOP"
done
log "done; exit $RC_OVERALL (3 means something was cut or refused)"
finish
exit "$RC_OVERALL"
