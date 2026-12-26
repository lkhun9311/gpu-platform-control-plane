#!/usr/bin/env python3
"""Checks the CI roles' rendered policies and the files that wire them, without AWS.

  check_ci_policies.py TREE RENDERED MODULES

TREE holds infra/aws, hack and .github/workflows; RENDERED is the JSON hack/test/check-ci-policies.sh got from terraform console.
MODULES is the .terraform/modules directory "terraform get" made for the cluster root.
Prints one line per finding, each starting with the rule's name, and exits 1 when there is any.
"""
import fnmatch
import json
import pathlib
import re
import sys

import ci_provider_calls as calls

BOUNDARY = "gpu-platform-ci-boundary"
# An action that gives a role more than it had; each must be refused on a role without the boundary.
RAISES_A_ROLE = {
    "iam:CreateRole",
    "iam:AttachRolePolicy",
    "iam:PutRolePolicy",
    "iam:PutRolePermissionsBoundary",
    "iam:UpdateAssumeRolePolicy",
}
# IAM holds a managed policy to this many characters.
MAX_POLICY = 6144

found = []


def bad(rule, text):
    found.append(f"{rule}: {text}")


def listed(value):
    return value if isinstance(value, list) else [value]


def condition(stmt, op, key):
    return listed(stmt.get("Condition", {}).get(op, {}).get(key, []))


def statements(doc):
    for stmt in doc["Statement"]:
        if "NotAction" in stmt:
            bad("wildcard", f"{stmt['Sid']} uses NotAction, which allows whatever it does not name")
        yield stmt, listed(stmt.get("Action", [])), listed(stmt.get("Resource", []))


def check_role_policy(name, doc, region):
    for stmt, actions, resources in statements(doc):
        if stmt["Effect"] != "Allow":
            continue
        for action in actions:
            if "*" in action or "?" in action:
                bad("wildcard", f"{name}/{stmt['Sid']} allows {action}")
        if "NotResource" in stmt:
            bad("region", f"{name}/{stmt['Sid']} allows everything but a resource")
        for arn in resources:
            if arn == "*":
                if condition(stmt, "StringEquals", "aws:RequestedRegion") != [region]:
                    bad("region", f"{name}/{stmt['Sid']} allows every resource with no region condition")
            elif arn.split(":")[2] not in ("iam", "s3") and arn.split(":")[3] != region:
                bad("region", f"{name}/{stmt['Sid']} names {arn}, which is not held to {region}")


def check_apply(docs, boundary_arn, foreign_roles):
    keeps = set()
    for name, doc in docs.items():
        for stmt, actions, resources in statements(doc):
            if stmt["Effect"] == "Deny":
                if resources == ["*"] and "Condition" not in stmt:
                    keeps |= set(actions)
                continue
            for action in sorted(RAISES_A_ROLE & set(actions)):
                if condition(stmt, "StringEquals", "iam:PermissionsBoundary") != [boundary_arn]:
                    bad("boundary", f"{name}/{stmt['Sid']} allows {action} on a role without the boundary")
            if "iam:AttachRolePolicy" in actions and not condition(stmt, "ArnLike", "iam:PolicyARN"):
                bad("boundary", f"{name}/{stmt['Sid']} attaches any policy")
            writes = [a for a in actions if a.startswith("iam:") and not re.match(r"iam:(Get|List)", a)]
            for arn in resources if writes else []:
                for role in foreign_roles:
                    if fnmatch.fnmatchcase(f"role/{role}", arn.split(":", 5)[-1]):
                        bad("foreign-role", f"{name}/{stmt['Sid']} may change {role}, which this role did not make")
    if "iam:DeleteRolePermissionsBoundary" not in keeps:
        bad("boundary", "removing a role's boundary is not denied")


def check_project_only(docs):
    """A key's change and a launch template's use must ask for the project tag, or they reach what another project owns."""
    for name, doc in docs.items():
        for stmt, actions, resources in statements(doc):
            if stmt["Effect"] != "Allow":
                continue
            tagged = [k for k in stmt.get("Condition", {}).get("StringEquals", {}) if k in ("aws:ResourceTag/project", "aws:RequestTag/project")]
            keys = [a for a in actions if a.startswith("kms:") and not re.match(r"kms:(Describe|Get|List)", a)]
            if keys and not tagged and any(r == "*" or ":key/*" in r for r in resources):
                bad("project", f"{name}/{stmt['Sid']} allows {keys} on keys of any project")
            if "ec2:RunInstances" in actions and not tagged and any(r == "*" or ":launch-template/" in r or r.endswith("*/*") for r in resources):
                bad("project", f"{name}/{stmt['Sid']} launches from templates of any project")
            ours = any(k.startswith("aws:ResourceTag/kubernetes.io/cluster/") for k in stmt.get("Condition", {}).get("StringEquals", {}))
            if "ec2:RunInstances" in actions and not tagged and not ours and any(":subnet/" in r or ":security-group/" in r for r in resources):
                bad("project", f"{name}/{stmt['Sid']} launches into any subnet or security group")
            published = stmt.get("Condition", {}).get("StringEquals", {}).get("ec2:Owner")
            if "ec2:RunInstances" in actions and published not in ("amazon", ["amazon"]) and any(":image/" in r for r in resources):
                bad("project", f"{name}/{stmt['Sid']} launches an image of any publisher")


def holds(op, have, want):
    """One condition of a statement; a key the request does not carry fails every operator but the negated ones."""
    if op == "StringNotEquals":
        return have is None or have not in want
    if have is None:
        return False
    if op == "StringEquals" or op == "Bool":
        return have in want
    if op == "ArnLike":
        return any(fnmatch.fnmatchcase(have, w) for w in want)
    sys.exit(f"this check does not read the condition operator {op}")


def allowed(docs, action, arn, context):
    """What IAM would answer for one call on one resource, for the operators these documents use."""
    verdict = False
    for doc in docs:
        for stmt in doc["Statement"]:
            if not any(fnmatch.fnmatchcase(action, a) for a in listed(stmt.get("Action", []))):
                continue
            if "NotResource" in stmt:
                if any(fnmatch.fnmatchcase(arn, r) for r in listed(stmt["NotResource"])):
                    continue
            elif not any(fnmatch.fnmatchcase(arn, r) for r in listed(stmt["Resource"])):
                continue
            if all(holds(op, context.get(k), listed(v)) for op, keys in stmt.get("Condition", {}).items() for k, v in keys.items()):
                if stmt["Effect"] == "Deny":
                    return False
                verdict = True
    return verdict


def check_calls_answered(rule, docs, cases, region):
    for want, action, arn, context in cases:
        if allowed(docs, action, arn, {"aws:RequestedRegion": region, **context}) != want:
            bad(rule, f"{action} on {arn} with {context} is {'refused' if want else 'allowed'}")


def apply_cases(r):
    ec2, account = f"arn:aws:ec2:{r['region']}:{r['account']}", r["account"]
    kms, efs = f"arn:aws:kms:{r['region']}:{account}:key", f"arn:aws:elasticfilesystem:{r['region']}:{account}:file-system/fs-1"
    ours, request = {"aws:ResourceTag/project": r["project"]}, {"aws:RequestTag/project": r["project"]}
    role = f"arn:aws:iam::{account}:role/gpu-platform-cluster-1"
    bounded = {"iam:PermissionsBoundary": f"arn:aws:iam::{account}:policy/{BOUNDARY}"}
    cases = [
        (True, "iam:PutRolePolicy", role, bounded),
        (False, "iam:PutRolePolicy", role, {}),
        (False, "iam:PutRolePolicy", f"arn:aws:iam::{account}:role/gpu-platform-ci-apply", bounded),
        (True, "iam:GetRolePolicy", role, {}),
        (True, "iam:DeleteRolePolicy", role, {}),
        (False, "iam:RemoveRoleFromInstanceProfile", f"arn:aws:iam::{account}:instance-profile/eks-1", {}),
        (True, "elasticfilesystem:TagResource", efs, {**request, "elasticfilesystem:CreateAction": "CreateFileSystem"}),
        (False, "elasticfilesystem:TagResource", efs, request),
        (True, "elasticfilesystem:TagResource", efs, ours),
        (True, "kms:DescribeKey", f"{kms}/new", {}),
        (True, "kms:ScheduleKeyDeletion", f"{kms}/session", ours),
        (False, "kms:ScheduleKeyDeletion", f"{kms}/other", {}),
        # EKS's own request may carry neither service key, so the grant must not wait for one.
        (True, "kms:CreateGrant", r["cluster_key"], {}),
        (True, "kms:CreateGrant", r["cluster_key"], {"aws:ViaAWSService": "false", "kms:GrantIsForAWSResource": "false"}),
        (False, "kms:CreateGrant", r["state_key"], {**ours, "aws:ViaAWSService": "true"}),
        (False, "kms:CreateGrant", f"{kms}/session", {**ours, "aws:ViaAWSService": "true"}),
        (False, "kms:ScheduleKeyDeletion", r["cluster_key"], ours),
        (True, "ec2:DetachNetworkInterface", f"{ec2}:instance/i-1", ours),
        (True, "ec2:DeleteNetworkInterface", f"{ec2}:network-interface/eni-1", {"aws:ResourceTag/cluster.k8s.amazonaws.com/name": "gpu-platform"}),
        (True, "ec2:AuthorizeSecurityGroupIngress", f"{ec2}:security-group/sg-1", ours),
        (True, "ec2:AuthorizeSecurityGroupIngress", f"{ec2}:security-group-rule/sgr-1", {}),
        (False, "ec2:AuthorizeSecurityGroupIngress", f"{ec2}:security-group/sg-1", {}),
        (False, "ec2:CreateRoute", f"{ec2}:route-table/rtb-1", {}),
    ]
    for action in ("kms:TagResource", "kms:PutKeyPolicy", "kms:CreateKey"):
        cases += [(False, action, f"{kms}/any", {**ours, **request}), (False, action, f"{kms}/any", request)]
    for kind in ("security-group", "route-table", "network-acl", "vpc", "network-interface"):
        cases += [
            (True, "ec2:CreateTags", f"{ec2}:{kind}/x", ours),
            (False, "ec2:CreateTags", f"{ec2}:{kind}/x", request),
        ]
    cases.append((True, "ec2:CreateTags", f"{ec2}:vpc/x", {**request, "ec2:CreateAction": "CreateVpc"}))
    return cases


def boundary_cases(r):
    """What the nodes, the CNI, the CSI drivers and the cloud controller call, and the same calls outside this cluster."""
    ec2, account, region = f"arn:aws:ec2:{r['region']}:{r['account']}", r["account"], r["region"]
    ours = {"aws:ResourceTag/project": r["project"]}
    cni = {"aws:ResourceTag/cluster.k8s.amazonaws.com/name": "gpu-platform"}
    owned = {"aws:ResourceTag/kubernetes.io/cluster/gpu-platform": "owned"}
    ebs, efs = {"aws:ResourceTag/ebs.csi.aws.com/cluster": "true"}, {"aws:ResourceTag/efs.csi.aws.com/cluster": "true"}
    elb = f"arn:aws:elasticloadbalancing:{region}:{account}"
    fs = f"arn:aws:elasticfilesystem:{region}:{account}"
    abroad = {"aws:RequestedRegion": "us-east-1"}
    needs_tag = [
        ("ec2:AttachNetworkInterface", f"{ec2}:instance/i", ours),
        ("ec2:AttachNetworkInterface", f"{ec2}:network-interface/e", cni),
        ("ec2:DeleteNetworkInterface", f"{ec2}:network-interface/e", cni),
        ("ec2:ModifyNetworkInterfaceAttribute", f"{ec2}:network-interface/e", cni),
        ("ec2:AssignPrivateIpAddresses", f"{ec2}:network-interface/e", ours),
        ("ec2:CreateNetworkInterface", f"{ec2}:subnet/s", ours),
        ("ec2:CreateNetworkInterface", f"{ec2}:security-group/g", ours),
        ("ec2:CreateSecurityGroup", f"{ec2}:vpc/v", ours),
        ("ec2:AuthorizeSecurityGroupIngress", f"{ec2}:security-group/g", owned),
        ("ec2:DeleteSecurityGroup", f"{ec2}:security-group/g", owned),
        ("ec2:CreateRoute", f"{ec2}:route-table/t", ours),
        ("ec2:ModifyInstanceAttribute", f"{ec2}:instance/i", ours),
        ("ec2:AttachVolume", f"{ec2}:instance/i", ours),
        ("ec2:AttachVolume", f"{ec2}:volume/v", ebs),
        ("ec2:DeleteVolume", f"{ec2}:volume/v", ebs),
        ("ec2:CreateVolume", f"{ec2}:volume/v", {"aws:RequestTag/ebs.csi.aws.com/cluster": "true"}),
        ("ec2:CreateTags", f"{ec2}:security-group/g", owned),
        ("ec2:CreateTags", f"{ec2}:volume/v", {"ec2:CreateAction": "CreateVolume"}),
        ("ec2:DeleteTags", f"{ec2}:volume/v", ebs),
        ("autoscaling:UpdateAutoScalingGroup", f"arn:aws:autoscaling:{region}:{account}:autoScalingGroup:x:autoScalingGroupName/eks-cpu", owned),
        ("elasticfilesystem:CreateAccessPoint", f"{fs}:file-system/fs", ours),
        ("elasticfilesystem:DeleteAccessPoint", f"{fs}:access-point/ap", efs),
        ("elasticfilesystem:TagResource", f"{fs}:access-point/ap", {"elasticfilesystem:CreateAction": "CreateAccessPoint"}),
        ("elasticloadbalancing:CreateLoadBalancer", f"{elb}:loadbalancer/net/a/1", {"aws:RequestTag/kubernetes.io/cluster/gpu-platform": "owned"}),
        ("elasticloadbalancing:AddTags", f"{elb}:loadbalancer/net/a/1", {"elasticloadbalancing:CreateAction": "CreateLoadBalancer"}),
    ] + [
        (f"elasticloadbalancing:{a}", f"{elb}:{on}/net/a/1", owned)
        for a, on in (
            ("CreateListener", "loadbalancer"), ("CreateLoadBalancerListeners", "loadbalancer"), ("CreateLoadBalancerPolicy", "loadbalancer"),
            ("DeleteLoadBalancer", "loadbalancer"), ("ModifyLoadBalancerAttributes", "loadbalancer"), ("ModifyListener", "listener"),
            ("DeleteTargetGroup", "targetgroup"), ("RegisterTargets", "targetgroup"), ("DeregisterTargets", "targetgroup"),
            ("ConfigureHealthCheck", "loadbalancer"), ("SetLoadBalancerPoliciesOfListener", "loadbalancer"),
            ("RegisterInstancesWithLoadBalancer", "loadbalancer"), ("AttachLoadBalancerToSubnets", "loadbalancer"),
        )
    ]
    cases = []
    for action, arn, tag in needs_tag:
        cases += [(True, action, arn, tag), (False, action, arn, {}), (False, action, arn, {k: "another" for k in tag})]
        # The same call in another region, where the resource's ARN names that region too.
        cases.append((False, action, arn.replace(f":{region}:", ":us-east-1:"), {**tag, **abroad}))
    cases += [
        (True, "ec2:CreateNetworkInterface", f"{ec2}:network-interface/new", {}),
        (True, "ec2:CreateSecurityGroup", f"{ec2}:security-group/new", {}),
        (True, "ec2:AuthorizeSecurityGroupIngress", f"{ec2}:security-group-rule/new", {}),
        (True, "ec2:DescribeInstances", "*", {}),
        (False, "ec2:DescribeInstances", "*", abroad),
        (True, "ecr:BatchGetImage", f"arn:aws:ecr:{region}:111122223333:repository/eks/pause", {}),
        (False, "ecr:BatchGetImage", f"arn:aws:ecr:us-east-1:{account}:repository/x", abroad),
        (True, "ssm:UpdateInstanceInformation", f"{ec2}:instance/i", ours),
        (False, "ssm:UpdateInstanceInformation", f"{ec2}:instance/i", {}),
        (False, "ssm:PutInventory", "*", {}),
        (False, "ssm:GetParameter", f"arn:aws:ssm:{region}:{account}:parameter/any", {}),
        (True, "eks:DescribeCluster", f"arn:aws:eks:{region}:{account}:cluster/gpu-platform", {}),
        (False, "eks-auth:AssumeRoleForPodIdentity", f"arn:aws:eks:{region}:{account}:cluster/other", {}),
        (True, "kms:Decrypt", r["cluster_key"], {}),
        (False, "kms:Decrypt", r["state_key"], ours),
        (False, "kms:Decrypt", f"arn:aws:kms:{region}:{account}:key/other", ours),
        (False, "ec2:CreateVolume", f"arn:aws:ec2:{region}::snapshot/s", {"aws:RequestTag/ebs.csi.aws.com/cluster": "true"}),
        (False, "ec2:TerminateInstances", f"{ec2}:instance/i", ours),
        (False, "sts:AssumeRole", f"arn:aws:iam::{account}:role/x", {}),
    ]
    return cases


def check_boundary_scope(doc, region):
    """Every write the boundary allows on "*" is in some tag-conditioned Deny; the cases above cannot name an action added later."""
    unowned = {a for s in doc["Statement"] if s["Effect"] == "Deny" and "StringNotEquals" in s["Condition"] for a in listed(s["Action"])}
    for stmt in doc["Statement"]:
        if stmt["Effect"] != "Allow" or listed(stmt.get("Resource", "*")) != ["*"]:
            continue
        if condition(stmt, "StringEquals", "aws:RequestedRegion") != [region]:
            bad("boundary-scope", f"{stmt['Sid']} allows every resource in every region")
        if any(re.match(r"aws:(Resource|Request)Tag/", k) for k in stmt.get("Condition", {}).get("StringEquals", {})):
            continue
        for action in listed(stmt["Action"]):
            service, verb = action.split(":")
            # The message channels of the Session Manager agent take no tag.
            if service in ("ssmmessages", "ec2messages") or re.match(r"Describe|Get|List|Batch(Get|Check)", verb):
                continue
            if not any(fnmatch.fnmatchcase(action, d) for d in unowned):
                bad("boundary-scope", f"{action} is held to no tag")


def check_kept_keys(docs, keys):
    for key in keys:
        denied = set()
        for doc in docs.values():
            for stmt, actions, resources in statements(doc):
                if stmt["Effect"] == "Deny" and key in resources:
                    denied |= set(actions)
        for action in ("kms:ScheduleKeyDeletion", "kms:PutKeyPolicy", "kms:TagResource"):
            if action not in denied:
                bad("kept-key", f"{action} on {key} is not denied")


def check_provider_calls(tree, modules, docs):
    """Every call the provider makes for what the cluster root and its modules plan is allowed somewhere."""
    lock = (tree / "infra/aws/cluster/.terraform.lock.hcl").read_text()
    version = re.search(r'provider "registry\.terraform\.io/hashicorp/aws" \{\s+version\s+= "([^"]+)"', lock)
    if not version or version[1] != calls.PROVIDER:
        bad("provider-calls", f"the AWS provider is {version and version[1]}, and the calls were read from {calls.PROVIDER}")
    dirs = [tree / "infra/aws/cluster"]
    for m in json.loads((modules / "modules.json").read_text())["Modules"]:
        if m["Dir"] != "." and not m["Dir"].endswith(calls.UNUSED_MODULES):
            dirs.append(modules / m["Dir"].removeprefix(".terraform/modules/"))
    text = "\n".join(p.read_text() for d in dirs for p in sorted(d.glob("*.tf")))

    # The table gives the VPC's defaults no write and the key no create, which is true only while these arguments say so.
    for line in [f'manage_default_{d} = var.permissions_boundary_name == ""' for d in ("route_table", "network_acl", "security_group")] + [
        'create_kms_key = var.cluster_key_alias == ""'
    ]:
        if line not in re.sub(r" += ", " = ", text):
            bad("provider-calls", f"the cluster root no longer says {line}, and the apply role lacks the calls it saves")

    reads, writes, inline = {}, {}, []
    for kind, name, label in re.findall(r'^(resource|data) "(aws_\w+)" "(\w+)"', text, re.M):
        known = calls.RESOURCES if kind == "resource" else calls.DATA
        full = name if kind == "resource" else f"data.{name}"
        if full in calls.NOT_PLANNED:
            continue
        if name not in known:
            bad("provider-calls", f"{full} is not in hack/test/ci_provider_calls.py; read its calls from the provider's source")
            continue
        r, w = known[name] if kind == "resource" else (known[name], "")
        reads.update(dict.fromkeys(r.split(), full))
        writes.update(dict.fromkeys(w.split(), full))
    for head, body in blocks(text, r'resource "aws_iam_role" "\w+"'):
        if re.search(r'^\s*(dynamic "inline_policy"|inline_policy) \{', body, re.M):
            inline.append(head)
    if not inline:
        bad("provider-calls", "no role with an inline policy was found, and the EKS module writes one, so this check reads nothing")
    for head in inline:
        reads.update(dict.fromkeys(calls.INLINE_POLICY[0].split(), head))
        writes.update(dict.fromkeys(calls.INLINE_POLICY[1].split(), head))

    for which, needed in (("plan", reads), ("apply", {**writes, **reads})):
        allow = {a for doc in docs[which].values() for s, acts, _ in statements(doc) if s["Effect"] == "Allow" for a in acts}
        for action, why in sorted(needed.items()):
            if action not in allow:
                bad("provider-calls", f"the {which} role lacks {action}, which the provider calls for {why}")

    # AWS managed policies: the root writes their ARNs out, and the modules build them from a prefix.
    names = re.findall(r'"arn:aws:iam::aws:policy/([^"]+)"', text) + re.findall(r'"\$\{local\.iam_role_policy_prefix\}/(\w+)"', text)
    return {n for n in names if n != "AmazonEKSLocalOutpostClusterPolicy"}


def check_plan(docs):
    for name, doc in docs.items():
        for stmt, actions, resources in statements(doc):
            for action in actions:
                if re.match(r"[a-z0-9-]+:(Describe|Get|List)", action) or action in ("kms:Decrypt", "kms:GenerateDataKey"):
                    continue
                if action in ("s3:PutObject", "s3:DeleteObject") and all(r.endswith(".tflock") for r in resources):
                    continue
                bad("plan-writes", f"{name}/{stmt['Sid']} lets the plan role call {action}")


def check_boundary(doc):
    for stmt, actions, _ in statements(doc):
        for action in actions:
            service, _, verb = action.partition(":")
            if stmt["Effect"] == "Allow" and verb in ("", "*"):
                bad("wildcard", f"the boundary allows {action}")
            if service in ("iam", "sts", "organizations", "s3") and action != "iam:CreateServiceLinkedRole":
                bad("boundary", f"the boundary allows {action}, which could raise a role's rights or read the state")


def blocks(text, head):
    """The bodies of the HCL blocks whose first line matches head; terraform fmt puts a block's end at its own indent."""
    for m in re.finditer(rf"^( *)({head}) \{{\n(.*?)^\1\}}$", text, re.M | re.S):
        yield m.group(2), m.group(3)


def check_files(tree, rendered):
    boot = {p.name: p.read_text() for p in sorted((tree / "infra/aws/bootstrap").glob("*.tf"))}
    cluster = {p.name: p.read_text() for p in sorted((tree / "infra/aws/cluster").glob("*.tf"))}

    # What is attached to the two CI roles is the rendered policies and nothing beside them.
    attached = set()
    for name, text in boot.items():
        for head, body in blocks(text, r'resource "aws_iam_role_polic[a-z_]+" "\w+"'):
            role = re.search(r"^\s*role\s+= aws_iam_role\.(ci_plan|ci_apply)\b", body, re.M)
            if role:
                attached.add(role[1])
                want = f"for_each = aws_iam_policy.{role[1]}\n"
                if want not in body or "policy_arn = each.value.arn" not in body:
                    bad("attachment", f"{name}: {head} gives {role[1]} something other than its rendered policies")
        if re.search(r"managed_policy_arns|aws_iam_policy_attachment|aws_iam_role_policies_exclusive", text):
            bad("attachment", f"{name}: attaches policies in a way this check does not read")
        for which in ("plan", "apply"):
            for _, body in blocks(text, rf'resource "aws_iam_policy" "ci_{which}"'):
                if f"for_each = module.ci_policies.{which}\n" not in body or "= each.value\n" not in body:
                    bad("attachment", f"{name}: aws_iam_policy.ci_{which} is not the rendered {which} policies")
    if attached != {"ci_plan", "ci_apply"}:
        bad("attachment", f"only {sorted(attached)} of the two CI roles has a policy attached here")
    oidc = boot["oidc.tf"]
    made = [b for _, b in blocks(oidc, 'resource "aws_iam_policy" "ci_boundary"')]
    if len(made) != 1 or f'"{BOUNDARY}"' not in made[0] or "module.ci_policies.boundary" not in made[0]:
        bad("boundary", "oidc.tf does not make the boundary from the rendered document")

    # The other roles of the root write their policies in HCL.
    for name, text in boot.items():
        for _, body in blocks(text, "statement"):
            if '"Deny"' in body or "EnableRootAdministration" in body:
                continue
            block = re.search(r"\bactions\s*=\s*\[(.*?)\]", body, re.S)
            actions = re.findall(r'"([^"]+)"', re.sub(r"^\s*#.*$", "", block[1], flags=re.M)) if block else []
            for action in actions:
                if "*" in action:
                    bad("wildcard", f"{name} allows {action}")
            if "ec2:DeleteNetworkInterface" in actions and not re.search(
                r'"aws:ResourceTag/project"|"aws:ViaAWSService"\s+values\s*=\s*\["true"\]', body
            ):
                bad("interface", f"{name} deletes network interfaces with neither a tag nor a service condition")
            for arn in re.findall(r'"(arn:aws:(?!iam|s3)[^"]+)"', body):
                if arn.split(":")[3] in ("*", ""):
                    bad("region", f"{name} names {arn}, which is not held to a region")

    # Every role the cluster root makes takes the boundary, and both workflows name it.
    for name, text in cluster.items():
        for head, body in blocks(text, r'resource "aws_iam_role" "\w+"'):
            if not re.search(r"^\s*permissions_boundary\s+= local\.permissions_boundary$", body, re.M):
                bad("boundary", f"{name}: {head} takes no boundary")
    if len(re.findall(r"^\s*iam_role_permissions_boundary\s*= local\.permissions_boundary$", cluster["eks.tf"], re.M)) != 2:
        bad("boundary", "eks.tf does not give the boundary to both the cluster's role and the node groups' roles")
    for flow in ("infra.yml", "destroy.yml"):
        text = (tree / ".github/workflows" / flow).read_text()
        if f"\n  TF_VAR_permissions_boundary_name: {BOUNDARY}\n" not in text:
            bad("boundary", f"{flow} does not pass the boundary's name")

    # The order of bootstrap and the workflows: both jobs that use the new rights ask for them first, and a teardown never does.
    infra = (tree / ".github/workflows/infra.yml").read_text()
    for job in ("plan", "apply"):
        gate, start = infra.find(f"run: hack/ci-check-rights.sh {job}\n"), infra.find(f"- name: Terraform {job}\n")
        if not 0 < infra.find(f"\n  {job}:\n") < gate < start:
            bad("rights-first", f"infra.yml's {job} job starts Terraform without hack/ci-check-rights.sh {job} before it")
    if "\n  TF_VAR_cluster_key_alias: alias/gpu-platform-cluster\n" not in infra:
        bad("rights-first", "infra.yml does not name bootstrap's key, and the apply role may not make one")
    destroy = re.sub(r"^\s*#.*$", "", (tree / ".github/workflows/destroy.yml").read_text(), flags=re.M)
    if "ci-check-rights" in destroy or "TF_VAR_cluster_key_alias" in destroy:
        bad("rights-first", "destroy.yml looks something up that a teardown does not need, and would stop on it")
    script = (tree / "hack/ci-check-rights.sh").read_text()
    default = re.search(r'variable "cluster_name" \{.*?^  default\s+= "([^"]+)"', cluster["variables.tf"], re.M | re.S)
    if not default or f"${{TF_VAR_cluster_name:-{default[1]}}}" not in script:
        bad("rights-first", "hack/ci-check-rights.sh asks about another cluster than the one the root names by default")
    for which in ("plan", "apply"):
        names = re.search(rf'^  {which}\) want="([^"]*)"', script, re.M)
        if not names or names[1].split() != sorted(rendered[which]):
            bad("rights-first", f"hack/ci-check-rights.sh does not look for every {which} policy: {sorted(rendered[which])}")


def main():
    tree = pathlib.Path(sys.argv[1])
    rendered = json.loads(pathlib.Path(sys.argv[2]).read_text())
    modules = pathlib.Path(sys.argv[3])
    region, account = rendered["region"], rendered["account"]
    boundary_arn = f"arn:aws:iam::{account}:policy/{BOUNDARY}"
    docs = {k: {n: json.loads(d) for n, d in rendered[k].items()} for k in ("apply", "plan")}
    boundary = json.loads(rendered["boundary"])

    for which in ("apply", "plan"):
        if not docs[which]:
            bad("attachment", f"no {which} policy was rendered")
        for name, text in rendered[which].items():
            check_role_policy(f"{which}-{name}", docs[which][name], region)
            if len(text) > MAX_POLICY:
                bad("size", f"{which}-{name} is {len(text)} characters, over {MAX_POLICY}")
    if len(rendered["boundary"]) > MAX_POLICY:
        bad("size", f"the boundary is {len(rendered['boundary'])} characters, over {MAX_POLICY}")

    boot = "".join(p.read_text() for p in (tree / "infra/aws/bootstrap").glob("*.tf"))
    foreign = [
        n
        for _, body in blocks(boot, r'resource "aws_iam_role" "\w+"')
        for n in re.findall(r'^\s*name\s+= "([^"]+)"', body, re.M)
    ]
    if len(foreign) < 6:
        bad("foreign-role", f"found only {foreign} among the bootstrap root's roles, so the comparison means nothing")
    check_apply(docs["apply"], boundary_arn, foreign)
    check_project_only(docs["apply"])
    check_kept_keys(docs["apply"], (rendered["state_key"], rendered["cluster_key"]))
    check_calls_answered("scope", list(docs["apply"].values()), apply_cases(rendered), region)
    check_plan(docs["plan"])
    check_boundary(boundary)
    check_boundary_scope(boundary, region)
    check_calls_answered("boundary-scope", [boundary], boundary_cases(rendered), region)
    check_files(tree, rendered)
    attached = check_provider_calls(tree, modules, docs)

    # A policy the cluster root attaches and the condition does not name stops an apply in the middle.
    attachable = [
        p for doc in docs["apply"].values() for s, a, _ in statements(doc)
        if "iam:AttachRolePolicy" in a and s["Effect"] == "Allow" for p in condition(s, "ArnLike", "iam:PolicyARN")
    ]
    if len(attached) < 8:
        bad("attach-list", f"found only {sorted(attached)}, so the comparison means nothing")
    for name in sorted(attached):
        if f"arn:aws:iam::aws:policy/{name}" not in attachable:
            bad("attach-list", f"the cluster root or a module attaches {name}, which the apply role may not attach")

    print("\n".join(found))
    return 1 if found else 0


if __name__ == "__main__":
    sys.exit(main())
