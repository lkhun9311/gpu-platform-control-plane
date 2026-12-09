# shellcheck shell=bash
# The launch gates hack/tenant-boundary/2026-12-09-eks/README.md registers for TENANT_BOUNDARY=yes, sourced by
# hack/eks-gitops-session.sh and run before anything is billed.
#
# Each gate reads AWS, keeps the raw answer in the session's directory and fails closed: an answer that cannot be read or
# parsed stops the session the same way as one that fails the bar.

# The one worker type and Region the gate prices; eks-gitops-session.sh refuses any other Region and pins the type.
BOUNDARY_INSTANCE_TYPE=t3.large
# shellcheck disable=SC2034 # read by eks-gitops-session.sh, which sources this file
BOUNDARY_REGION=ap-northeast-2
# The registered ceiling for an On-Demand hour of that worker.
# BOUNDARY_MAX_T3_LARGE may only tighten it: the gate refuses an override that is not a finite price in (0, 0.15].
BOUNDARY_PRICE_CEILING=0.15
BOUNDARY_MAX_T3_LARGE="${BOUNDARY_MAX_T3_LARGE:-$BOUNDARY_PRICE_CEILING}"
# The add-on build infra/aws/cluster/eks.tf pins; check-train-session-refusals.sh holds the two equal.
BOUNDARY_VPC_CNI_VERSION=v1.22.4-eksbuild.3

# boundary_price_gate <dir>: refuses unless exactly one On-Demand Linux t3.large price in Seoul is read and it is at most
# BOUNDARY_MAX_T3_LARGE, itself at most the registered ceiling.
boundary_price_gate() {
  local dir="$1" out
  # The Pricing API answers only in a few Regions, so it is asked in us-east-1 for the Seoul price.
  if ! aws pricing get-products --region us-east-1 --service-code AmazonEC2 --output json --filters \
    "Type=TERM_MATCH,Field=instanceType,Value=$BOUNDARY_INSTANCE_TYPE" "Type=TERM_MATCH,Field=location,Value=Asia Pacific (Seoul)" \
    Type=TERM_MATCH,Field=operatingSystem,Value=Linux Type=TERM_MATCH,Field=tenancy,Value=Shared \
    Type=TERM_MATCH,Field=preInstalledSw,Value=NA Type=TERM_MATCH,Field=capacitystatus,Value=Used \
    >"$dir/prices-t3-large.json" 2>"$dir/prices-t3-large.err"; then
    echo "could not read the t3.large price: $(tail -1 "$dir/prices-t3-large.err")"
    return 1
  fi
  out="$(python3 - "$dir/prices-t3-large.json" "$BOUNDARY_MAX_T3_LARGE" "$BOUNDARY_PRICE_CEILING" <<'EOF' 2>&1
import json, math, sys
try:
    bar = float(sys.argv[2])
except ValueError:
    bar = math.nan
if not (math.isfinite(bar) and 0 < bar <= float(sys.argv[3])):
    sys.exit(f"BOUNDARY_MAX_T3_LARGE={sys.argv[2]!r} is not a price in (0, {sys.argv[3]}]; it may only tighten the registered ceiling")
products = [json.loads(p) for p in json.load(open(sys.argv[1]))["PriceList"]]
prices = [float(d["pricePerUnit"]["USD"]) for p in products for t in p["terms"]["OnDemand"].values()
          for d in t["priceDimensions"].values()]
if len(products) != 1 or len(prices) != 1:
    sys.exit(f"expected one product with one On-Demand price, read {len(products)} product(s) and {len(prices)} price(s)")
if not math.isfinite(prices[0]) or prices[0] > bar:
    sys.exit(f"t3.large costs ${prices[0]}/h in Seoul, above the registered ${bar}/h")
print(f"t3.large costs ${prices[0]}/h in Seoul")
EOF
  )" || { echo "the t3.large price does not pass: $out"; return 1; }
  echo "$out"
}

# boundary_schema_gate <dir> <region>: refuses unless the pinned vpc-cni build's configuration schema accepts both keys
# the cluster root sends, enableNetworkPolicy and env.NETWORK_POLICY_ENFORCING_MODE.
boundary_schema_gate() {
  local dir="$1" region="$2" out
  if ! aws eks describe-addon-configuration --region "$region" --addon-name vpc-cni \
    --addon-version "$BOUNDARY_VPC_CNI_VERSION" --output json >"$dir/vpc-cni-schema.json" 2>"$dir/vpc-cni-schema.err"; then
    echo "could not read the vpc-cni $BOUNDARY_VPC_CNI_VERSION configuration schema: $(tail -1 "$dir/vpc-cni-schema.err")"
    return 1
  fi
  out="$(python3 - "$dir/vpc-cni-schema.json" <<'EOF' 2>&1
import json, sys
schema = json.loads(json.load(open(sys.argv[1]))["configurationSchema"])
# The real schema keeps its fields under definitions and points at them with local $ref, so each level is resolved.
def resolve(node):
    seen = set()
    while isinstance(node, dict) and "$ref" in node:
        ref = node["$ref"]
        if not ref.startswith("#/") or ref in seen:
            sys.exit(f"cannot resolve {ref}")
        seen.add(ref)
        node = schema
        for part in ref[2:].split("/"):
            node = node[part]
    return node
props = resolve(schema).get("properties", {})
env = resolve(props.get("env", {})).get("properties", {})
missing = [k for k, ok in (("enableNetworkPolicy", "enableNetworkPolicy" in props),
                           ("env.NETWORK_POLICY_ENFORCING_MODE", "NETWORK_POLICY_ENFORCING_MODE" in env)) if not ok]
if missing:
    sys.exit(f"the schema does not declare {', '.join(missing)}")
print("the vpc-cni schema declares enableNetworkPolicy and env.NETWORK_POLICY_ENFORCING_MODE")
EOF
  )" || { echo "the vpc-cni schema does not pass: $out"; return 1; }
  echo "$out"
}

# boundary_public_ips <dir>: succeeds when no file under <dir> holds an IPv4 address outside RFC 1918, RFC 6598 shared
# space, link-local, loopback and 0.0.0.0, and otherwise prints each file and line with the address masked and fails.
# Shared space is allowed because the tenant bundles' egress policy excepts 100.64.0.0/10, and no operator's public
# address can fall inside it.
# The operator's own address reaches a session as EGRESS_CIDR, and it must not be committed with the record.
# A file that cannot be read fails the scan, so an unreadable file never passes as clean.
boundary_public_ips() {
  python3 - "$1" <<'EOF'
import ipaddress, os, re, sys
allowed = [ipaddress.ip_network(n) for n in ("10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "169.254.0.0/16",
                                             "100.64.0.0/10", "127.0.0.0/8", "0.0.0.0/32")]
pattern = re.compile(r"(?<![\d.])(\d{1,3}(?:\.\d{1,3}){3})(?![\d.]*\d)")
found = []
# os.walk skips a directory it cannot list unless told otherwise, and records under it would go unscanned.
def unlisted(e):
    found.append(f"{e.filename}: unreadable directory ({e.strerror})")
for root, _, files in os.walk(sys.argv[1], onerror=unlisted):
    for name in sorted(files):
        path = os.path.join(root, name)
        try:
            text = open(path, "rb").read().decode("utf-8", "replace")
        except OSError as e:
            found.append(f"{path}: unreadable ({e.strerror})")
            continue
        for n, line in enumerate(text.splitlines(), 1):
            for m in pattern.finditer(line):
                try:
                    ip = ipaddress.ip_address(m.group(1))
                except ValueError:
                    continue
                if not any(ip in net for net in allowed):
                    found.append(f"{os.path.relpath(path, sys.argv[1])}:{n}: {m.group(1).split('.')[0]}.x.x.x")
if found:
    print("; ".join(found[:20]) + (f"; and {len(found) - 20} more" if len(found) > 20 else ""))
    sys.exit(1)
EOF
}
