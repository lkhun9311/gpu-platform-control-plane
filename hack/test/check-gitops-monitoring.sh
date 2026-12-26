#!/usr/bin/env bash
# Checks, by rendering and without a cluster, that what Argo CD deploys can be scraped: the operator's metrics endpoint,
# the Service in front of it, the monitors that select them, and the namespace all of them land in.
#
#   KUSTOMIZE=bin/kustomize bash hack/test/check-gitops-monitoring.sh
#
# Each of these rendered without complaint while being wrong.
# The operator Argo CD deploys had no --metrics-bind-address and no metrics Service, while `make deploy` had both.
# config/prometheus rendered every object into the scaffold's placeholder namespace `system`.
# hack/check-webhook-overlay.sh, which guards the manager's flags, could not start and was in no gate.
set -uo pipefail
cd "$(dirname "$0")/../.." || exit 1
KUSTOMIZE="${KUSTOMIZE:-$PWD/bin/kustomize}"
[[ "$KUSTOMIZE" == /* ]] || KUSTOMIZE="$PWD/$KUSTOMIZE"
export KUSTOMIZE
[[ -x "$KUSTOMIZE" ]] || { echo "FAIL: no kustomize at $KUSTOMIZE; run make kustomize"; exit 1; }
python3 -c 'import yaml' 2>/dev/null || { echo "FAIL: PyYAML is needed to read the rendered manifests"; exit 1; }
fails=0
ok() { echo "ok: $*"; }
bad() { echo "FAIL: $*"; fails=$((fails + 1)); }
work=$(mktemp -d) && [[ -n "$work" ]] || { echo "FAIL: no scratch directory"; exit 1; }
trap 'rm -rf "$work"' EXIT

# The webhook cross-references, in the overlay the kind harnesses apply and in the one Argo CD deploys.
for overlay in config/webhook-enabled config/operator-webhook; do
  if out=$(bash hack/check-webhook-overlay.sh "$overlay" 2>&1); then ok "$out"; else bad "hack/check-webhook-overlay.sh $overlay: ${out:0:600}"; fi
done

# Every path an Argo CD Application names must render, and none may leave an object in the placeholder namespace.
paths=$(grep -hE '^\s+path:\s' config/argocd/*.yaml | awk '{print $2}' | sort -u)
[[ -n "$paths" ]] || bad "found no Application path under config/argocd, so nothing was rendered"
for p in $paths; do
  if ! "$KUSTOMIZE" build "$p" >"$work/$(tr / _ <<<"$p").yaml" 2>"$work/err"; then
    bad "$p does not render: $(head -c 300 "$work/err")"
    continue
  fi
  n=$(grep -cE '^  namespace: system$' "$work/$(tr / _ <<<"$p").yaml")
  if [[ "$n" == 0 ]]; then ok "$p renders nothing into the placeholder namespace"; else bad "$p renders $n object(s) into namespace 'system', which nothing creates"; fi
done

# The operator Application's own path, read from the Application, and the monitoring path beside it.
operator_path=$(awk '$1 == "path:" {print $2}' config/argocd/operator.yaml)
monitoring_path=$(awk '$1 == "path:" {print $2}' config/argocd/observability.yaml)
if why=$(python3 - "$work/$(tr / _ <<<"$operator_path").yaml" "$work/$(tr / _ <<<"$monitoring_path").yaml" 2>&1 <<'PY'
import sys, yaml
operator = [d for d in yaml.safe_load_all(open(sys.argv[1])) if d]
monitoring = [d for d in yaml.safe_load_all(open(sys.argv[2])) if d]
faults = []
manager = [d for d in operator if d["kind"] == "Deployment" and d["metadata"]["name"].endswith("controller-manager")]
if len(manager) != 1:
    sys.exit(f"the operator path renders {len(manager)} manager Deployments")
manager = manager[0]
container = manager["spec"]["template"]["spec"]["containers"][0]
bind = [a for a in container.get("args", []) if a.startswith("--metrics-bind-address=")]
if not bind or bind[0].endswith("=0"):
    faults.append(f"the manager's args {container.get('args')} do not turn the metrics endpoint on")
port = bind[0].rsplit(":", 1)[-1] if bind else ""
pod_labels = manager["spec"]["template"]["metadata"]["labels"]
monitors = [d for d in monitoring if d["kind"] == "ServiceMonitor" and d["metadata"]["name"] == "controller-manager-metrics-monitor"]
if len(monitors) != 1:
    sys.exit(f"the monitoring path renders {len(monitors)} ServiceMonitors for the manager")
monitor = monitors[0]
want = monitor["spec"]["selector"]["matchLabels"]
ns = monitor["metadata"].get("namespace")
if "namespaceSelector" in monitor["spec"]:
    sys.exit("the manager's ServiceMonitor now carries a namespaceSelector, which this check does not read")
services = [d for d in operator if d["kind"] == "Service"
            and all((d["metadata"].get("labels") or {}).get(k) == v for k, v in want.items())]
if not services:
    faults.append(f"no Service of the operator path carries the labels {want} the ServiceMonitor selects")
for svc in services:
    if svc["metadata"].get("namespace") != ns:
        faults.append(f"the Service {svc['metadata']['name']} is in {svc['metadata'].get('namespace')} and the ServiceMonitor in {ns}")
    names = {str(p.get("name")): str(p.get("targetPort")) for p in svc["spec"]["ports"]}
    for ep in monitor["spec"]["endpoints"]:
        if ep["port"] not in names:
            faults.append(f"the ServiceMonitor scrapes port '{ep['port']}' and the Service names {sorted(names)}")
        elif port and names[ep["port"]] != port:
            faults.append(f"the Service sends '{ep['port']}' to {names[ep['port']]} and the manager binds {port}")
    if not all(pod_labels.get(k) == v for k, v in svc["spec"]["selector"].items()):
        faults.append(f"the Service selects {svc['spec']['selector']} and the manager's Pods carry {pod_labels}")
if faults:
    sys.exit("; ".join(faults))
print(f"the manager binds :{port}, {services[0]['metadata']['name']} fronts it and the ServiceMonitor in {ns} selects it")
PY
); then ok "$operator_path: $why"; else bad "$operator_path: $why"; fi

# The two installs of the operator must not differ in the manager or in its metrics Service.
"$KUSTOMIZE" build config/default >"$work/default.yaml" 2>"$work/err" || bad "config/default does not render: $(head -c 300 "$work/err")"
if why=$(python3 - "$work/$(tr / _ <<<"$operator_path").yaml" "$work/default.yaml" 2>&1 <<'PY'
import sys, yaml
def pick(path):
    out = {}
    for d in yaml.safe_load_all(open(path)):
        if d and (d["kind"] == "Deployment" or (d["kind"] == "Service" and d["metadata"]["name"].endswith("metrics-service"))):
            out[d["kind"] + "/" + d["metadata"]["name"]] = d
    return out
gitops, make_deploy = pick(sys.argv[1]), pick(sys.argv[2])
if not make_deploy:
    sys.exit("config/default renders no manager, so nothing was compared")
differ = sorted(k for k in set(gitops) | set(make_deploy) if gitops.get(k) != make_deploy.get(k))
if differ:
    sys.exit("differs from config/default in " + ", ".join(differ))
print("the manager and its metrics Service are the ones config/default renders (" + ", ".join(sorted(gitops)) + ")")
PY
); then ok "$operator_path: $why"; else bad "$operator_path: $why"; fi

[[ $fails == 0 ]] || { echo "$fails check(s) failed"; exit 1; }
echo "all checks passed"
