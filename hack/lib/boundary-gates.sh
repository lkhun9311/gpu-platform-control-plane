# shellcheck shell=bash
# The launch gates hack/tenant-boundary/2026-12-09-eks/README.md registers for TENANT_BOUNDARY=yes, sourced by
# hack/eks-gitops-session.sh and run before anything is billed.
#
# Each gate reads AWS, keeps the raw answer in the session's directory and fails closed: an answer that cannot be read or
# parsed stops the session the same way as one that fails the bar.

# The most an On-Demand t3.large hour may cost in Seoul before the session refuses, as registered.
BOUNDARY_MAX_T3_LARGE="${BOUNDARY_MAX_T3_LARGE:-0.15}"
# The add-on build infra/aws/cluster/eks.tf pins; check-train-session-refusals.sh holds the two equal.
BOUNDARY_VPC_CNI_VERSION=v1.22.4-eksbuild.3

# boundary_price_gate <dir>: refuses unless exactly one On-Demand Linux t3.large price in Seoul is read and it is at most
# BOUNDARY_MAX_T3_LARGE.
boundary_price_gate() {
  local dir="$1" out
  # The Pricing API answers only in a few Regions, so it is asked in us-east-1 for the Seoul price.
  if ! aws pricing get-products --region us-east-1 --service-code AmazonEC2 --output json --filters \
    Type=TERM_MATCH,Field=instanceType,Value=t3.large "Type=TERM_MATCH,Field=location,Value=Asia Pacific (Seoul)" \
    Type=TERM_MATCH,Field=operatingSystem,Value=Linux Type=TERM_MATCH,Field=tenancy,Value=Shared \
    Type=TERM_MATCH,Field=preInstalledSw,Value=NA Type=TERM_MATCH,Field=capacitystatus,Value=Used \
    >"$dir/prices-t3-large.json" 2>"$dir/prices-t3-large.err"; then
    echo "could not read the t3.large price: $(tail -1 "$dir/prices-t3-large.err")"
    return 1
  fi
  out="$(python3 - "$dir/prices-t3-large.json" "$BOUNDARY_MAX_T3_LARGE" <<'EOF' 2>&1
import json, sys
products = [json.loads(p) for p in json.load(open(sys.argv[1]))["PriceList"]]
prices = [float(d["pricePerUnit"]["USD"]) for p in products for t in p["terms"]["OnDemand"].values()
          for d in t["priceDimensions"].values()]
if len(products) != 1 or len(prices) != 1:
    sys.exit(f"expected one product with one On-Demand price, read {len(products)} product(s) and {len(prices)} price(s)")
if prices[0] > float(sys.argv[2]):
    sys.exit(f"t3.large costs ${prices[0]}/h in Seoul, above the registered ${sys.argv[2]}/h")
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
