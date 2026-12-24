#!/usr/bin/env bash
# Checks that every script that can buy an instance refuses without SESSION_CONFIRM=yes, with aws a recording stub.
#
#   bash hack/test/check-buyers-need-confirmation.sh
#
# The approval rule was a line each new runner copied, and five older runners never had it.
# The first part finds the buyers instead of listing them: a script under hack/ or oss/ that calls spot_launch,
# aws ec2 run-instances, aws eks create-nodegroup or a nodegroup scale-up must hold the refusal above its first such call.
# A library is held either the same way or through every script that sources it.
# A script that sources one for a free rehearsal is held by its own rule instead: it must stop unless aws is a stub in this repository.
# The second part runs the runners that had no refusal and reads what the stub was asked.
set -uo pipefail
cd "$(dirname "$0")/../.." || exit 1
fails=0
ok() { echo "ok: $*"; }
bad() { echo "FAIL: $*"; fails=$((fails + 1)); }
W=$(mktemp -d) && [[ -n "$W" ]] || { echo "FAIL: no scratch directory"; exit 1; }
trap 'rm -rf "$W"' EXIT

git ls-files 'hack/*.sh' 'hack/**/*.sh' 'oss/**/*.sh' >"$W/files"
python3 - "$W/files" >"$W/static" 2>&1 <<'PY'
import os, re, sys

BUY = re.compile(r"\bspot_launch\s+[\"$]|\baws\s+ec2\s+run-instances\b|\baws\s+eks\s+create-nodegroup\b|\baws\s+autoscaling\s+set-desired-capacity\b")
SCALE = re.compile(r"\baws\s+eks\s+update-nodegroup-config\b")
GATE = re.compile(r"\[\[?\s*\"\$\{SESSION_CONFIRM:-\}\"\s*(=|==|!=)\s*\"?yes\"?\s*\]\]?")

def code_lines(path):
    """The file's commands, one per logical line, with comments, echoed text and continuation breaks removed."""
    out, pending, start = [], "", 0
    for n, raw in enumerate(open(path, encoding="utf-8", errors="replace").read().splitlines(), 1):
        line = re.sub(r"(^|\s)#.*", "", raw)
        if not pending:
            start = n
        if line.endswith("\\"):
            pending += line[:-1] + " "
            continue
        out.append((start, pending + line))
        pending = ""
    return out

def buys(path):
    found = []
    for n, line in code_lines(path):
        # A command a script only prints, as advice to the reader, buys nothing.
        if re.match(r"\s*(echo|printf|say|note|log|fail|die)\b", line):
            continue
        if BUY.search(line):
            found.append(n)
        # A scale to zero is the opposite of a purchase; any other size, a variable one included, is one.
        elif SCALE.search(line) and not re.search(r"desiredSize=0\b", line):
            found.append(n)
    return found

STOPS = re.compile(r"\b(fail|die|refuse|exit|return)\b")

def gate(path):
    lines = code_lines(path)
    for i, (n, line) in enumerate(lines):
        if not GATE.search(line):
            continue
        if STOPS.search(line):
            return n
        # A test that opens a branch is a refusal only when the branch stops the script.
        # One that prints a warning and goes on is the shape this check exists to refuse.
        if re.search(r"\bthen\b", line):
            for _, inner in lines[i + 1:]:
                if re.match(r"\s*(fi|else|elif)\b", inner):
                    break
                if STOPS.search(inner):
                    return n
    return None

STUB_ONLY = re.compile(r"\[\s*\"\$\(command -v aws\)\"\s*=\s*\"\$PWD/hack/test/[^\"]*/stubs/aws\"\s*\]\s*\|\|\s*(die|fail)\b")

def held(path):
    return gate(path) is not None or any(STUB_ONLY.search(line) for _, line in code_lines(path))

files = [f for f in open(sys.argv[1]).read().split() if not re.search(r"(^hack/test/|-test\.sh$|/test[-_][^/]*\.sh$)", f)]
problems, buyers = [], 0
for f in files:
    b = buys(f)
    if not b:
        continue
    buyers += 1
    g = gate(f)
    if g is not None and g < min(b):
        continue
    base = os.path.basename(f)
    sourcing = [o for o in files if o != f and re.search(r"^\s*(\.|source)\s+[^#\n]*\b" + re.escape(base), open(o, errors="replace").read(), re.M)]
    if "/lib/" in f and sourcing:
        loose = [o for o in sourcing if not held(o)]
        if loose:
            problems.append(f"{f}:{min(b)} buys, and {', '.join(loose)} sources it with no refusal")
        continue
    problems.append(f"{f}:{min(b)} buys with no SESSION_CONFIRM refusal above it")
print(f"buyers={buyers}")
print("\n".join(problems))
sys.exit(1 if problems else 0)
PY
rc=$?
n=$(sed -n 's/^buyers=//p' "$W/static")
# Sixteen scripts bought when this was written; a count near zero would mean the patterns stopped matching, not that nothing buys.
if [[ "${n:-0}" -ge 16 ]]; then ok "$n scripts that can buy were found"; else bad "only ${n:-0} buyers were found, so the search is not reading what it should: $(cat "$W/static")"; fi
if [[ $rc == 0 ]]; then ok "each of them holds the refusal above its first purchase, or is a library every caller of which does"; else bad "$(grep -v '^buyers=' "$W/static")"; fi

# The same finder must see a purchase and a missing refusal when one is planted, or its silence above means nothing.
mkdir -p "$W/plant/hack"
printf '#!/usr/bin/env bash\naws eks update-nodegroup-config --cluster-name c --nodegroup-name g \\\n  --scaling-config minSize=0,maxSize=1,desiredSize=1\n' >"$W/plant/hack/a.sh"
printf '#!/usr/bin/env bash\n# [ "${SESSION_CONFIRM:-}" = yes ] || exit 1\nIID=$(spot_launch "$REGION" x)\n' >"$W/plant/hack/b.sh"
printf '#!/usr/bin/env bash\nIID=$(aws ec2 run-instances --image-id x)\n[ "${SESSION_CONFIRM:-}" = yes ] || exit 1\n' >"$W/plant/hack/c.sh"
printf '#!/usr/bin/env bash\n[ "${SESSION_CONFIRM:-}" = yes ] || exit 1\naws eks create-nodegroup --cluster-name c\n' >"$W/plant/hack/d.sh"
printf '#!/usr/bin/env bash\naws eks update-nodegroup-config --scaling-config minSize=0,maxSize=1,desiredSize=0\necho "aws ec2 run-instances"\n' >"$W/plant/hack/e.sh"
mkdir -p "$W/plant/hack/lib"
printf 'scale() { aws eks update-nodegroup-config --scaling-config "desiredSize=$1"; }\n' >"$W/plant/hack/lib/grow.sh"
printf '#!/usr/bin/env bash\n. hack/lib/grow.sh\nscale 2\n' >"$W/plant/hack/f.sh"
printf '#!/usr/bin/env bash\n[ "$(command -v aws)" = "$PWD/hack/test/x/stubs/aws" ] || die "not the stub"\n. hack/lib/grow.sh\n' >"$W/plant/hack/g.sh"
# A test of the variable that only warns, and one whose branch stops the script.
printf '#!/usr/bin/env bash\nif [ "${SESSION_CONFIRM:-}" != yes ]; then\n  echo "no approval was given"\nfi\naws ec2 run-instances --image-id x\n' >"$W/plant/hack/h.sh"
printf '#!/usr/bin/env bash\nif [ "${SESSION_CONFIRM:-}" != yes ]; then\n  echo "no approval was given"\n  exit 1\nfi\naws ec2 run-instances --image-id x\n' >"$W/plant/hack/i.sh"
sed -n '/^python3 - "\$W\/files"/,/^PY$/p' "$0" | sed '1d;$d' >"$W/finder.py"
planted=$(cd "$W/plant" && printf 'hack/%s.sh\n' a b c d e f g h i lib/grow >files && python3 "$W/finder.py" files 2>&1)
if [[ "$planted" == *"buyers=7"* && "$planted" == *"hack/h.sh:5 buys"* && "$planted" != *"hack/i.sh"* && "$planted" == *"hack/lib/grow.sh:1 buys, and hack/f.sh sources it with no refusal"* && "$planted" == *"hack/a.sh:2 buys"* && "$planted" == *"hack/b.sh:3 buys"* && "$planted" == *"hack/c.sh:2 buys"* && "$planted" != *"hack/d.sh"* && "$planted" != *"hack/e.sh"* ]]; then
  ok "the finder reports a planted scale-up, a commented-out refusal and a refusal below the purchase, and an ungated script that sources a buying library, and a test that only warns, and passes a gated one, a branch that exits, a scale-down and a stub-only rehearsal"
else
  bad "the finder on planted scripts: $planted"
fi

# The two cluster runners register a scale-down deadline before they buy, and a refusal after it leaves that schedule behind.
for t in hack/m5c-matrix.sh hack/m5b-gpu-session.sh; do
  asked=$(grep -nE '^\s*if \[ "\$(shared|gpu)_nodes" -eq 0 \] && \[ "\$\{SESSION_CONFIRM:-\}" != yes \]; then$' "$t" | head -n 1 | cut -d: -f1)
  armed=$(grep -nE '^\s*ttl_arm ' "$t" | head -n 1 | cut -d: -f1)
  if [[ -n "$asked" && -n "$armed" && "$asked" -lt "$armed" ]]; then
    ok "$t asks for the approval at line $asked, before it registers the deadline at line $armed"
  else
    bad "$t registers its deadline at line ${armed:-none} and asks for the approval at line ${asked:-none}"
  fi
  # The second refusal, inside the scale-up, runs after a look that may have failed, so it leaves the group alone too.
  second=$(awk '/^ *if \[ "\$\{SESSION_CONFIRM:-\}" != yes \]; then$/{on=1} on{print} on&&/^ *fi$/{exit}' "$t")
  [[ "$second" == *CLEANED=1*fail* ]] && ok "$t leaves the node group alone when its second look finds no card" || bad "$t: the second refusal is: $second"
  # The refusal runs with the runner's EXIT trap set, and that trap scales the node group down and deletes the study's namespaces.
  # A group another run has just scaled up has no node yet, so this run would end it.
  # Neither runner starts on stubs this far, so the refusal itself is taken out and run under a trap of the same shape.
  block=$(sed -n "${asked:-1},/^ *fi\$/p" "$t")
  said=$(WORK=$(mktemp -d "$W/work.XXXX") bash -c '
    CLEANED=0; shared_nodes=0; gpu_nodes=0
    cleanup() { [ "$CLEANED" = 1 ] && return 0; echo "SCALED DOWN"; }
    trap cleanup EXIT
    fail() { echo "refused: $*"; exit 1; }
    unset SESSION_CONFIRM
    eval "$1"
    echo "went on"' _ "$block" 2>&1)
  if [[ "$said" == "refused: SESSION_CONFIRM=yes is required"* && "$said" != *"SCALED DOWN"* ]]; then
    ok "$t refuses without the approval and leaves the node group and namespaces of another run alone"
  else
    bad "$t without the approval: $said"
  fi
done

# The runners that had no refusal, started with nothing but a stub aws: each must name the variable and ask nothing.
mkdir -p "$W/bin"
printf '#!/usr/bin/env bash\necho "aws $*" >>"%s/calls"\nexit 0\n' "$W" >"$W/bin/aws"
chmod +x "$W/bin/aws"
for t in hack/m5b-scheduler-microtest.sh hack/attention-microbench.sh hack/m5b-price-of-protection.sh hack/queuelab-gpu-session.sh \
  hack/m5c-gpu-session.sh hack/holdcap-conformance/session.sh hack/sweeper-exercise.sh; do
  : >"$W/calls"
  # The environment is built from nothing, since a shell set up for a study run makes a runner refuse for another reason first.
  # m5c-gpu-session refuses a run without its repetitions and purpose first, so they are given and the approval alone is missing.
  out=$(env -i HOME="$HOME" TMPDIR="${TMPDIR:-/tmp}" PATH="$W/bin:$PATH" OUT="$W/out-$(basename "$t" .sh)" AWS_PROFILE=gpu-lab SWEEPER_ACCOUNT=111122223333 \
    LAB_ACCOUNT=111122223333 GPUAAS_LAB_ENV="$W/no-lab.env" REPS=1 PURPOSE=new-measurement HYPOTHESIS=h STOPPING_RULE=s REQUIRE_CLEAN_TREE=0 \
    timeout 60 bash "$t" 2>&1); rc=$?
  if [[ $rc != 0 && "$out" == *"SESSION_CONFIRM=yes is required"* && ! -s "$W/calls" ]]; then
    ok "$t refuses without the approval and asks AWS nothing"
  else
    bad "$t without the approval exited $rc after $(wc -l <"$W/calls") AWS call(s): $(tail -n 2 <<<"$out")"
  fi
done

[[ $fails == 0 ]] || { echo "$fails check(s) failed"; exit 1; }
echo "all checks passed"
