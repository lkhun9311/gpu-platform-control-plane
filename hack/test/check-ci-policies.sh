#!/usr/bin/env bash
# Checks the rights of the CI plan and apply roles, and that each rule of the check can fail.
#
#   TERRAFORM=/path/to/terraform bash hack/test/check-ci-policies.sh
#
# The policies are rendered by terraform console in a module without a provider or a backend, so nothing here reaches AWS.
# The cluster root's modules are downloaded once from the Terraform registry, because the rights follow from what they make.
# Every rule is then broken once in a copy, and the check must name that rule.
set -uo pipefail
cd "$(dirname "$0")/../.." || exit 1
REPO="$PWD"
TERRAFORM="${TERRAFORM:-terraform}"
command -v "$TERRAFORM" >/dev/null || { echo "FAIL: no terraform at '$TERRAFORM'"; exit 1; }
W=$(mktemp -d) && [[ -n "$W" ]] || { echo "FAIL: no scratch directory"; exit 1; }
trap 'rm -rf "$W"' EXIT
fails=0

# A run in a copy, because terraform console writes beside the module.
copy_tree() {
  # The cluster root reads the nodes' script with file(), so terraform refuses a copy of its .tf files alone.
  rm -rf "$1" && mkdir -p "$1/infra/aws/bootstrap/ci-policies" "$1/infra/aws/cluster" "$1/.github/workflows" &&
    cp "$REPO"/infra/aws/bootstrap/*.tf "$1/infra/aws/bootstrap/" &&
    cp "$REPO"/infra/aws/bootstrap/ci-policies/*.tf "$1/infra/aws/bootstrap/ci-policies/" &&
    cp "$REPO"/infra/aws/cluster/{*.tf,*.sh,.terraform.lock.hcl} "$1/infra/aws/cluster/" &&
    mkdir -p "$1/hack" && cp "$REPO/hack/ci-check-rights.sh" "$1/hack/" &&
    cp "$REPO"/.github/workflows/{infra,destroy}.yml "$1/.github/workflows/"
}

render() {
  local tree="$1"
  # As long as the real values, because the size rule counts them.
  cat >"$tree/infra/aws/bootstrap/ci-policies/test.auto.tfvars" <<'VARS'
account_id       = "111122223333"
region           = "ap-northeast-2"
project          = "gpu-platform-control-plane"
state_bucket_arn = "arn:aws:s3:::test-state"
state_key_arn    = "arn:aws:kms:ap-northeast-2:111122223333:key/00000000-0000-0000-0000-000000000001"
cluster_key_arn  = "arn:aws:kms:ap-northeast-2:111122223333:key/00000000-0000-0000-0000-000000000002"
VARS
  # The console prints a string as a quoted literal, so the JSON comes out encoded twice.
  (cd "$tree/infra/aws/bootstrap/ci-policies" &&
    env -u TF_DATA_DIR "$TERRAFORM" console <<<'jsonencode({ apply = { for k, v in { read = local.reads, state = local.apply_state, network = local.network, cluster = local.cluster, identity = local.identity } : k => jsonencode({ Version = "2012-10-17", Statement = v }) }, plan = { read = jsonencode({ Version = "2012-10-17", Statement = local.reads }), state = jsonencode({ Version = "2012-10-17", Statement = local.plan_state }) }, boundary = jsonencode({ Version = "2012-10-17", Statement = local.boundary }), region = var.region, account = var.account_id, state_key = var.state_key_arn, cluster_key = var.cluster_key_arn, project = var.project })') \
    >"$tree/console.out" 2>"$tree/console.err" &&
    python3 -c 'import json,sys; json.dump(json.loads(json.loads(sys.stdin.read())), sys.stdout)' <"$tree/console.out" >"$tree/rendered.json" 2>>"$tree/console.err"
}

# "terraform get" fetches the modules and nothing else: no provider, no backend.
copy_tree "$W/clean" || { echo "FAIL: no copy"; exit 1; }
(cd "$W/clean/infra/aws/cluster" && env -u TF_DATA_DIR "$TERRAFORM" get >"$W/get.out" 2>&1) &&
  mv "$W/clean/infra/aws/cluster/.terraform/modules" "$W/modules" || { echo "FAIL: the cluster root's modules were not downloaded"; cat "$W/get.out"; exit 1; }
render "$W/clean" || { echo "FAIL: the policies did not render"; cat "$W/clean/console.err"; exit 1; }
if out=$(python3 hack/test/check_ci_policies.py "$W/clean" "$W/clean/rendered.json" "$W/modules" 2>&1); then
  echo "ok: the CI roles' policies hold every rule"
else
  echo "FAIL: the CI roles' policies"; echo "$out"; exit 1
fi

# mutate NAME RULE FILE PYTHON-EXPRESSION-ON-s
mutate() {
  local name="$1" rule="$2" file="$3" expr="$4" out rc
  copy_tree "$W/m" || { echo "FAIL: $name: no copy"; fails=$((fails + 1)); return; }
  # An edit that changes nothing would leave a rule untested and look like a missed mutation, so it is its own failure.
  if ! python3 - "$W/m/$file" "$expr" <<'PY'
import re, sys
p, expr = sys.argv[1:]
s = open(p).read()
new = eval(expr)
if new == s:
    sys.exit("the edit changed nothing")
open(p, "w").write(new)
PY
  then echo "FAIL: $name: the mutation did not apply"; fails=$((fails + 1)); return; fi
  render "$W/m" || { echo "FAIL: $name: the mutated policies did not render"; cat "$W/m/console.err"; fails=$((fails + 1)); return; }
  out=$(python3 hack/test/check_ci_policies.py "$W/m" "$W/m/rendered.json" "${MODULES:-$W/modules}" 2>&1); rc=$?
  if [[ "$rc" == 1 ]] && grep -q "^$rule: " <<<"$out"; then
    echo "ok: refused: $name"
  else
    echo "FAIL: not refused by $rule: $name (exit $rc)"; echo "$out"; fails=$((fails + 1))
  fi
}

P=infra/aws/bootstrap/ci-policies
mutate "a service wildcard in the apply role" wildcard $P/apply.tf 's.replace("\"ec2:DeleteVpc\"", "\"ec2:*\"")'
mutate "a prefix wildcard in the plan role" wildcard $P/reads.tf 's.replace("\"ec2:DescribeVpcs\"", "\"ec2:Describe*\"")'
mutate "everything in the boundary" wildcard $P/boundary.tf 's.replace("\"eks:DescribeCluster\"", "\"*\"")'
mutate "a service wildcard in the boundary" wildcard $P/boundary.tf 's.replace("\"eks:DescribeCluster\"", "\"eks:*\"")'
mutate "NotAction in the apply role" wildcard $P/apply.tf 's.replace("Action   = [\"kms:DeleteAlias\"]", "NotAction = [\"kms:DeleteAlias\"]")'
mutate "a role taken out of any cluster's instance profile" scope $P/apply.tf 's.replace("      Resource = \"${local.arn_kms}:alias/eks/${var.cluster_name}\"\n    },\n", "      Resource = \"${local.arn_kms}:alias/eks/${var.cluster_name}\"\n    },\n    {\n      Sid = \"X\"\n      Effect = \"Allow\"\n      Action = [\"iam:RemoveRoleFromInstanceProfile\"]\n      Resource = \"${local.arn_iam}:instance-profile/eks-*\"\n    },\n")'
mutate "a wildcard in another bootstrap role" wildcard infra/aws/bootstrap/ttl.tf 's.replace("eks:UpdateNodegroupConfig", "eks:*")'
mutate "a role made without the boundary" boundary $P/apply.tf 's.replace("      Condition = local.bounded\n", "")'
mutate "a policy attached without the boundary" boundary $P/apply.tf 's.replace("merge(local.bounded, {", "merge({}, {")'
mutate "any policy attached" boundary $P/apply.tf 's.replace("\"iam:PolicyARN\"", "\"iam:Other\"")'
mutate "the boundary's removal no longer denied" boundary $P/apply.tf 's.replace("iam:DeleteRolePermissionsBoundary", "iam:DeleteUser")'
mutate "an IAM write in the boundary" boundary $P/boundary.tf 's.replace("\"eks:DescribeCluster\"", "\"iam:CreateRole\"")'
mutate "a cluster role that takes no boundary" boundary infra/aws/cluster/iam.tf 're.sub(r"  permissions_boundary = local.*\n", "", s)'
mutate "node group roles that take no boundary" boundary infra/aws/cluster/eks.tf 's.replace("    iam_role_permissions_boundary = local.permissions_boundary\n", "")'
mutate "a workflow that does not pass the boundary" boundary .github/workflows/infra.yml 're.sub(r"  TF_VAR_permissions.*\n", "", s)'
mutate "a boundary that is not the rendered one" boundary infra/aws/bootstrap/oidc.tf 's.replace("module.ci_policies.boundary", "\"{}\"")'
mutate "a prefix that reaches the reaper's role" foreign-role $P/reads.tf 's.replace("role/${var.cluster_name}-cluster-*", "role/${var.cluster_name}-*")'
mutate "an AWS managed policy back on the apply role" attachment infra/aws/bootstrap/oidc.tf 's + "\nresource \"aws_iam_role_policy_attachment\" \"extra\" {\n  role       = aws_iam_role.ci_apply.name\n  policy_arn = \"arn:aws:iam::aws:policy/PowerUserAccess\"\n}\n"'
mutate "an inline policy on the plan role" attachment infra/aws/bootstrap/oidc.tf 's + "\nresource \"aws_iam_role_policy\" \"extra\" {\n  role   = aws_iam_role.ci_plan.id\n  policy = \"{}\"\n}\n"'
mutate "no region on what takes no resource" region $P/reads.tf 's.replace("      Condition = local.in_region\n", "")'
mutate "the deadline role in every region" region infra/aws/bootstrap/ttl.tf 's.replace("arn:aws:eks:${var.region}:", "arn:aws:eks:*:")'
mutate "a write in the plan role" plan-writes $P/reads.tf 's.replace("\"eks:DescribeAddon\"", "\"eks:DeleteAddon\"")'
mutate "a plan that can overwrite the state" plan-writes $P/outputs.tf 's.replace("[\"s3:GetObject\"]", "[\"s3:PutObject\"]")'
mutate "a key removed whatever its tag" project $P/apply.tf 're.sub(r"(\"kms:DeleteAlias\", \"kms:ScheduleKeyDeletion\"\]\n +Resource  = .*\n) +Condition = local.tagged\n", r"\1", s)'
mutate "a launch from any template" project $P/apply.tf 're.sub(r"(launch-template/\*\"\n) +Condition = local.tagged\n", r"\1", s)'
mutate "a launch into any subnet or group" project $P/apply.tf 're.sub(r"\n +StringEquals = \{ \"aws:ResourceTag/kubernetes.io/cluster/\$\{var.cluster_name\}\" = \[\"owned\", \"shared\"\] \}", "", s)'
mutate "a launch of anybody's image" project $P/apply.tf 's.replace("        StringEquals = { \"ec2:Owner\" = \"amazon\" }\n", "")'
mutate "the state key no longer kept" kept-key $P/apply.tf 's.replace("[var.state_key_arn, var.cluster_key_arn]", "[var.cluster_key_arn]")'
mutate "the clusters' key no longer kept" kept-key $P/apply.tf 's.replace("[var.state_key_arn, var.cluster_key_arn]", "[var.state_key_arn]")'
mutate "an inline policy on a role without the boundary" scope $P/apply.tf 's.replace("        \"iam:PutRolePolicy\",\n        \"iam:UpdateAssumeRolePolicy\",\n      ]\n      Resource  = local", "        \"iam:UpdateAssumeRolePolicy\",\n      ]\n      Resource  = local").replace("        \"iam:DeleteRolePolicy\",\n", "        \"iam:DeleteRolePolicy\",\n        \"iam:PutRolePolicy\",\n")'
mutate "a file system tagged after its creation" scope $P/apply.tf 's.replace("\"elasticfilesystem:CreateAction\" = \"CreateFileSystem\"", "\"aws:RequestedRegion\" = var.region")'
mutate "any security group tagged" scope $P/apply.tf 's.replace("      Condition = { StringEquals = { \"aws:ResourceTag/kubernetes.io", "      Condition = local.tagging\n      Unread    = { StringEquals = { \"aws:ResourceTag/kubernetes.io")'
mutate "a grant on the clusters' key that waits for a service key" scope $P/apply.tf 're.sub(r"(\[\"kms:CreateGrant\"\]\n +Resource = var.cluster_key_arn\n)", r"""\1      Condition = { Bool = { "aws:ViaAWSService" = "true" } }\n""", s)'
mutate "a grant on any key" scope $P/apply.tf 're.sub(r"(\[\"kms:CreateGrant\"\]\n +Resource = )var.cluster_key_arn\n", r"""\1"${local.arn_kms}:key/*"\n""", s)'
mutate "keys made and tagged" scope $P/apply.tf 's.replace("[\"eks:CreateCluster\"", "[\"kms:CreateKey\", \"kms:TagResource\", \"eks:CreateCluster\"")'
mutate "rules of any security group" scope $P/apply.tf 's.replace(":security-group-rule/*", ":security-group*")'
mutate "key reads that wait for a tag" scope $P/reads.tf 's.replace("      Resource = \"${local.arn_kms}:key/*\"\n", "      Resource = \"${local.arn_kms}:key/*\"\n      Condition = local.tagged\n")'
mutate "a boundary for every region" boundary-scope $P/boundary.tf 's.replace("      Condition = local.in_region\n", "")'
mutate "a boundary that changes any interface" boundary-scope $P/boundary.tf 're.sub(r" +\"ec2:\*tachNetworkInterface\", #.*\n", "", s)'
mutate "a boundary that tags anything" boundary-scope $P/boundary.tf 's.replace("\"ec2:CreateAction\" = [", "\"ec2:CreateAction\" = [\"any\", ").replace("[\"ec2:CreateTags\"]", "[\"ec2:CreateImage\"]")'
mutate "a Deny that reaches a read" boundary-scope $P/boundary.tf 's.replace("\"ec2:*Route\"", "\"ec2:De*\"")'
mutate "a boundary with every key" boundary-scope $P/boundary.tf 's.replace("Resource = var.cluster_key_arn", "NotResource = var.state_key_arn")'
mutate "a new write in the boundary with no tag" boundary-scope $P/boundary.tf 's.replace("        \"ec2:DeleteVolume\",\n", "        \"ec2:DeleteVolume\",\n        \"ec2:DeleteSnapshot\",\n")'
mutate "the read of an inline policy missing" provider-calls $P/reads.tf 're.sub(r" +\"iam:GetRolePolicy\".*\n", "", s)'
mutate "the write of an inline policy missing" provider-calls $P/apply.tf 's.replace("        \"iam:PutRolePolicy\",\n        \"iam:UpdateAssumeRolePolicy\",\n      ]\n      Resource  = local", "        \"iam:UpdateAssumeRolePolicy\",\n      ]\n      Resource  = local")'
mutate "a call of a delete missing" provider-calls $P/apply.tf 's.replace("        \"eks:DeleteNodegroup\",\n", "")'
mutate "a call of a refresh missing" provider-calls $P/reads.tf 's.replace("        \"ec2:DescribeNetworkAcls\",\n", "")'
mutate "a resource type nobody read the calls of" provider-calls infra/aws/cluster/efs.tf 's + "\nresource \"aws_sqs_queue\" \"extra\" {\n}\n"'
mutate "a CI run that adopts the VPC's default security group" provider-calls infra/aws/cluster/vpc.tf 're.sub(r"  manage_default_security_group.*\n", "", s)'
mutate "a CI run that makes its own key" provider-calls infra/aws/cluster/eks.tf 're.sub(r"  create_kms_key .*\n", "", s)'
mutate "a provider the calls were not read from" provider-calls infra/aws/cluster/.terraform.lock.hcl 's.replace("5.100.0", "5.101.0")'
mutate "an apply that does not check its rights first" rights-first .github/workflows/infra.yml 's.replace("run: hack/ci-check-rights.sh apply", "run: true")'
mutate "a teardown that stops on the check" rights-first .github/workflows/destroy.yml 's.replace("run: hack/ci-lab-env.sh", "run: hack/ci-lab-env.sh \u0026\u0026 hack/ci-check-rights.sh apply")'
mutate "a policy the check does not look for" rights-first hack/ci-check-rights.sh 's.replace("cluster identity network", "cluster network")'
mutate "a check of another cluster's key" rights-first hack/ci-check-rights.sh 's.replace(":-gpu-platform}", ":-other}")'
mutate "interfaces deleted without a tag" interface infra/aws/bootstrap/reaper.tf 's.replace("aws:ViaAWSService", "aws:SecureTransport")'
mutate "an attachment the apply role may not make" attach-list $P/apply.tf 's.replace("    \"AmazonSSMManagedInstanceCore\",\n", "")'
mutate "a policy a module attaches and the apply role may not" attach-list $P/apply.tf 's.replace("    \"AmazonEKSVPCResourceController\",\n", "")'
mutate "a policy over IAM's size" size $P/apply.tf 's.replace("\"ec2:DeleteVpc\",", "\"ec2:DeleteVpc\"," + "\"ec2:DeleteVpcPadding\"," * 300)'

# The modules are where the inline policy is read from, so a module without one must be noticed, and a second one demanded.
rm -rf "$W/modules2" && cp -r "$W/modules" "$W/modules2" && sed -i 's/dynamic "inline_policy"/dynamic "other"/' "$W/modules2/eks/main.tf"
MODULES="$W/modules2" mutate "a check that finds no inline policy" provider-calls infra/aws/cluster/efs.tf 's + "\n"'

# hack/ci-check-rights.sh against a fake aws that answers from its variables.
mkdir -p "$W/bin" && cat >"$W/bin/aws" <<'EOF'
#!/bin/bash
case "$1 $2" in
  "iam list-attached-role-policies") [[ -n "$HELD" ]] && printf '%s\n' "$HELD" ;;
  "iam get-policy") [[ -n "$BOUNDARY" && "$*" == *":policy/$BOUNDARY" ]] || { echo NoSuchEntity >&2; exit 254; } ;;
  "kms describe-key") [[ -n "$KEY" ]] && printf '%s\t%s\n' "$KEY" "$KEY_ARN" || { echo NotFoundException >&2; exit 254; } ;;
  "eks describe-cluster")
    [[ " $* " == *" --name gpu-platform "* ]] || { echo "wrong cluster: $*" >&2; exit 1; }
    case "$CLUSTER_KEY" in
      none) echo "An error occurred (ResourceNotFoundException) when calling the DescribeCluster operation" >&2; exit 254 ;;
      refused) echo "An error occurred (AccessDeniedException) when calling the DescribeCluster operation" >&2; exit 254 ;;
      *) printf '%s\n' "$CLUSTER_KEY" ;;
    esac ;;
  *) exit 1 ;;
esac
EOF
chmod +x "$W/bin/aws"
OURS=arn:aws:kms:ap-northeast-2:111122223333:key/00000000-0000-0000-0000-000000000002
THEIRS=arn:aws:kms:ap-northeast-2:111122223333:key/00000000-0000-0000-0000-000000000003
A=gpu-platform-ci-apply
ALL="$A-cluster $A-identity $A-network $A-read $A-state"
# rights NAME WANT-STATUS WANT-TEXT JOB [VAR=VALUE...]
rights() {
  local name="$1" want="$2" text="$3" job="$4" out rc; shift 4
  out=$(env PATH="$W/bin:$PATH" LAB_ACCOUNT_ID=test TF_VAR_permissions_boundary_name=gpu-platform-ci-boundary TF_VAR_cluster_key_alias=alias/x \
    HELD="$ALL" BOUNDARY=gpu-platform-ci-boundary KEY=Enabled KEY_ARN="$OURS" CLUSTER_KEY=none "$@" bash "${RIGHTS:-hack/ci-check-rights.sh}" $job 2>&1); rc=$?
  if [[ "$rc" == "$want" && "$out" == *"$text"* ]]; then echo "ok: rights: $name"
  else echo "FAIL: rights: $name (exit $rc)"; echo "$out"; fails=$((fails + 1)); fi
}
rights "everything is there" 0 "holds its policies" apply
rights "the plan role's own two" 0 "holds its policies" plan HELD="$(printf 'gpu-platform-ci-plan-read\tgpu-platform-ci-plan-state')"
rights "the old policies alone" 1 "lacks: $A-cluster $A-identity" apply HELD="PowerUserAccess IAMFullAccess"
rights "one policy missing" 1 "lacks: $A-identity" apply HELD="${ALL/$A-identity /}"
rights "no answer about the role" 1 "could not be read" apply HELD=
rights "no boundary in the account" 1 "boundary gpu-platform-ci-boundary could not be read" apply BOUNDARY=
rights "no boundary in the workflow" 1 "names no permissions boundary" apply TF_VAR_permissions_boundary_name=
rights "no key" 1 "could not be read" apply KEY=
rights "a key on its way out" 1 "is PendingDeletion" apply KEY=PendingDeletion
rights "a key without an ARN" 1 "without an ARN" apply KEY_ARN=
rights "a running cluster with bootstrap's key" 0 "holds its policies" apply CLUSTER_KEY="$OURS"
rights "a running cluster with a session's own key" 1 "schedule the key in use for deletion" apply CLUSTER_KEY="$THEIRS"
rights "a running cluster with no key" 1 "schedule the key in use for deletion" apply CLUSTER_KEY=
rights "no answer about the cluster" 1 "could not be read: An error occurred (AccessDeniedException)" apply CLUSTER_KEY=refused
rights "a plan beside a session's cluster" 0 "holds its policies" plan HELD="$(printf 'gpu-platform-ci-plan-read\tgpu-platform-ci-plan-state')" CLUSTER_KEY="$THEIRS"
rights "no job named" 2 "usage" ""

# Each half of the key's comparison removed once: the fake cluster above must then get through, or the cases prove nothing.
# loosened NAME SED-EXPRESSION CLUSTER_KEY
loosened() {
  sed "$2" hack/ci-check-rights.sh >"$W/loose.sh"
  if cmp -s hack/ci-check-rights.sh "$W/loose.sh"; then echo "FAIL: $1: the mutation did not apply"; fails=$((fails + 1)); return; fi
  RIGHTS="$W/loose.sh" rights "mutated: $1" 0 "holds its policies" apply CLUSTER_KEY="$3"
}
loosened "the key is not compared" 's/"$used" != "$key_arn"/"$used" == ""/' "$THEIRS"
loosened "a refused read counts as no cluster" 's/\*ResourceNotFoundException\*/*Exception*/' refused

[[ "$fails" == 0 ]] || { echo "check-ci-policies: $fails failure(s)"; exit 1; }
echo "check-ci-policies: every rule holds, and every rule can fail"
