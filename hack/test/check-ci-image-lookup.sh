#!/usr/bin/env bash
# Checks the lookup the image build makes before it pushes an immutable tag, with aws, docker and make as stubs.
#
#   bash hack/test/check-ci-image-lookup.sh
#
# Three things are held together here, because each was wrong alone while the other two looked fine:
# what hack/ci-image-digest.sh does with each answer ECR can give, what the two build steps in
# .github/workflows/ci.yml do with its verdict, and whether the push role is granted the call at all.
# The steps are read out of the workflow file, so a step that goes back to an inline lookup is the one tested.
set -uo pipefail
cd "$(dirname "$0")/../.." || exit 1
REPO="$PWD"
fails=0
ok() { echo "ok: $*"; }
bad() { echo "FAIL: $*"; fails=$((fails + 1)); }
python3 -c 'import yaml' 2>/dev/null || { echo "FAIL: PyYAML is needed to read the workflow's steps"; exit 1; }
work=$(mktemp -d) && [[ -n "$work" ]] || { echo "FAIL: no scratch directory"; exit 1; }
trap 'rm -rf "$work"' EXIT
mkdir -p "$work/bin"
DIGEST="sha256:$(printf 'a%.0s' {1..64})"
PUSHED="sha256:$(printf 'b%.0s' {1..64})"

# The aws stub answers from $AWS_MODE and records its arguments, so a case can show what was asked.
cat >"$work/bin/aws" <<'STUB'
#!/usr/bin/env bash
echo "aws $*" >>"$CALLS"
case "$AWS_MODE" in
  found) echo "$FOUND_DIGEST" ;;
  none) echo "None" ;;
  absent) echo "An error occurred (ImageNotFoundException) when calling the DescribeImages operation: The image with imageId {imageDigest:'null', imageTag:'t'} does not exist" >&2; exit 254 ;;
  denied) echo "An error occurred (AccessDeniedException) when calling the DescribeImages operation: User is not authorized to perform: ecr:DescribeImages" >&2; exit 254 ;;
  throttled) echo "An error occurred (ThrottlingException) when calling the DescribeImages operation: Rate exceeded" >&2; exit 254 ;;
  norepo) echo "An error occurred (RepositoryNotFoundException) when calling the DescribeImages operation: The repository does not exist" >&2; exit 254 ;;
esac
STUB
# docker and make record the build and the push, and docker inspect answers with the digest a push would have produced.
cat >"$work/bin/docker" <<'STUB'
#!/usr/bin/env bash
echo "docker $*" >>"$CALLS"
[ "$1" = inspect ] && echo "registry.example.com/repo@$PUSHED_DIGEST"
exit 0
STUB
cat >"$work/bin/make" <<'STUB'
#!/usr/bin/env bash
echo "make $*" >>"$CALLS"
STUB
chmod +x "$work/bin/"*
export CALLS="$work/calls" FOUND_DIGEST="$DIGEST" PUSHED_DIGEST="$PUSHED"

# lookup MODE: runs the script against the stub; leaves $out, $err and $rc.
lookup() {
  : >"$CALLS"
  out=$(AWS_MODE="$1" PATH="$work/bin:$PATH" "$REPO/hack/ci-image-digest.sh" some-repo abc123 2>"$work/err"); rc=$?
  err=$(cat "$work/err")
}
lookup found;     [[ $rc == 0 && $out == "$DIGEST" ]] && ok "a tag ECR holds gives its digest" || bad "found: rc=$rc out='$out'"
grep -q -- '--repository-name some-repo --image-ids imageTag=abc123' "$CALLS" && ok "the lookup names the repository and the tag it was given" || bad "the lookup asked: $(cat "$CALLS")"
lookup absent;    [[ $rc == 0 && -z $out ]] && ok "a tag ECR says it does not hold gives nothing and succeeds" || bad "absent: rc=$rc out='$out'"
lookup denied;    [[ $rc == 3 && -z $out && $err == *"ecr:DescribeImages"* ]] && ok "a refused lookup is reported as a missing permission" || bad "denied: rc=$rc out='$out' err='$err'"
lookup throttled; [[ $rc == 1 && -z $out && $err == *"Rate exceeded"* ]] && ok "any other failure fails with ECR's own words" || bad "throttled: rc=$rc out='$out' err='$err'"
lookup norepo;    [[ $rc == 1 && -z $out ]] && ok "a missing repository is a failure, not a missing tag" || bad "norepo: rc=$rc out='$out'"
lookup none;      [[ $rc == 1 && -z $out ]] && ok "a success that carries no digest is a failure" || bad "none: rc=$rc out='$out'"

# The two build steps, as the workflow file holds them.
python3 - "$REPO/.github/workflows/ci.yml" "$work" <<'PY'
import sys, yaml
wf = yaml.safe_load(open(sys.argv[1]))
steps = {s.get("id"): s for s in wf["jobs"]["build-push"]["steps"]}
for step_id in ("build", "build_gateway"):
    open(f"{sys.argv[2]}/{step_id}.sh", "w").write(steps[step_id]["run"])
PY
# step ID MODE: runs one build step from the repository root, as the runner does; leaves $rc, $log and the step's outputs.
step() {
  : >"$CALLS"; : >"$work/output"
  log=$(cd "$REPO" && AWS_MODE="$2" PATH="$work/bin:$PATH" GITHUB_OUTPUT="$work/output" GITHUB_SHA=abc123 \
    REGISTRY=registry.example.com ECR_REPOSITORY=op ECR_GATEWAY_REPOSITORY=gw bash -e "$work/$1.sh" 2>&1); rc=$?
}
pushed() { grep -qE '^(make docker-push|docker push)' "$CALLS"; }
for id in build build_gateway; do
  [[ -s "$work/$id.sh" ]] || { bad "$id: the step was not found in the workflow"; continue; }
  # Each step must ask about its own repository: the operator's digest reused for the gateway would publish the wrong image.
  case "$id" in build) repo=op ;; build_gateway) repo=gw ;; esac
  step "$id" found
  grep -q -- "--repository-name $repo --image-ids imageTag=abc123" "$CALLS" \
    && ok "$id: the lookup asks about $repo at this commit" || bad "$id: the lookup asked: $(cat "$CALLS")"
  [[ $rc == 0 ]] && ! pushed && grep -qx "digest=$DIGEST" "$work/output" \
    && ok "$id: a commit already in ECR is reused and nothing is pushed" || bad "$id found: rc=$rc pushed=$(pushed && echo yes || echo no) output=$(cat "$work/output") log=$log"
  step "$id" absent
  [[ $rc == 0 ]] && pushed && grep -qx "digest=$PUSHED" "$work/output" && [[ $log != *"::warning::"* ]] \
    && ok "$id: a commit ECR does not hold is built and pushed" || bad "$id absent: rc=$rc output=$(cat "$work/output") log=$log"
  step "$id" denied
  [[ $rc == 0 ]] && pushed && [[ $log == *"::warning::"*"ecr:DescribeImages"* ]] \
    && ok "$id: a refused lookup pushes and says which permission is missing" || bad "$id denied: rc=$rc log=$log"
  step "$id" throttled
  [[ $rc != 0 ]] && ! pushed && [[ $log == *"::error::"* ]] \
    && ok "$id: a lookup that failed for another reason stops before the push" || bad "$id throttled: rc=$rc pushed=$(pushed && echo yes || echo no) log=$log"
done

# Every ECR call the build makes with the push role must be one the role's policy allows on both repositories.
# The policy is read statement by statement with its comments removed, so a grant that is commented out, or that sits
# in a statement naming one repository, is not counted.
used=$(grep -hoE '^[^#]*\baws ecr [a-z-]+' hack/ci-image-digest.sh .github/workflows/ci.yml | grep -oE 'aws ecr [a-z-]+' | awk '{print $3}' | sort -u)
[[ -n "$used" ]] || bad "found no aws ecr call to check, so this check checked nothing"
for sub in $used; do
  action="ecr:$(sed -E 's/(^|-)([a-z])/\U\2/g' <<<"$sub")"
  if why=$(python3 - infra/aws/bootstrap/oidc.tf "$action" 2>&1 <<'PY'
import re, sys
text = re.sub(r"(#|//).*", "", open(sys.argv[1]).read())
doc = re.search(r'data "aws_iam_policy_document" "ci_image_push" \{(.*?)\n\}', text, re.S)
if not doc:
    sys.exit("the push role's policy document was not found")
need = {"aws_ecr_repository.operator.arn", "aws_ecr_repository.gateway.arn"}
for st in re.findall(r"statement \{(.*?)\n  \}", doc.group(1), re.S):
    actions = re.search(r"actions\s*=\s*\[(.*?)\]", st, re.S)
    resources = re.search(r"resources\s*=\s*\[(.*?)\]", st, re.S)
    if not actions or not resources or not re.search(r'effect\s*=\s*"Allow"', st):
        continue
    if f'"{sys.argv[2]}"' not in actions.group(1):
        continue
    named = {r.strip().strip('"') for r in resources.group(1).split(",") if r.strip()}
    if need <= named or "*" in named:
        sys.exit(0)
    sys.exit(f"it is allowed on {sorted(named)}, not on both repositories")
sys.exit("no Allow statement names it")
PY
  ); then ok "the push role is allowed $action on both repositories"; else bad "the build calls aws ecr $sub and the push role's policy does not cover it: $why"; fi
done
# A lookup whose error is thrown away is how the missing grant stayed hidden.
if grep -nE '^[^#]*aws ecr .*2>/dev/null' .github/workflows/ci.yml hack/ci-image-digest.sh; then bad "an aws ecr call discards its error"; else ok "no aws ecr call discards its error"; fi

[[ $fails == 0 ]] || { echo "$fails check(s) failed"; exit 1; }
echo "all checks passed"
