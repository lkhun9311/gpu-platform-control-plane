#!/bin/bash
# The on-instance part of hack/sglang-51541-session.sh: swap, pull, image identity, model download, then every cycle in its own fresh container.
#
#   runner.sh <dir with the fetched inputs> <out dir> <harness-end epoch> <step: 0, 0b, 0c, 0c-smoke, 0d, 0d-smoke, 5 or 6>
#
# Run 6 (2026-12-07) is run 5 on a decode pool B fits in.
# Its calibration runs the fix arm alone, one cycle per size in RUN6_POOLS, and keeps the smallest size where B finishes with 64 cached tokens.
# Run 5 already showed 1,024 failing that in 3 of 3 cycles, so the sizes start at 1,536.
# If no size passes, the run stops there, since the request forbids enlarging past 3,072.
# Then three rounds at the kept size, where B (the fix) carries the round's reference instead of A.
# Run 5's base stalled before it wrote B's prompt, so a reference tied to A never ran; the fix writes B's prompt, and A's prompt and answer are the same on both trees.
#
# Run 5 (2026-12-07) is three rounds on a decode pool shrunk to RUN5_DECODE_POOL, with run 4's prompts.
# Each round holds arm A (the base, interval 1) with its reference pair and arm B (the fix, interval 1) without one.
# The reference is the decode-radix-cache-off arm, so each arm gets three cycles; the order inside a round alternates so no arm always runs first.
#
# Run 4 has three arms: A is the base with eviction interval 1, B the fix with interval 1, C the fix with an interval so large that decode never retires window rows.
# Step 0's cycles are E2E A and E2E C, then nine perf cycles in the order A B C, C A B, B C A.
# Step 0b's are E2E A and E2E C on a decode pool admission cannot stall, then one stall check of C on run 4's 4,096-token pool, and no perf cycle.
# Step 0c's are 0b's E2E A and E2E C with step 0c's prose A and B, and nothing else.
# Step 0c-smoke's is one reference pair on arm C's tree that answers B's prose prompt alone, so the reference gate is read before the full run is bought.
# Steps 0d and 0d-smoke are 0c's and 0c-smoke's with step 0d's B, A's own prompt cut at its third paragraph (prompt set natural-prefix).
# Each block of three holds every arm once, and each arm's positions sum to 15, so a steady drift in the machine biases no arm.
# A fresh container is each cycle's `git checkout .`: no overlay one cycle copied can reach the next, and state.sh proves it by checking the whole tree before and after its own overlay.
# One cycle's failure does not stop the next, because each is judged on its own records.
# Only a failure that voids everything after it stops the run: a failed pull or model download, an image that is not the pinned one, a container whose removal cannot be shown, or a cycle that refused its tree or found no transfer backend.
# The step bounds below are the session script's, which its offline test holds equal.
set -u
IN=$1
D=$2
HE=$3
STEP=${4:-}
case $STEP in 0 | 0b | 0c | 0c-smoke | 0d | 0d-smoke | 5 | 6) ;; *) echo "the step is '$STEP', not 0, 0b, 0c, 0c-smoke, 0d, 0d-smoke, 5 or 6" >&2; exit 2 ;; esac
case $STEP in 0d | 0d-smoke) PROMPTS=natural-prefix ;; 5 | 6) PROMPTS=run4 ;; *) PROMPTS=natural ;; esac
# lmsysorg/sglang nightly-cu134-20261119-01497af, linux/amd64, pinned by the platform manifest's digest.
IMG="lmsysorg/sglang@sha256:dfc0e3a74305101c059fb8d2ebe2d0e277d478fede7f229540ff314110a9b915"
IMAGE_COMMIT=01497afbd4c6fba300435eb991a21b0839daeb73
MODEL_REPO=baidu/Unlimited-OCR
MODEL_REV=8249d20b2822a7d8a4c22c8d8c9069b5ac36bda3
# The Hub lists two identical copies of the weights; the index names model-00001-of-000001.safetensors, so only that one is fetched, and its LFS sha256 is checked here.
WEIGHTS=model-00001-of-000001.safetensors
WEIGHTS_SHA256=2bc48a7a110061ea58fff65d3169367eebe3aee371ca6968dc2219c1b2855fc6
SWAP_GB=16
PULL_S=1500
IMAGE_ID_S=60
MODEL_S=240
SETUP_S=120
UP_S=200
SMOKE_S=60
FIRST_SMOKE_S=240
E2E_WORK_S=180
PERF_WORK_S=180
IDLE_S=20
STOP_S=15
CHECK_S=30
STALL_WORK_S=60
# The decode server's SGLANG_SWA_EVICTION_INTERVAL in arm C.
# SGLang reads it with int() and only floors it at 1 (environ.py EnvInt, max(1, ...) at every use), so this value is used as written.
# Decode retires a window row only once seqlen - 1 - 128 reaches the evicted length plus the interval, which no request here comes near.
C_EVICTION_INTERVAL=1000000000
# The decode pools: step 0's E2E pool, on which arm C's E2E stalled, and its perf pool.
RUN4_E2E_POOL=4096
PERF_DECODE_POOL=24576
# Step 0b's E2E pool, for both phases of both arms, so C, C's reference and the control A share one pool.
# Run 4's sixteen fillers need at most 10,596 tokens at any admission even if no row is ever freed or evicted (the session's header derives it); this is 2.3 times that.
# It is the perf pool run 4 already brought up beside the prefill on this GPU.
B0_E2E_POOL=24576
# Run 5's decode pool, a quarter of run 4's E2E pool.
# After A and the smoke about 548 never-used slots remain, so B's and the fillers' allocations must take slots the window already freed.
RUN5_DECODE_POOL=1024
# Run 6's calibration sizes, smallest first, from the run 6 request (storage commit d7e95ef5).
RUN6_POOLS="1536 2048 3072"
E2E_S=$(( SETUP_S + 2 * (2 * UP_S + SMOKE_S) + 2 * E2E_WORK_S + 2 * IDLE_S + 2 * STOP_S + CHECK_S ))
PERF_S=$(( SETUP_S + 2 * UP_S + SMOKE_S + PERF_WORK_S + IDLE_S + STOP_S + CHECK_S ))
# The first cycle may start a pair that does not come up (Mooncake) before the one that does, and its first smoke request waits on kernel compiles.
FIRST_EXTRA_S=$(( 2 * UP_S + FIRST_SMOKE_S + FIRST_SMOKE_S - SMOKE_S ))
# A run 5 cycle without its own reference brings up one pair.
E2E_NOREF_S=$(( SETUP_S + 2 * UP_S + SMOKE_S + E2E_WORK_S + IDLE_S + STOP_S + CHECK_S ))
STALL_S=$(( SETUP_S + 2 * UP_S + SMOKE_S + STALL_WORK_S + IDLE_S + STOP_S + CHECK_S ))
# Step 0b pins Mooncake, run 4's transport, so its first cycle has no failed pair to wait out, only the longer first smoke.
if [ "$STEP" != 0 ]; then FIRST_EXTRA_S=$(( FIRST_SMOKE_S - SMOKE_S )); fi
# The smoke cycle brings up one pair and sends one request.
REFSMOKE_S=$(( SETUP_S + 2 * UP_S + SMOKE_S + E2E_WORK_S + IDLE_S + STOP_S + CHECK_S ))
HOST=/opt/sg

mkdir -p "$D"
step() { echo "$(date -u +%Y-%m-%dT%H:%M:%SZ) $*" | tee -a "$D/steps.log"; }
left() { local l=$(( HE - $(date +%s) )); [ "$l" -gt "$1" ] && echo "$1" || echo $(( l > 1 ? l : 1 )); }

# g5.xlarge has 16 GiB of memory for two SGLang servers, each with its own scheduler and client processes.
# Swap on the instance's disk turns an out-of-memory kill into slowness, and the host memory log shows whether it was used.
step "swap ${SWAP_GB} GiB"
{ fallocate -l "${SWAP_GB}G" /swapfile && chmod 600 /swapfile && mkswap /swapfile && swapon /swapfile; } > "$D/swap.log" 2>&1 || step "swap failed; going on without it"
( while :; do echo "$(date +%s) $(free -m | awk '/^Mem:/ {print "mem_used="$3" mem_avail="$7} /^Swap:/ {print "swap_used="$3}' | paste -sd' ')"; sleep 10; done ) > "$D/host-mem.log" 2>&1 &
mem_pid=$!
# The logger stops with the runner on every exit, early ones included.
trap 'kill "$mem_pid" 2>/dev/null' EXIT

step "pull $IMG"
if ! timeout --kill-after=15 "$(left $PULL_S)" docker pull "$IMG" > "$D/pull.log" 2>&1; then
  step "PULL FAILED"; exit 2
fi
step "pulled"

# The image's labels do not name its commit (revision=unknown), so its checkout's own HEAD is read, and the digest is the one pinned.
step "image identity"
docker image inspect "$IMG" --format '{{json .RepoDigests}}' > "$D/image-identity.txt" 2>&1
# The checkout's HEAD is a branch whose ref file holds the commit, as the unpacked layer showed; reading the files needs no git in the image.
timeout --kill-after=15 "$(left $IMAGE_ID_S)" docker run --rm --entrypoint cat "$IMG" /sgl-workspace/sglang/.git/HEAD /sgl-workspace/sglang/.git/refs/heads/main \
  > "$D/image-head.txt" 2>&1
grep -q "sha256:dfc0e3a74305101c059fb8d2ebe2d0e277d478fede7f229540ff314110a9b915" "$D/image-identity.txt" &&
  [ "$(paste -sd' ' "$D/image-head.txt")" = "ref: refs/heads/main $IMAGE_COMMIT" ] ||
  { step "IMAGE IDENTITY FAILED: $(cat "$D/image-identity.txt" "$D/image-head.txt" | tr '\n' ' ')"; exit 2; }
step "image identity ok"

# The model is fetched at a pinned revision with the image's own huggingface_hub, as plain files, since a mounted snapshot's links would point outside the mount.
step "model download"
mkdir -p "$HOST/models/uocr" "$HOST/cache" || { step "MODEL DOWNLOAD FAILED: no directory"; exit 2; }
if ! timeout --kill-after=15 "$(left $MODEL_S)" docker run --rm -v "$HOST/models:/models" --entrypoint python3 "$IMG" -c "
from huggingface_hub import snapshot_download
print(snapshot_download('$MODEL_REPO', revision='$MODEL_REV', local_dir='/models/uocr',
      allow_patterns=['config.json', 'generation_config.json', '$WEIGHTS', 'model.safetensors.index.json', 'tokenizer.json',
                      'tokenizer_config.json', 'special_tokens_map.json', 'preprocessor_config.json', 'processor_config.json', 'LICENSE',
                      'chat_template.jinja']))
" > "$D/model-download.log" 2>&1; then
  step "MODEL DOWNLOAD FAILED"; exit 2
fi
have=$(sha256sum "$HOST/models/uocr/$WEIGHTS" 2>/dev/null | cut -d' ' -f1)
( cd "$HOST/models/uocr" && find . -type f -not -path './.cache/*' -printf '%s %p\n' | sort -k2 ) > "$D/model-files.txt"
[ "$have" = "$WEIGHTS_SHA256" ] || { step "MODEL DOWNLOAD FAILED: $WEIGHTS is ${have:-absent}, not $WEIGHTS_SHA256"; exit 2; }
step "model downloaded and its weights match their LFS sha256"

# arm ARM: the state and the decode eviction interval an arm runs with.
arm() {
  case $1 in
    A) echo "before 1" ;;
    B) echo "after 1" ;;
    C) echo "after $C_EVICTION_INTERVAL" ;;
    *) step "unknown arm $1"; exit 2 ;;
  esac
}
# cycle NAME ARM MODE BOUND WORK POOL FILLER_POOL TRANSPORTS [PROMPT_SET]: one cycle in a fresh container named sg-NAME, bounded here and again inside by state.sh's own bounds.
failed=0
cycle() {
  local name=$1 st evi mode=$3 bound=$4 work=$5 pool=$6 fpool=$7 tbs=$8 prompts=${9:-run4} rc left_over
  read -r st evi <<<"$(arm "$2")"
  step "cycle $name: start"
  timeout --kill-after=10 "$(left $(( bound - STOP_S )))" docker run --rm --name "sg-$name" --gpus all --ipc host --network host \
    -v "$IN:/in:ro" -v "$D:/out" -v "$HOST/models:/models:ro" -v "$HOST/cache:/cache" \
    --entrypoint bash "$IMG" /in/state.sh "$name" "$st" "$mode" "$UP_S" "$work" "$IDLE_S" "$evi" "$pool" "$fpool" "$tbs" "$prompts" > "$D/$name.container.log" 2>&1
  rc=$?
  # A host-side timeout kills only the docker client, so the container is removed and its removal checked.
  # Absence is read from a listing that succeeded, because a failed inspect would look the same as a removed container.
  timeout "$STOP_S" docker rm -f "sg-$name" > /dev/null 2>&1
  if ! left_over=$(timeout "$STOP_S" docker ps -aq --filter "name=^sg-$name\$") || [ -n "$left_over" ]; then
    step "cycle $name: container was not shown removed; stopping the run"; exit 2
  fi
  nvidia-smi --query-gpu=memory.used --format=csv,noheader > "$D/$name.gpu-after.txt" 2>&1
  step "cycle $name: exited $rc"
  # A refused tree or a missing transfer backend would refuse every later cycle the same way.
  [ "$rc" = 3 ] && { step "cycle $name refused; stopping the run"; exit 2; }
  [ "$rc" = 0 ] || failed=$(( failed + 1 ))
}
# b_fits CYCLE: whether the cycle's B came back whole (64 tokens, no error) with 64 decode cached tokens.
b_fits() {
  python3.12 - "$D/$1/run/b.json" <<'PY'
import json, sys
try:
    b = json.load(open(sys.argv[1]))
except (OSError, ValueError):
    sys.exit(1)
ids = b.get("output_ids") or b.get("logprob_ids") or []
ok = len(ids) == 64 and b.get("cached_tokens") == 64 and not b.get("decode_error") and not b.get("prefill_error")
sys.exit(0 if ok else 1)
PY
}
if [ "$STEP" = 6 ]; then
  pool=""
  first=$FIRST_EXTRA_S
  for p in $RUN6_POOLS; do
    cycle "cal6-B-$p" B e2e-noref "$(( E2E_NOREF_S + first ))" "$E2E_WORK_S" "$p" actual mooncake "$PROMPTS"
    first=0
    if b_fits "cal6-B-$p"; then pool=$p; break; fi
    step "calibration: B did not finish with 64 cached tokens at $p"
  done
  if [ -z "$pool" ]; then
    echo "pool=none" > "$D/calibration.txt"
    step "calibration: no size up to 3072 admitted B; stopping, as the request says"
    exit 0
  fi
  echo "pool=$pool" > "$D/calibration.txt"
  step "calibration: B finished with 64 cached tokens at $pool"
  # Three rounds; B carries the round's reference, and the order alternates A B, B A, A B.
  for r in 1 2 3; do
    case $r in 2) order="B A" ;; *) order="A B" ;; esac
    for a in $order; do
      if [ "$a" = A ]; then
        cycle "e2e6-A$r" A e2e-noref "$E2E_NOREF_S" "$E2E_WORK_S" "$pool" actual mooncake "$PROMPTS"
      else
        cycle "e2e6-B$r" B e2e "$E2E_S" "$E2E_WORK_S" "$pool" actual mooncake "$PROMPTS"
      fi
    done
    step "round $r done"
  done
elif [ "$STEP" = 5 ]; then
  # Three rounds; A carries the round's reference, and the order alternates A B, B A, A B.
  for r in 1 2 3; do
    case $r in 2) order="B A" ;; *) order="A B" ;; esac
    for a in $order; do
      extra=0
      [ "$r" = 1 ] && [ "$a" = A ] && extra=$FIRST_EXTRA_S
      if [ "$a" = A ]; then
        cycle "e2e5-A$r" A e2e "$(( E2E_S + extra ))" "$E2E_WORK_S" "$RUN5_DECODE_POOL" actual mooncake "$PROMPTS"
      else
        cycle "e2e5-B$r" B e2e-noref "$E2E_NOREF_S" "$E2E_WORK_S" "$RUN5_DECODE_POOL" actual mooncake "$PROMPTS"
      fi
    done
    step "round $r done"
  done
elif [ "$STEP" = 0c-smoke ] || [ "$STEP" = 0d-smoke ]; then
  cycle refsmoke-C C refsmoke "$(( REFSMOKE_S + FIRST_EXTRA_S ))" "$E2E_WORK_S" "$B0_E2E_POOL" "$RUN4_E2E_POOL" mooncake "$PROMPTS"
  step "refsmoke cycle done"
elif [ "$STEP" = 0c ] || [ "$STEP" = 0d ]; then
  # Step 0b's E2E A and C exactly, with the prose A and B in place of run 4's prompts; 0b's stall check is not repeated.
  cycle e2e-A A e2e "$(( E2E_S + FIRST_EXTRA_S ))" "$E2E_WORK_S" "$B0_E2E_POOL" "$RUN4_E2E_POOL" mooncake "$PROMPTS"
  cycle e2e-C C e2e "$E2E_S" "$E2E_WORK_S" "$B0_E2E_POOL" "$RUN4_E2E_POOL" mooncake "$PROMPTS"
  step "e2e cycles done"
elif [ "$STEP" = 0b ]; then
  # The same A and C as step 0, Mooncake only, on B0_E2E_POOL; the fillers stay run 4's sixteen, sized from run 4's pool.
  cycle e2e-A A e2e "$(( E2E_S + FIRST_EXTRA_S ))" "$E2E_WORK_S" "$B0_E2E_POOL" "$RUN4_E2E_POOL" mooncake
  cycle e2e-C C e2e "$E2E_S" "$E2E_WORK_S" "$B0_E2E_POOL" "$RUN4_E2E_POOL" mooncake
  step "e2e cycles done"
  # C again on run 4's pool, cut at STALL_WORK_S, for the admission records at the stall; it has no reference and judges nothing end to end.
  cycle stall-C C stall "$STALL_S" "$STALL_WORK_S" "$RUN4_E2E_POOL" "$RUN4_E2E_POOL" mooncake
  step "stall cycle done"
else
  # Run 3 already showed B against A end to end; here A is the positive control and C must be as clean as B was.
  cycle e2e-A A e2e "$(( E2E_S + FIRST_EXTRA_S ))" "$E2E_WORK_S" "$RUN4_E2E_POOL" actual "mooncake nixl"
  cycle e2e-C C e2e "$E2E_S" "$E2E_WORK_S" "$RUN4_E2E_POOL" actual "mooncake nixl"
  step "e2e cycles done"
  n=0
  for a in A B C C A B B C A; do
    n=$(( n + 1 ))
    cycle "perf$n-$a" "$a" perf "$PERF_S" "$PERF_WORK_S" "$PERF_DECODE_POOL" actual "mooncake nixl"
  done
  step "perf cycles done"
fi
step "all cycles done, $failed cycle(s) exited non-zero"
[ "$failed" = 0 ] || exit 3
