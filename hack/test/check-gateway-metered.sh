#!/usr/bin/env bash
# Pins the metered replicated gateway profile: what one replica needs so that its usage can be billed.
#
#   bash hack/test/check-gateway-metered.sh [overlay]
#
# It renders config/gateway-ha-metered beside config/gateway-ha and config/gateway, without a cluster, and checks that
# each replica keeps a name, an address and a ledger volume, and that the other two profiles are still Deployments that
# keep no ledger.
# With a directory argument it checks that overlay instead, which is how a broken one is shown to fail.
set -uo pipefail
ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
DIR="${1:-$ROOT/config/gateway-ha-metered}"

if [ -n "${KUSTOMIZE:-}" ]; then render=("$KUSTOMIZE" build)
elif [ -x "$ROOT/bin/kustomize" ]; then render=("$ROOT/bin/kustomize" build)
elif command -v kubectl >/dev/null; then render=(kubectl kustomize)
else echo "check-gateway-metered: no kustomize and no kubectl, so nothing was checked" >&2; exit 1
fi
tmp="$(mktemp -d)"; trap 'rm -rf "$tmp"' EXIT
i=0
for d in "$DIR" "$ROOT/config/gateway-ha" "$ROOT/config/gateway"; do
  "${render[@]}" "$d" >"$tmp/$i.yaml" 2>"$tmp/err" || { echo "check-gateway-metered: rendering $d failed: $(tail -5 "$tmp/err")" >&2; exit 1; }
  i=$((i + 1))
done

python3 - "$tmp" <<'PY'
import sys, yaml

metered, ha, base = ([d for d in yaml.safe_load_all(open(f"{sys.argv[1]}/{i}.yaml")) if d] for i in range(3))
fails, oks = [], []
def check(cond, what):
    (oks if cond else fails).append(what)

def one(docs, kind, name):
    got = [d for d in docs if d["kind"] == kind and d["metadata"]["name"] == name]
    return got[0] if len(got) == 1 else {}

def args(workload):
    return workload["spec"]["template"]["spec"]["containers"][0].get("args", [])

def flag(workload, name):
    got = [a.split("=", 1)[1] for a in args(workload) if a.startswith(f"--{name}=")]
    return got[0] if len(got) == 1 else ""

for name, docs, replicas in (("gateway", base, 1), ("gateway-ha", ha, 3)):
    d = one(docs, "Deployment", "gateway")
    check(d and d["spec"]["replicas"] == replicas, f"{name} is still a Deployment of {replicas}")
    check(d and not any(a.startswith("--usage") for a in args(d)), f"{name} still keeps no ledger")

s = one(metered, "StatefulSet", "gateway")
check(bool(s), "the metered profile runs a StatefulSet named gateway")
check(not any(d["kind"] == "Deployment" for d in metered), "no Deployment serves beside it unmetered")
if s:
    spec, pod = s["spec"], s["spec"]["template"]["spec"]
    old = one(ha, "Deployment", "gateway")
    check(spec["replicas"] == old["spec"]["replicas"], "it runs as many replicas as config/gateway-ha")
    check(args(s)[:len(args(old))] == args(old), "it keeps every flag of config/gateway-ha")
    check(pod["terminationGracePeriodSeconds"] == old["spec"]["template"]["spec"]["terminationGracePeriodSeconds"], "it keeps the drain's grace")
    svc = one(metered, "Service", spec.get("serviceName", ""))
    check(bool(svc) and svc["spec"].get("clusterIP") == "None", "serviceName names a headless Service, so each replica has an address")
    if svc:
        labels = s["spec"]["template"]["metadata"]["labels"]
        check(svc["spec"]["selector"].items() <= labels.items(), "the headless Service selects the replicas")
        check(svc["spec"].get("publishNotReadyAddresses") is True, "a replica that is not ready can still be read")
        check([p["port"] for p in svc["spec"]["ports"]] == [8081], "it names the metrics port alone")
    traffic = one(metered, "Service", "gateway")
    check(traffic and [p["port"] for p in traffic["spec"]["ports"]] == [8080], "the tenants' Service still leaves the metrics port out")
    claims = {c["metadata"]["name"] for c in spec.get("volumeClaimTemplates", [])}
    mounts = {m["mountPath"]: m["name"] for m in pod["containers"][0].get("volumeMounts", [])}
    def on_claim(path):
        return bool(path) and any(path.startswith(at + "/") and vol in claims for at, vol in mounts.items())
    check(on_claim(flag(s, "usage-ledger-path")), "the ledger is on the replica's own claim")
    check(on_claim(flag(s, "usage-spool-dir")), "the spool is on the replica's own claim")
    check(spec.get("persistentVolumeClaimRetentionPolicy") == {"whenDeleted": "Retain", "whenScaled": "Retain"}, "a removed replica's volume is kept")
    token = flag(s, "usage-bearer-token-file")
    check(any(token.startswith(at + "/") for at in mounts), "the usage token is mounted where the flag reads it")
    check(pod["securityContext"].get("fsGroup") == 65532, "the image's user can write to a fresh volume")
for o in oks: print(f"ok:   {o}")
for f in fails: print(f"FAIL: {f}")
sys.exit(1 if fails else 0)
PY
