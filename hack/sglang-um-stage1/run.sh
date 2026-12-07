#!/bin/bash
# SGLang Unified Memory stage 1: a host-side profile on one A10G, for hack/gpu-kit-session.sh (INSTANCE_TYPE=g5.2xlarge).
# Spec: storage commit 3b7c85c4, open-source/contributions/sglang/unified-memory-host-sync/2026-12-07-stage1-a10g-spec.md.
# The session runs this unmodified as root with OUT set; analyze.py applies the spec's pass/fail rule to OUT afterwards, on a CPU.
#
# WHAT RUNS.
# The image is lmsysorg/sglang:nightly-dev-20261206-291fbfcc, pinned by its amd64 digest; no image was built from 55a0b6d1c itself.
# 291fbfcc is 16 commits before 55a0b6d1c, and those commits change no pyproject, sgl-kernel or other native source the server loads.
# The image installs /sgl-workspace/sglang/python editable, so overlay.py puts 55a0b6d1c's python/sglang files there and checks them by hash.
# Arm A is the default pools and arm B adds --enable-unified-memory; every server gets the spec's flags.
# The spec's `python -m sglang.bench_serving` does not exist at 55a0b6d1c; its benchmark is `python -m sglang.benchmark.serving`, with the same flags.
# The random dataset samples ShareGPT text, so that file is fetched once at a pinned revision and passed with --dataset-path.
#
# ORDER, AND WHAT IS CUT.
# Per model (qwen, then gemma), six server starts in the spec's arm order A B B A A B, each one rep of each arm.
# Each start: one discarded warm-up, the C=64 timed rep, then C=1 and C=16 timed reps when the budget allows.
# The first A start adds a py-spy capture at C=64, and the first B start py-spy captures at C=1 and C=64, each during its own bench run.
# After both models: one nsys capture per model, arm B, C=64, when the time left allows.
# Required work is the starts, the warm-ups, the C=64 reps and the py-spy captures; the C=1 reps come next, then nsys, then the C=16 reps.
# Before each optional step the kit checks that every remaining required step still fits, from the times it has measured so far.
# Every step is bounded by `timeout` against the kit deadline, and results are written as they are made, so a cut run keeps what it had.
set -uo pipefail
HERE=$(cd "$(dirname "$0")" && pwd)
OUT=${OUT:?OUT must be set}
for v in IMG SRC_SHA MODELS ROOT; do [ -z "${!v+x}" ] || { echo "$v is set in the environment; the kit's pins are fixed" >&2; exit 1; }; done

IMG=lmsysorg/sglang@sha256:5fc79a341f50727b1f397d1eaba4081278bab263eb26b59f5f49fcb605114e22
IMG_TAG=nightly-dev-20261206-291fbfcc
IMG_COMMIT=291fbfccf25aa22cf2237de75536bd8eb658bb38
SRC_SHA=55a0b6d1cd7b34c08e11d79f29fad50d4e6572df
# The aggregate of `find sglang -type f | LC_ALL=C sort | xargs sha256sum | sha256sum` over python/ at SRC_SHA, and its file count.
SRC_TREE_SHA=03898e56cedb1d3f73f368a92db3ada9fc000b3faa88919d7c6660672a9dd524
SRC_TREE_FILES=7469
SHAREGPT_REPO=anon8231489123/ShareGPT_Vicuna_unfiltered
SHAREGPT_REV=192ab2185289094fc556ec8ce5ce1e8e587154ca
SHAREGPT_FILE=ShareGPT_V3_unfiltered_cleaned_split.json
SHAREGPT_SHA=35f0e213ce091ed9b9af2a1f0755e9d39f9ccec34ab281cd4ca60d70f6479ba4
# short repo revision weights-sha256
MODELS="qwen yujiepan/qwen3.5-tiny-random 3a13bbea23b6df303d83c6127b4a40f1260598d5 79ff9b96408d5cb72557878c56de1df2db583b830fa4ad88d0e456dbdfd188dd
gemma yujiepan/gemma-4e-tiny-random 05578419ffa11d9496c28f1882bab071d20fdea9 032cdee368a3cf233b3ec293cff59bdbcf7d39a836d66b34f44337151da85fe0"
# A writable stand-in for /opt/um, for the offline dry run only.
ROOT=${KIT_DRY_RUN_ROOT:-/opt/um}
CTR=umk
PORT=30000
# A docker command stand-in for the offline dry run; empty on the instance.
DOCKER=${KIT_DOCKER:-docker}
NVSMI=${KIT_NVSMI:-nvidia-smi}

START=$(date +%s)
mkdir -p "$OUT" || exit 1
: > "$OUT/status.txt"
# The session writes LaunchTime into the record beside OUT before the kit starts, and on a one-GPU type stops the kit at LaunchTime plus 4,800 s.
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
# bound SECS: SECS, or what is left before the deadline less a margin for the summary, whichever is smaller, and at least 1.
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
# nsys's CPU sampling needs perf events, which the AMI's default paranoia level refuses.
sysctl -w kernel.perf_event_paranoid=1 > "$OUT/env/sysctl.txt" 2>&1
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

$DOCKER rm -f "$CTR" > /dev/null 2>&1
$DOCKER run -d --init --name "$CTR" --gpus all --ipc host --network host --shm-size 16g \
  --cap-add SYS_ADMIN --cap-add SYS_PTRACE --security-opt seccomp=unconfined \
  -e HF_HOME="$ROOT/hf" -e PYTHONDONTWRITEBYTECODE=1 \
  -v "$ROOT:$ROOT" -v "$OUT:/out" -v "$HERE:/kit:ro" \
  --entrypoint sleep "$IMG" infinity > "$OUT/env/container-id.txt" 2>&1 || stop "the container did not start"
cx() { $DOCKER exec "$CTR" bash -c "$1"; }
# cxt SECS CMD: cx bounded by timeout, which cannot run a shell function itself.
cxt() { timeout --kill-after=10 "$1" $DOCKER exec "$CTR" bash -c "$2"; }
timeout "$(bound 180)" $DOCKER exec "$CTR" python3 /kit/overlay.py "$ROOT/src/sglang-$SRC_SHA/python/sglang" /sgl-workspace/sglang/python/sglang \
  "$SRC_TREE_SHA" "$SRC_TREE_FILES" /out/env/overlay.txt > "$OUT/env/overlay.log" 2>&1 || stop "the overlay failed: $(tail -1 "$OUT/env/overlay.log")"
# The overlay replaces package files only, so the installed dependencies are the image's; their declaration must not have moved.
cx "cmp $ROOT/src/sglang-$SRC_SHA/python/pyproject.toml /sgl-workspace/sglang/python/pyproject.toml && echo pyproject_same=yes || echo pyproject_same=no" > "$OUT/env/pyproject.txt" 2>&1
cxt "$(bound 60)" "python3 -c 'import sglang, sglang.srt.server_args as s; print(sglang.__file__); print(getattr(sglang, \"__version__\", \"?\"))'" \
  > "$OUT/env/import.txt" 2>&1 || stop "sglang does not import after the overlay"
grep -q '^/sgl-workspace/sglang/python/sglang/__init__.py' "$OUT/env/import.txt" || stop "sglang imports from $(head -1 "$OUT/env/import.txt"), not the overlaid checkout"
log "overlay ok: $(head -1 "$OUT/env/overlay.log")"
cxt "$(bound 120)" "
  echo build_commit=\$SGLANG_BUILD_COMMIT image_tag=\$SGLANG_IMAGE_TAG
  nsys --version; py-spy --version; python3 --version; nvidia-smi --query-gpu=name,driver_version,memory.total --format=csv
  uv pip freeze --python /opt/sglang/bin/python 2>/dev/null || python3 -m pip freeze
" > "$OUT/env/versions.txt" 2>&1
log "versions recorded: $(grep -m1 -i 'nsight\|nsys' "$OUT/env/versions.txt" | tr -s ' ') / $(grep -m1 'py-spy' "$OUT/env/versions.txt")"

log "fetch models and the ShareGPT file"
while read -r short repo rev wsha; do
  cxt "$(bound 240)" "python3 -c \"
from huggingface_hub import snapshot_download
print(snapshot_download('$repo', revision='$rev', local_dir='$ROOT/models/$short'))\"" > "$OUT/env/model-$short.log" 2>&1 ||
    stop "the $short download failed"
  have=$(sha256sum "$ROOT/models/$short/model.safetensors" | cut -d' ' -f1)
  [ "$have" = "$wsha" ] || stop "$short weights are $have, not $wsha"
  ( cd "$ROOT/models/$short" && find . -type f -not -path './.cache/*' | LC_ALL=C sort | xargs -d '\n' sha256sum ) > "$OUT/env/model-$short.sha256"
done <<< "$MODELS"
cxt "$(bound 300)" "python3 -c \"
from huggingface_hub import hf_hub_download
print(hf_hub_download('$SHAREGPT_REPO', '$SHAREGPT_FILE', repo_type='dataset', revision='$SHAREGPT_REV', local_dir='$ROOT/data'))\"" \
  > "$OUT/env/sharegpt.log" 2>&1 || stop "the ShareGPT download failed"
DATASET=$ROOT/data/$SHAREGPT_FILE
[ "$(sha256sum "$DATASET" | cut -d' ' -f1)" = "$SHAREGPT_SHA" ] || stop "the ShareGPT file does not match $SHAREGPT_SHA"
log "downloads ok"

# ---------------------------------------------------------------- servers and benches
# Step times: guesses until a step is first measured, then the largest measurement, so the guesses never outlive the first real number.
EST_START=150; EST_WARM=30; EST_C64=60; EST_C1=120; EST_C16=45; EST_PROF=75; EST_STOP=25; EST_NSYS=330
declare -A MEASURED=()
raise() {
  local var=$1 val=$2
  if [ -z "${MEASURED[$var]:-}" ] || [ "$val" -gt "${!var}" ]; then printf -v "$var" '%s' "$val"; fi
  MEASURED[$var]=1
}
GEMMA_MAMBA=1
declare -A REFUSED=()

srv_flags() {  # short arm
  local f="--tp 1 --attention-backend triton"
  if [ "$1" = qwen ] || [ "$GEMMA_MAMBA" = 1 ]; then f="$f --mamba-backend triton"; fi
  f="$f --mem-fraction-static 0.8 --max-running-requests 64 --port $PORT"
  [ "$2" = B ] && f="$f --enable-unified-memory"
  echo "$f"
}
srv_stop() {
  local t0=$(date +%s)
  cx "pg=\$(cat $ROOT/server.pid 2>/dev/null); [ -n \"\$pg\" ] && kill -TERM -- -\$pg 2>/dev/null
      for i in \$(seq 30); do kill -0 -- -\$pg 2>/dev/null || break; sleep 1; done
      kill -KILL -- -\$pg 2>/dev/null; pkill -KILL -f 'sglang[.]launch_server|sglang[:][:]|nsys[ ]profile' 2>/dev/null; rm -f $ROOT/server.pid; true" > /dev/null 2>&1
  for _ in $(seq 30); do
    [ -z "$($NVSMI --query-compute-apps=pid --format=csv,noheader 2>/dev/null)" ] && ! curl -s -o /dev/null "http://127.0.0.1:$PORT/health" && break
    sleep 1
  done
  raise EST_STOP $(( $(date +%s) - t0 ))
}
# srv_start SHORT ARM LOG PREFIX: starts a server (PREFIX runs it under nsys), waits for /health; 0 up, 1 refused or not up in time.
srv_start() {
  local short=$1 arm=$2 logf=$3 prefix=${4:-} t0 pid
  t0=$(date +%s)
  cx "cd $ROOT && setsid nohup $prefix python3 -m sglang.launch_server --model-path $ROOT/models/$short $(srv_flags "$short" "$arm") \
      > $logf 2>&1 < /dev/null & echo \$! > $ROOT/server.pid"
  local lim=$(bound 420)
  while [ $(( $(date +%s) - t0 )) -lt "$lim" ]; do
    curl -sf -o /dev/null "http://127.0.0.1:$PORT/health" && { raise EST_START $(( $(date +%s) - t0 )); return 0; }
    pid=$(cx "cat $ROOT/server.pid" 2>/dev/null)
    cx "kill -0 $pid" 2>/dev/null || return 1
    sleep 3
  done
  return 1
}
# bench SHORT ARM C N FILE SECS: one bench run inside the container; the JSONL result goes to FILE.
bench() {
  local short=$1 arm=$2 c=$3 n=$4 file=$5 secs=$6
  cx "cd $ROOT && timeout --kill-after=10 $secs python3 -m sglang.benchmark.serving --backend sglang --port $PORT \
      --dataset-name random --dataset-path $DATASET --random-input-len 512 --random-output-len 256 --random-range-ratio 1.0 \
      --max-concurrency $c --num-prompts $n --seed 1 --disable-tqdm --output-file $file" > "${file#/out/}.log" 2>&1
}
nprompts() { local n=$(( 8 * $1 )); [ "$n" -lt 64 ] && n=64; echo "$n"; }
# timed SHORT ARM C REP: a timed rep, its duration folded into the estimate for that C.
timed() {
  local short=$1 arm=$2 c=$3 rep=$4 t0 rc est
  mkdir -p "$OUT/$short/$arm/c$c"
  est=EST_C$c
  t0=$(date +%s)
  ( cd "$OUT" && bench "$short" "$arm" "$c" "$(nprompts "$c")" "/out/$short/$arm/c$c/rep$rep.json" "$(bound $(( 3 * ${!est} + 120 )))" )
  rc=$?
  raise "$est" $(( $(date +%s) - t0 ))
  log "$short $arm c$c rep$rep exit=$rc $(( $(date +%s) - t0 ))s"
}
# pyspy SHORT ARM C: a py-spy capture of the scheduler while a bench at C is in flight; the bench is not timed and is cut after the capture.
pyspy() {
  local short=$1 arm=$2 c=$3 t0 d=$OUT/$1/$2/c$3 n
  mkdir -p "$d"
  t0=$(date +%s)
  n=$(( c == 1 ? 256 : 4096 ))
  ( cd "$OUT" && bench "$short" "$arm" "$c" "$n" "/out/$short/$arm/c$c/pyspy-load.json" "$(bound 70)" ) &
  local bpid=$!
  sleep 10
  cx "ps -eo pid,ppid,etimes,args | grep -i sglang | grep -v grep" > "$d/pyspy-processes.txt" 2>&1
  timeout "$(bound 70)" $DOCKER exec "$CTR" bash -c "pid=\$(pgrep -f 'sglang::scheduler' | head -1); echo scheduler_pid=\$pid
    py-spy record --native --rate 200 --duration 45 --pid \$pid --format raw -o /out/$short/$arm/c$c/pyspy.txt" > "$d/pyspy.log" 2>&1
  local rc=$?
  wait "$bpid"
  raise EST_PROF $(( $(date +%s) - t0 ))
  log "$short $arm c$c py-spy exit=$rc samples_file=$( [ -s "$d/pyspy.txt" ] && echo yes || echo no)"
}

SLOTS="A:1 B:1 B:2 A:2 A:3 B:3"
slot_required() {  # ARM REP: seconds of required work in this slot
  local s=$(( EST_START + EST_WARM + EST_C64 + EST_STOP ))
  [ "$1:$2" = A:1 ] && s=$(( s + EST_PROF ))
  [ "$1:$2" = B:1 ] && s=$(( s + 2 * EST_PROF ))
  echo "$s"
}
# required_after K: the required seconds of every slot after global slot index K (0-based over both models).
required_after() {
  local k=$1 i=0 total=0 m s
  for m in qwen gemma; do
    for s in $SLOTS; do
      [ "$i" -gt "$k" ] && [ -z "${REFUSED[$m:${s%:*}]:-}" ] && total=$(( total + $(slot_required "${s%:*}" "${s#*:}") ))
      i=$(( i + 1 ))
    done
  done
  echo "$total"
}
fits() { [ $(( $(left) - 30 - $1 )) -ge "$2" ]; }  # fits COST RESERVE

RC_OVERALL=0
g=-1
while read -r short repo rev wsha; do
  for s in $SLOTS; do
    g=$(( g + 1 ))
    arm=${s%:*}; rep=${s#*:}
    if [ -n "${REFUSED[$short:$arm]:-}" ]; then log "$short $arm rep$rep skipped: this arm refused to start"; continue; fi
    need=$(slot_required "$arm" "$rep")
    if ! fits "$need" 0; then log "CUT: $short $arm rep$rep and later slots ($need s needed)"; RC_OVERALL=3; break 2; fi
    d=$OUT/$short/$arm; mkdir -p "$d"
    log "$short $arm rep$rep: start ($(srv_flags "$short" "$arm"))"
    if ! srv_start "$short" "$arm" "/out/$short/$arm/server-rep$rep.log"; then
      srv_stop
      # Only a refusal that names the Mamba backend drops it, so one gemma arm never runs with flags the other did not.
      # The server prints its arguments, mamba_backend among them, so only an error line that names Mamba counts.
      if [ "$short" = gemma ] && [ "$GEMMA_MAMBA" = 1 ] &&
          grep -v 'ServerArgs(\|server_args=' "$d/server-rep$rep.log" | grep -qiE '(error|exception|assert|refus|not supported|unsupported|invalid).*mamba|mamba.*(error|not supported|unsupported|invalid)'; then
        GEMMA_MAMBA=0
        log "gemma $arm rep$rep refused naming the Mamba backend; the spec drops it for gemma, retrying without (log kept as server-rep$rep-with-mamba.log)"
        mv "$d/server-rep$rep.log" "$d/server-rep$rep-with-mamba.log"
        if ! srv_start "$short" "$arm" "/out/$short/$arm/server-rep$rep.log"; then
          # Dropping it did not help, so the other gemma arm keeps the spec's flags.
          REFUSED[$short:$arm]=1; GEMMA_MAMBA=1
        fi
      else
        REFUSED[$short:$arm]=1
      fi
      if [ -n "${REFUSED[$short:$arm]:-}" ]; then
        log "REFUSED: $short $arm did not start; log $short/$arm/server-rep$rep.log: $(grep -m1 -iE 'error|assert|refus' "$d/server-rep$rep.log" | cut -c1-300)"
        srv_stop; continue
      fi
    fi
    log "$short $arm rep$rep: up"
    t0=$(date +%s)
    ( cd "$OUT" && bench "$short" "$arm" 64 64 "/out/$short/$arm/warmup-rep$rep.json" "$(bound 240)" )
    raise EST_WARM $(( $(date +%s) - t0 ))
    timed "$short" "$arm" 64 "$rep"
    req_rest=$(required_after "$g")
    extra=0
    [ "$s" = A:1 ] && extra=$EST_PROF
    [ "$s" = B:1 ] && extra=$(( 2 * EST_PROF ))
    if fits "$(( EST_C1 + extra + EST_STOP ))" "$req_rest"; then timed "$short" "$arm" 1 "$rep"; else log "CUT: $short $arm c1 rep$rep (budget)"; RC_OVERALL=3; fi
    # The C=16 reps come after nsys in priority, so the nsys captures are held back from the time they may take.
    if fits "$(( EST_C16 + extra + EST_STOP ))" "$(( req_rest + 2 * EST_NSYS ))"; then timed "$short" "$arm" 16 "$rep"; else log "CUT: $short $arm c16 rep$rep (budget)"; fi
    [ "$s" = A:1 ] && pyspy "$short" A 64
    [ "$s" = B:1 ] && { pyspy "$short" B 1; pyspy "$short" B 64; }
    srv_stop
    log "$short $arm rep$rep: stopped; estimates start=$EST_START warm=$EST_WARM c64=$EST_C64 c1=$EST_C1 c16=$EST_C16 prof=$EST_PROF stop=$EST_STOP"
  done
done <<< "$MODELS"

# ---------------------------------------------------------------- nsys, arm B, C=64, one capture per model
for short in qwen gemma; do
  [ -n "${REFUSED[$short:B]:-}" ] && { log "nsys $short skipped: arm B refused"; continue; }
  fits "$EST_NSYS" 0 || { log "CUT: nsys $short (needs about $EST_NSYS s)"; RC_OVERALL=3; continue; }
  d=$OUT/$short/B/c64; mkdir -p "$d"
  t0=$(date +%s)
  log "nsys $short: start"
  echo "nsys_launch_epoch=$t0" > "$d/nsys-timeline.txt"
  if srv_start "$short" B "/out/$short/B/c64/nsys-server.log" \
      "nsys profile --trace=cuda,nvtx,osrt --sample=cpu --cudabacktrace=sync --python-backtrace=cuda --delay=60 --duration=30 -o /out/$short/B/c64/trace"; then
    echo "server_healthy_epoch=$(date +%s)" >> "$d/nsys-timeline.txt"
    ( cd "$OUT" && bench "$short" B 64 64 "/out/$short/B/c64/nsys-warmup.json" "$(bound 120)" )
    echo "load_start_epoch=$(date +%s)" >> "$d/nsys-timeline.txt"
    ( cd "$OUT" && bench "$short" B 64 8192 "/out/$short/B/c64/nsys-load.json" "$(bound $(( t0 + 120 - $(date +%s) > 30 ? t0 + 120 - $(date +%s) : 30 )))" )
    echo "load_end_epoch=$(date +%s)" >> "$d/nsys-timeline.txt"
    # nsys ends the profiled server when its 30 s window closes, then writes the report.
    for _ in $(seq "$(bound 180)"); do [ -s "$d/trace.nsys-rep" ] && ! cx "pgrep -f 'nsys[ ]profile'" > /dev/null 2>&1 && break; sleep 1; done
  else
    log "nsys $short: the server under nsys did not come up; log kept"
  fi
  echo "nsys_done_epoch=$(date +%s)" >> "$d/nsys-timeline.txt"
  srv_stop
  if [ -s "$d/trace.nsys-rep" ]; then
    cxt "$(bound 150)" "cd /out/$short/B/c64 && nsys export --type sqlite -o trace.sqlite trace.nsys-rep" > "$d/nsys-export.log" 2>&1
    cxt "$(bound 120)" "cd /out/$short/B/c64 && nsys stats --report cuda_api_sum --format csv -o trace trace.nsys-rep" > "$d/nsys-stats.log" 2>&1
    log "nsys $short: report $(du -h "$d/trace.nsys-rep" | cut -f1), sqlite $( [ -s "$d/trace.sqlite" ] && echo yes || echo no), csv $(ls "$d"/trace*cuda_api_sum*.csv > /dev/null 2>&1 && echo yes || echo no)"
  else
    log "nsys $short: no report"; RC_OVERALL=3
  fi
  raise EST_NSYS $(( $(date +%s) - t0 ))
done

refused_list="${!REFUSED[*]}"
log "done; refused: ${refused_list:-none}; exit $RC_OVERALL (3 means something was cut)"
finish
exit "$RC_OVERALL"
