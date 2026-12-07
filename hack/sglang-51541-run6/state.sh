#!/bin/bash
# One cycle of hack/sglang-51541-session.sh, run inside a fresh container of the pinned SGLang image.
#
#   state.sh <cycle> <before|after> <e2e|e2e-noref|perf|stall|refsmoke> <server-up seconds> <work seconds> <idle seconds> <decode eviction interval> \
#            <decode pool> <filler pool|actual> <transfer backends to try> [<prompt set: run4|natural|natural-prefix>]
#
# /in holds the inputs read-only, /models the model, /cache the Triton and FlashInfer caches the cycles share, and /out/<cycle> receives the record.
# The image's /sgl-workspace/sglang is an editable install of 01497afbd4, so Python imports SGLang from SRC/python, which is where the overlay goes.
# BEFORE copies the 22 files that make 01497af's python/ into b6d4389a's; AFTER copies the same 22 and then 172783f8's radix_cache.py.
# The tree is then checked blob for blob against the state's commit, and after the servers stop every file they imported is checked again.
# One prefill and one decode server share the one GPU; the client sends each request to both, as the PD load balancer does.
# e2e runs A, the fillers and B on a decode server with its radix cache, then the reference on fresh servers whose decode side has none.
# e2e-noref is run 5's: e2e's first phase alone, judged against the reference its round's e2e cycle computed.
# perf runs the seeded multi-turn workload once, after a warm-up.
# refsmoke is step 0c's and 0d's smoke: one pair as the reference runs it, decode radix cache off and interval 1, and A's and B's prose prompts.
# stall runs e2e's first phase alone and records, with no reference, what decode admission did; its work bound cuts it short by design.
# The prompt set is run 4's unless step 0c or 0d names its prose A and B (hack/sglang-51541/workload.py), and the e2e phase and its reference use the same one.
# The runner names the decode pool, the pool the E2E fillers are sized from ("actual" for the pool the decode server reports), and the backends to try.
# The decode server under test gets SGLANG_SWA_EVICTION_INTERVAL from the last argument, which is what run 4's arms B and C differ in.
# The reference decode server keeps run 3's interval of 1 in every arm, so the reference stays one fixed point across arms.
# This script records and does not judge: hack/sglang-51541/verdict.py reads what it leaves.
set -u
CYCLE=$1
S=$2
MODE=$3
UP_S=$4
WORK_S=$5
IDLE_S=$6
EVI=$7
# These paths are the only container paths here, so the offline test moves the script onto a fake tree by rewriting them alone.
SRC=/sgl-workspace/sglang
IN=/in
MODEL=/models/uocr
CACHE=/cache
OUT_ROOT=/out
O=$OUT_ROOT/$CYCLE
PY=python3
mkdir -p "$O/loaded" "$O/transfer"
case $S in before | after) ;; *) echo "unknown state $S" >&2; exit 4 ;; esac
case $MODE in e2e | e2e-noref | perf | stall | refsmoke) ;; *) echo "unknown mode $MODE" >&2; exit 4 ;; esac
[[ "$EVI" =~ ^[1-9][0-9]*$ ]] || { echo "the eviction interval $EVI is not a positive integer" >&2; exit 4; }
DECODE_POOL=$8
FILLER_POOL=$9
TRANSPORTS=${10}
PROMPT_SET=${11:-run4}
[[ "$DECODE_POOL" =~ ^[1-9][0-9]*$ ]] || { echo "the decode pool $DECODE_POOL is not a positive integer" >&2; exit 4; }
[[ "$FILLER_POOL" =~ ^([1-9][0-9]*|actual)$ ]] || { echo "the filler pool $FILLER_POOL is neither a positive integer nor actual" >&2; exit 4; }
case $TRANSPORTS in "mooncake nixl" | mooncake) ;; *) echo "unknown transfer backends '$TRANSPORTS'" >&2; exit 4 ;; esac
case $PROMPT_SET in run4 | natural | natural-prefix) ;; *) echo "unknown prompt set '$PROMPT_SET'" >&2; exit 4 ;; esac

step() { echo "$(date -u +%Y-%m-%dT%H:%M:%SZ) $CYCLE: $*" | tee -a "$O/steps.log" >&2; }
kv() { echo "$1=$2" >> "$O/state.txt"; }
refuse() { step "$1"; kv ended "$(date +%s)"; exit 3; }
: > "$O/state.txt"
kv started "$(date +%s)"
kv state "$S"
kv mode "$MODE"
kv eviction_interval "$EVI"
kv transports_allowed "$TRANSPORTS"

# The fixed server settings; only the decode pool, which the runner names, and the decode radix cache differ, by cycle and by phase.
PREFILL_MEM=0.42
PREFILL_POOL=16384
# The decode server starts on what the prefill server left, so its static fraction is set to leave this much of that free.
DECODE_SLACK_GB=2.5
# How long a stopped server gets to exit before it is killed.
GRACE_S=10
# The smoke request's bound; the first pair of the run waits longer, since its first requests compile the Triton and FlashInfer kernels the later cycles find cached.
SMOKE_S=60
FIRST_SMOKE_S=240
# SGLang 1.0 removed --disable-cuda-graph and stops a launch that passes it, so each phase's graph is turned off by its own flag.
# Run 4 adds --enable-request-time-stats-logging: one ReqTimeStats line per finished request, keyed by bootstrap room.
# The prefill's line carries its cached input length, forward time and the KV it sent; the decode's carries its transfer wait.
# Every arm logs it, so it costs all arms alike, and it is the one server flag run 3 did not pass.
COMMON=(--model-path "$MODEL" --disable-multimodal --skip-tokenizer-init --disable-decode-cuda-graph --disable-prefill-cuda-graph --random-seed 0
  --host 127.0.0.1 --page-size 1 --tp-size 1 --base-gpu-id 0 --chunked-prefill-size 2048 --max-running-requests 32 --log-level info
  --enable-request-time-stats-logging)
kv decode_pool_requested "$DECODE_POOL"

# ---------------------------------------------------------------- what runs
{
  $PY -c 'import importlib.metadata as m; print("sglang=" + m.version("sglang"))'
  timeout 120 $PY -c 'import torch; print("torch=" + torch.__version__); print("cuda=" + str(torch.version.cuda)); print("gpu=" + torch.cuda.get_device_name(0))'
  for d in mooncake-transfer-engine mooncake-transfer-engine-cuda13 nixl nixl-cu13 flashinfer-python sgl-kernel; do
    $PY -c "import importlib.metadata as m; print('$d=' + m.version('$d'))" 2>/dev/null
  done
  env | grep -E '^(SGLANG_|CUDA_VERSION|MOONCAKE|UCX)' | sort
} > "$O/versions.txt" 2>&1
kv gpu_name "$(nvidia-smi --query-gpu=name --format=csv,noheader 2>/dev/null | head -n 1)"
kv src_root "$SRC"
kv src_head "$(cat "$SRC/.git/refs/heads/main" 2>/dev/null || echo unread)"

# The one .py file under python/sglang that the image holds outside git.
# setuptools-scm writes it when SGLang is installed, and SGLang's .gitignore names it.
GENERATED=python/sglang/_version.py
BASE_COMMIT=01497afbd4c6fba300435eb991a21b0839daeb73

# tree_check MANIFEST OUTFILE EXPECT: every regular file the manifest names, hashed as git hashes a blob where Python reads it.
# It prints ok only when every blob matches and no .py file under python/sglang is outside the manifest, since Python would import such a file too.
# The single exception is GENERATED, and only at that path.
# No tracked file may be importable under its module name, no overlay list may name it, and it must hold only what setuptools-scm or vcs-versioning writes.
# EXPECT is "any" for the image check; after the overlay it is the sha256 the image check recorded, or "absent", so the overlay cannot have changed it.
# Its sha256, its version and the commit that version names go to OUTFILE as generated_* lines.
tree_check() {
  $PY - "$1" "$SRC" "$2" "$GENERATED" "$3" "$BASE_COMMIT" "$IN/overlay-base.txt" "$IN/overlay-fix.txt" <<'PY'
import hashlib, os, re, sys
manifest, src, out, generated, expect, base_commit = sys.argv[1:7]
overlay_lists = sys.argv[7:]
want, tracked = {}, []
for line in open(manifest):
    meta, path = line.rstrip("\n").split("\t", 1)
    mode, typ, sha = meta.split()
    tracked.append(path)
    if typ == "blob" and mode != "120000":
        want[path] = sha
bad = []
for path, sha in sorted(want.items()):
    fp = os.path.join(src, path)
    try:
        data = open(fp, "rb").read()
        have = hashlib.sha1(b"blob %d\0" % len(data) + data).hexdigest()
    except OSError:
        have = "absent"
    if have != sha:
        bad.append(f"{path} {have} want {sha}")
extra, gen_found = [], False
for root, _, files in os.walk(os.path.join(src, "python/sglang")):
    for f in files:
        rel = os.path.relpath(os.path.join(root, f), src)
        if f.endswith(".py") and rel not in want:
            if rel == generated:
                gen_found = True
            else:
                extra.append(rel)
rec = {"generated_sha256": "absent"}
if gen_found:
    data = open(os.path.join(src, generated), "rb").read()
    rec["generated_sha256"] = hashlib.sha256(data).hexdigest()
    text = data.decode("utf-8", "replace")
    m = re.search(r"""^__version__\s*=\s*(?:version\s*=\s*)?['"]([^'"\n]+)['"]""", text, re.M)
    rec["generated_version"] = m.group(1) if m else "unread"
    m = re.search(r"""^__commit_id__\s*=\s*(?:commit_id\s*=\s*)?['"]([^'"\n]+)['"]""", text, re.M)
    rec["generated_commit_id"] = m.group(1) if m else "none"
    # setuptools-scm names a commit as g<hex> in the version's local part and in commit_id.
    named = sorted(set(re.findall(r"(?<![0-9a-z])g([0-9a-f]{7,40})(?![0-9a-z])", rec["generated_version"] + " " + rec["generated_commit_id"])))
    rec["generated_commit"] = ",".join(named) or "none"
    rec["generated_commit_is_base"] = "unnamed" if not named else ("yes" if all(base_commit.startswith(c) for c in named) else "no")
    # A tracked package, extension module or bytecode file of the same module name would be imported in its place.
    # A type stub is not imported, so it does not count.
    stem = generated[: -len(".py")]
    shadows = [p for p in tracked if p.startswith(stem + "/") or p == stem + ".pyc" or re.fullmatch(re.escape(stem) + r"(\.[^/]*)?\.(so|pyd)", p)]
    for p in shadows:
        bad.append(f"generated {generated} shares its module name with tracked {p}")
    # The overlay copies each listed path as written, so a list entry is compared after normalisation.
    for lst in overlay_lists:
        if os.path.exists(lst) and generated in (os.path.normpath(x.strip()) for x in open(lst) if x.strip()):
            bad.append(f"generated {generated} is named by the overlay list {os.path.basename(lst)}")
    # The header names whichever tool wrote the file, setuptools-scm or vcs-versioning, so it is recorded and not judged.
    # Run 2 was refused on this line alone, for a file the content check below passed.
    rec["generated_header"] = text.split("\n", 1)[0]
    if rec["generated_version"] == "unread":
        bad.append(f"generated {generated} assigns no __version__ string")
    # Importing the file must run no code, since nothing in git vouches for it.
    # The setuptools-scm and vcs-versioning templates only bind names to literals and to typing expressions, so only those statements pass.
    import ast
    EXPR = (ast.Constant, ast.Name, ast.Tuple, ast.List, ast.Subscript, ast.Attribute, ast.Load, ast.Store, ast.BinOp, ast.BitOr)
    def inert_expr(node):
        return node is None or all(isinstance(n, EXPR) for n in ast.walk(node))
    def inert(stmt):
        if isinstance(stmt, ast.Expr):
            return isinstance(stmt.value, ast.Constant)
        if isinstance(stmt, ast.Assign):
            return all(isinstance(t, ast.Name) for t in stmt.targets) and inert_expr(stmt.value)
        if isinstance(stmt, ast.AnnAssign):
            return isinstance(stmt.target, ast.Name) and inert_expr(stmt.annotation) and inert_expr(stmt.value)
        if isinstance(stmt, ast.ImportFrom):
            return stmt.module in ("typing", "__future__") and stmt.level == 0
        if isinstance(stmt, ast.If):
            return isinstance(stmt.test, ast.Name) and stmt.test.id == "TYPE_CHECKING" and all(inert(s) for s in stmt.body + stmt.orelse)
        return False
    try:
        loud = [f"line {s.lineno}: {type(s).__name__}" for s in ast.parse(text).body if not inert(s)]
    except SyntaxError as e:
        loud = [f"does not parse: {e.msg}"]
    for x in loud:
        bad.append(f"generated {generated} holds more than setuptools-scm writes: {x}")
if expect != "any" and rec["generated_sha256"] != expect:
    bad.append(f"generated {generated} sha256 {rec['generated_sha256']} want {expect}")
with open(out, "w") as fh:
    fh.write(f"checked={len(want)} mismatched={len(bad)} extra_py={len(extra)} generated={int(gen_found)}\n")
    fh.writelines(x + "\n" for x in bad + [f"extra {e}" for e in extra])
    fh.writelines(f"{k}={v}\n" for k, v in rec.items())
print("ok" if not bad and not extra else "bad")
PY
}

image=$(tree_check "$IN/tree-image.txt" "$O/image-tree.txt" any)
kv image_tree "$image"
kv image_tree_counts "$(head -n 1 "$O/image-tree.txt")"
# The generated file is recorded whole, and by hash and version, before anything can refuse.
for k in generated_sha256 generated_header generated_version generated_commit_id generated_commit generated_commit_is_base; do
  kv "$k" "$(sed -n "s/^$k=//p" "$O/image-tree.txt" | tail -n 1)"
done
GEN_SHA=$(sed -n 's/^generated_sha256=//p' "$O/image-tree.txt" | tail -n 1)
[ -n "$GEN_SHA" ] || GEN_SHA=unread
[ "$GEN_SHA" = absent ] || cp "$SRC/$GENERATED" "$O/generated-version.py.txt"
[ "$image" = ok ] || refuse "the image's python/sglang is not 01497af's; nothing applied"

# The overlay is a plain copy of whole files, recorded file by file.
overlay() {
  local from=$1 list=$2 p
  while read -r p; do
    cp "$from/$p" "$SRC/$p" || return 1
    echo "cp $from/$p $SRC/$p" >> "$O/overlay.log"
  done < "$list"
}
: > "$O/overlay.log"
ov=ok
overlay "$IN/overlay/base" "$IN/overlay-base.txt" || ov=failed
if [ "$S" = after ]; then overlay "$IN/overlay/fix" "$IN/overlay-fix.txt" || ov=failed; fi
kv overlay "$ov"
kv overlay_files "$(wc -l < "$O/overlay.log")"
tree=$(tree_check "$IN/tree-$S.txt" "$O/state-tree.txt" "$GEN_SHA")
kv state_tree "$tree"
kv state_tree_counts "$(head -n 1 "$O/state-tree.txt")"
[ "$ov" = ok ] && [ "$tree" = ok ] || refuse "the tree is not the $S commit's"

# The file Python imports radix_cache from, from a directory outside the checkout, and whether it holds the fix's branch.
RC=python/sglang/srt/mem_cache/radix_cache.py
(cd /tmp && $PY -c 'import sglang.srt.mem_cache.radix_cache as m; print("IMPORTED " + m.__file__)') > "$O/import.txt" 2>&1
kv radix_cache_file "$(sed -n 's/^IMPORTED //p' "$O/import.txt" | tail -n 1)"
kv radix_cache_blob "$($PY -c 'import hashlib, sys; d = open(sys.argv[1], "rb").read(); print(hashlib.sha1(b"blob %d\0" % len(d) + d).hexdigest())' "$SRC/$RC" 2>/dev/null || echo unread)"
kv fix_line_count "$(grep -cF 'elif req.kv.max_evicted_seqlen > req.kv.cache_protected_len:' "$SRC/$RC")"

# ---------------------------------------------------------------- the servers
PIDS=()
TB_FILE=$OUT_ROOT/transport-chosen
# start NAME PORT ENV... -- ARGS...: one server in the background, its log under O, its pid kept; it inherits the probe.
start() {
  local name=$1 port=$2
  shift 2
  local envs=()
  while [ "$1" != -- ]; do envs+=("$1"); shift; done
  shift
  env "${envs[@]}" SGL51541_ROLE="$name" SGL51541_PROBE_OUT="$O/loaded" SGL51541_TRANSFER_OUT="$O/transfer" SGL51541_PROBE_ROOT="$SRC/python/" PYTHONPATH="$IN/probe" \
    TRITON_CACHE_DIR="$CACHE/triton" FLASHINFER_WORKSPACE_BASE="$CACHE" \
    setsid $PY -m sglang.launch_server "${COMMON[@]}" --port "$port" "$@" > "$O/$name.log" 2>&1 &
  PIDS+=($!)
  echo "$name pid=$! $(printf '%q ' "${envs[@]}") python3 -m sglang.launch_server ${COMMON[*]} --port $port $*" >> "$O/commands.txt"
}
# up PORT BOUND: whether /health answers 200 within BOUND seconds; a server that has exited is not waited for.
up() {
  local end=$(( $(date +%s) + $2 )) pid=${PIDS[-1]}
  while [ "$(date +%s)" -lt "$end" ]; do
    kill -0 "$pid" 2>/dev/null || return 1
    $PY -c 'import sys, urllib.request; sys.exit(0 if urllib.request.urlopen(sys.argv[1], timeout=5).status == 200 else 1)' \
      "http://127.0.0.1:$1/health" 2>/dev/null && return 0
    sleep 3
  done
  return 1
}
# stop_all: every server's process group gets SIGTERM, then SIGKILL, so no server outlives its phase.
stop_all() {
  local p
  for p in "${PIDS[@]}"; do kill -TERM -- "-$p" "$p" 2>/dev/null; done
  sleep "$GRACE_S"
  for p in "${PIDS[@]}"; do kill -KILL -- "-$p" "$p" 2>/dev/null; done
  sleep 3
  PIDS=()
  nvidia-smi --query-gpu=memory.used --format=csv,noheader >> "$O/gpu-after-stop.txt" 2>&1
}
trap stop_all EXIT
# mark TAG: each server log's size now, from where the verdict reads it whole, so startup messages count for neither state.
mark() {
  local f
  for f in prefill decode; do kv "$f$1_log_offset" "$(stat -c %s "$O/$f$1.log" 2>/dev/null || echo missing)"; done
}
free_gib() { nvidia-smi --query-gpu=memory.free --format=csv,noheader,nounits | head -n 1 | awk '{printf "%.3f", $1 / 1024}'; }

# pair TAG RADIX TB INTERVAL: a prefill and a decode server on transfer backend TB; RADIX says whether decode keeps a radix cache.
# INTERVAL is the decode server's SGLANG_SWA_EVICTION_INTERVAL.
pair() {
  local tag=$1 radix=$2 tb=$3 evi=$4 tbenv=() frac free smoke=$SMOKE_S
  [ -s "$TB_FILE" ] || smoke=$FIRST_SMOKE_S
  case $tb in
    mooncake) tbenv=(MOONCAKE_PROTOCOL=tcp) ;;
    nixl) tbenv=(UCX_TLS=tcp,cuda_copy) ;;
  esac
  start "prefill$tag" 30000 "${tbenv[@]}" -- --disaggregation-mode prefill --disaggregation-transfer-backend "$tb" \
    --disaggregation-bootstrap-port 8998 --mem-fraction-static "$PREFILL_MEM" --max-total-tokens "$PREFILL_POOL"
  up 30000 "$UP_S" || { step "prefill$tag did not come up on $tb"; return 1; }
  free=$(free_gib)
  frac=$($PY -c 'import sys; f = 1 - float(sys.argv[2]) / float(sys.argv[1]); print(f"{min(max(f, 0.5), 0.9):.3f}")' "$free" "$DECODE_SLACK_GB")
  kv "decode${tag}_free_gib_at_start" "$free"
  kv "decode${tag}_mem_fraction_static" "$frac"
  local dargs=(--disaggregation-mode decode --disaggregation-transfer-backend "$tb" --mem-fraction-static "$frac" --max-total-tokens "$DECODE_POOL")
  [ "$radix" = on ] && dargs+=(--disaggregation-decode-enable-radix-cache)
  # With INTERVAL 1 the window frees a row every step; an idle leak is logged rather than raised so the workload can go on past it.
  start "decode$tag" 30001 "${tbenv[@]}" SGLANG_SWA_EVICTION_INTERVAL="$evi" SGLANG_ENABLE_STRICT_MEM_CHECK_DURING_IDLE=0 -- "${dargs[@]}"
  up 30001 "$UP_S" || { step "decode$tag did not come up on $tb"; return 1; }
  timeout "$smoke" $PY "$IN/workload.py" smoke "$O/smoke$tag" "$MODEL" >> "$O/workload.log" 2>&1 || { step "the$tag smoke request failed on $tb"; return 1; }
  return 0
}

# The first cycle tries the backends the runner names, Mooncake over TCP and then NIXL over TCP or Mooncake alone, and every later cycle uses what the first one chose.
if [ -s "$TB_FILE" ]; then CANDIDATES=$(cat "$TB_FILE"); else CANDIDATES=$TRANSPORTS; fi
TB=""
for tb in $CANDIDATES; do
  step "starting the pair on $tb"
  # The smoke's pair is a reference pair, so it answers as the full run's references will.
  if [ "$MODE" = refsmoke ]; then radix=off evi=1; else radix=on evi=$EVI; fi
  if pair "" "$radix" "$tb" "$evi"; then TB=$tb; break; fi
  stop_all
  for f in prefill decode; do [ -e "$O/$f.log" ] && mv "$O/$f.log" "$O/$f-failed-$tb.log"; done
done
kv transport "${TB:-none}"
[ -n "$TB" ] || refuse "no transfer backend brought the pair up"
[ -s "$TB_FILE" ] || echo "$TB" > "$TB_FILE"
kv decode_pool_actual "$(grep -oE 'max_total_num_tokens=[0-9]+' "$O/decode.log" | tail -n 1 | cut -d= -f2)"
kv attention_backend "$(grep -oE 'Use [a-z0-9_]+ backend by default' "$O/decode.log" | tail -n 1 | awk '{print $2}')"
grep -E 'PureSWARadixCache|RadixCache|tree_cache|Radix cache|max_total_num_tokens|swa|Memory pool end|KV Cache is allocated' "$O/decode.log" | head -n 40 > "$O/decode-cache-lines.txt"
# The fillers are sized from the pool the decode server reports, since a pure-SWA pool need not be exactly the requested token count.
# Step 0b names run 4's 4,096 instead, so its fillers are run 4's sixteen whatever pool decode now has.
if [ "$FILLER_POOL" = actual ]; then
  POOL=$(sed -n 's/^decode_pool_actual=//p' "$O/state.txt" | tail -n 1)
  [[ "$POOL" =~ ^[1-9][0-9]*$ ]] || POOL=$DECODE_POOL
else
  POOL=$FILLER_POOL
fi
kv workload_pool "$POOL"
kv prompt_set "$PROMPT_SET"

if [ "$MODE" = refsmoke ]; then
  step "refsmoke: B's prose prompt alone on the reference pair"
  mark ""
  timeout --kill-after=10 "$WORK_S" $PY "$IN/workload.py" refsmoke "$O/ref" "$MODEL" --prompt "$PROMPT_SET" >> "$O/workload.log" 2>&1
  kv ref_rc "$?"
  sleep "$IDLE_S"
  stop_all
elif [ "$MODE" = stall ]; then
  step "stall: A, fillers, B on the decode radix cache, no reference"
  mark ""
  timeout --kill-after=10 "$WORK_S" $PY "$IN/workload.py" e2e "$O/run" "$MODEL" --pool "$POOL" >> "$O/workload.log" 2>&1
  kv stall_rc "$?"
  sleep "$IDLE_S"
  stop_all
elif [ "$MODE" = e2e ] || [ "$MODE" = e2e-noref ]; then
  step "e2e: A, fillers, B"
  mark ""
  timeout --kill-after=10 "$WORK_S" $PY "$IN/workload.py" e2e "$O/run" "$MODEL" --pool "$POOL" --prompt "$PROMPT_SET" >> "$O/workload.log" 2>&1
  kv e2e_rc "$?"
  # SGLang's idle check runs when the scheduler has nothing to do, so the servers sit idle before they stop.
  sleep "$IDLE_S"
  # A decode server silent until it is stopped logs nothing after its last batch line, so the stop time closes that last gap for the verdict.
  kv decode_stop_epoch "$(date +%s)"
  stop_all
  if [ "$MODE" = e2e-noref ]; then
    kv ref_rc "none-by-design"
  else
  step "e2e: reference on fresh servers, decode radix cache off"
  if pair "-ref" off "$TB" 1; then
    mark "-ref"
    kv decode-ref_pool_actual "$(grep -oE 'max_total_num_tokens=[0-9]+' "$O/decode-ref.log" | tail -n 1 | cut -d= -f2)"
    timeout --kill-after=10 "$WORK_S" $PY "$IN/workload.py" ref "$O/ref" "$MODEL" --b-from "$O/run" --prompt "$PROMPT_SET" >> "$O/workload.log" 2>&1
    kv ref_rc "$?"
    sleep "$IDLE_S"
  else
    kv ref_rc "pair-failed"
  fi
  stop_all
  fi
else
  step "perf: warm-up, then the seeded multi-turn workload"
  mark ""
  timeout --kill-after=10 "$WORK_S" $PY "$IN/workload.py" perf "$O/perf" "$MODEL" >> "$O/workload.log" 2>&1
  kv perf_rc "$?"
  sleep "$IDLE_S"
  stop_all
fi
trap - EXIT

# Every file the servers imported from the checkout, hashed again now that they have stopped, and checked against the state's commit.
# The generated version module has no blob in the manifest, so it is held to the sha256 the image check recorded instead.
# A compiled extension that no manifest names is built with the image, as the LPM gate run found srt/mem_cache/rust_tree_core/mem_cache.cpython-312-x86_64-linux-gnu.so on this same image.
# It is set apart as an EXTENSION line with its path under SRC and its sha256, and the verdict holds each path to one sha256 across every cycle.
# Any other imported file that no manifest names is still a mismatch.
$PY - "$IN/tree-$S.txt" "$SRC" "$O/loaded" "$GENERATED" "$GEN_SHA" > "$O/loaded-check.txt" 2>&1 <<'PY'
import glob, hashlib, importlib.machinery, os, sys
manifest, src, loaded, generated, gen_sha = sys.argv[1:]
gen_path = os.path.join(src, generated)
ext_suffixes = tuple(importlib.machinery.EXTENSION_SUFFIXES)
want = {}
for line in open(manifest):
    meta, path = line.rstrip("\n").split("\t", 1)
    want[os.path.join(src, path)] = meta.split()[2]
roles, bad, rc_roles, gen_roles, exts = {}, [], set(), set(), {}
for f in sorted(glob.glob(os.path.join(loaded, "*.txt"))):
    role = os.path.basename(f).rsplit("-", 1)[0]
    lines = [x.strip() for x in open(f) if x.strip() and not x.startswith("#")]
    roles[role] = roles.get(role, 0) + len(lines)
    for p in lines:
        data = open(p, "rb").read()
        if p == gen_path and p not in want:
            have = hashlib.sha256(data).hexdigest()
            gen_roles.add(role)
            if have != gen_sha:
                bad.append(f"{role} {p} sha256 {have} want {gen_sha}")
            continue
        if p not in want and p.endswith(ext_suffixes):
            exts.setdefault(os.path.relpath(p, src), set()).add(hashlib.sha256(data).hexdigest())
            continue
        have = hashlib.sha1(b"blob %d\0" % len(data) + data).hexdigest()
        if want.get(p) != have:
            bad.append(f"{role} {p} {have} want {want.get(p)}")
        if p.endswith("/srt/mem_cache/radix_cache.py"):
            rc_roles.add(role)
print("roles=" + ",".join(f"{r}:{n}" for r, n in sorted(roles.items())))
print("mismatched=%d" % len(bad))
print("radix_cache_loaded_by=" + ",".join(sorted(rc_roles)))
print("generated_loaded_by=" + ",".join(sorted(gen_roles)))
print("extensions=%d" % len(exts))
for b in bad:
    print("MISMATCH " + b)
for rel, shas in sorted(exts.items()):
    for h in sorted(shas):
        print(f"EXTENSION {rel} sha256 {h}")
PY
kv loaded_mismatched "$(sed -n 's/^mismatched=//p' "$O/loaded-check.txt")"
kv loaded_roles "$(sed -n 's/^roles=//p' "$O/loaded-check.txt")"
kv radix_cache_loaded_by "$(sed -n 's/^radix_cache_loaded_by=//p' "$O/loaded-check.txt")"
kv generated_loaded_by "$(sed -n 's/^generated_loaded_by=//p' "$O/loaded-check.txt")"
kv loaded_extensions "$(sed -n 's/^extensions=//p' "$O/loaded-check.txt")"

# The log lines a reader needs: SGLang's pool checks, assertions, double frees and tracebacks, from every server.
for f in "$O"/prefill*.log "$O"/decode*.log; do
  [ -e "$f" ] || continue
  grep -nE 'memory leak detected|Mem Leak Detected|pool-bytes|AssertionError|assert |double free|StateCheckError|Traceback|Error|CRITICAL|cached-token' "$f" \
    | grep -vE 'Uvicorn running|DeprecationWarning' | head -n 200 > "${f%.log}.lines.txt"
done
kv ended "$(date +%s)"
exit 0
