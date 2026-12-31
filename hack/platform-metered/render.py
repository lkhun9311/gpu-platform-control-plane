#!/usr/bin/env python3
"""Reads what kustomize rendered for the metered platform and refuses a render that breaks one of its rules.

    render.py check RENDER [--kind]     the rules below, on config/platform-metered or its kind form
    render.py same BASE KIND            the kind form differs from the base in image names and storage classes only
    render.py roots DEFAULT METERED     the two Argo CD roots differ in exactly the gateway and the root itself
    render.py split RENDER DIR          writes DIR/wave-<n>.yaml and prints the waves in the order to apply them
    render.py rollouts FILE             prints kind, namespace and name of every workload whose rollout can be waited for

Every rule has a name, and a failure starts with it, so a test can tell which rule refused.

  secret-object   a Secret is in the render, so its value would be in Git
  secret-value    an environment variable, an argument or any text carries what looks like a credential
  secret-list     the Secrets and ConfigMaps the render refers to and does not hold are not the ones secrets.tsv lists;
                  one the manifest marks optional may be left out of the list, because a Pod starts without it
  wave            an object has no sync wave, or one that is not a whole number
  order           a namespace is not before what it holds, a store is not before what names it, or the gateway is not
                  after the control API
  image           an image is not pinned by digest, or in the kind form is not one of the locally built names
  storage         a volume claim does not name the class config/storage declares, or in the kind form names one
  unmetered       a Deployment carries the gateway's labels, so it would serve behind the same Service with no ledger
  empty           the render holds no object, so nothing was checked

A render that cannot be read is a failure and never an empty one.
"""
import os
import re
import sys

import yaml

WAVE = "argocd.argoproj.io/sync-wave"
GATEWAY_LABELS = {"app.kubernetes.io/name": "gpu-platform-control-plane", "app.kubernetes.io/component": "gateway"}
# The images hack/platform-metered-kind.sh builds, and the one tag it gives them.
KIND_TAG = "platform-metered"
KIND_IMAGES = {"gateway", "control-api", "billing"}
DIGEST = re.compile(r"@sha256:[0-9a-f]{64}$")
PLACEHOLDER = "sha256:" + "0" * 64
# The class config/storage declares; the EKS cluster has no default one, so a claim without a name waits for ever.
STORAGE_CLASS = "queuelab-gp3"
# A name that says its value is a credential.
CREDENTIAL_NAME = re.compile(r"(?i)(password|passwd|token|secret|credential|private|api_?key)")
# The variables whose name matches and whose value is a name or a switch, each with what the value is.
PLAIN_ENV = {
    "GATEWAY_API_KEY_SECRET": "the name of the Secret the gateway reads its keys from",
    "CONTROL_API_KEY_SNAPSHOT_ENABLED": "a switch: whether the control API publishes the keys",
    "CONTROL_API_KEY_SNAPSHOT_NAMESPACE": "the namespace of the Secret the control API publishes the keys to",
}
# Text that is a credential wherever it stands.
CREDENTIAL_TEXT = (
    (re.compile(r"-----BEGIN [A-Z ]*PRIVATE KEY-----"), "a private key"),
    (re.compile(r"\{(noop|bcrypt|pbkdf2|scrypt|argon2)\}"), "a stored password"),
    (re.compile(r"(?i)[a-z][a-z0-9+.-]*://[^/\s:@]+:[^/\s:@]+@"), "a URL with a password"),
)
WORKLOADS = ("Deployment", "StatefulSet", "DaemonSet", "CronJob", "Job")


def load(path):
    """Every object of a rendered file."""
    with open(path, encoding="utf-8") as f:
        docs = [d for d in yaml.safe_load_all(f) if d]
    for d in docs:
        if not isinstance(d, dict) or "kind" not in d or "name" not in (d.get("metadata") or {}):
            raise ValueError("%s holds a document that is not an object" % path)
    return docs


def ident(d):
    m = d["metadata"]
    return "%s %s/%s" % (d["kind"], m.get("namespace", "-"), m["name"])


def pod_spec(d):
    """The Pod template's spec of a workload, or None for any other object."""
    if d["kind"] not in WORKLOADS:
        return None
    spec = d.get("spec") or {}
    if d["kind"] == "CronJob":
        spec = (spec.get("jobTemplate") or {}).get("spec") or {}
    return (spec.get("template") or {}).get("spec") or {}


def containers(pod):
    return list(pod.get("initContainers") or []) + list(pod.get("containers") or [])


def strings(node):
    """Every string value below a node."""
    if isinstance(node, str):
        yield node
    elif isinstance(node, dict):
        for v in node.values():
            yield from strings(v)
    elif isinstance(node, list):
        for v in node:
            yield from strings(v)


def wave(d):
    """The object's sync wave as an int, or None when it has none that is a whole number."""
    raw = ((d["metadata"].get("annotations") or {}).get(WAVE))
    if not isinstance(raw, str) or not re.fullmatch(r"-?\d+", raw):
        return None
    return int(raw)


def check_secrets(docs):
    problems = []
    for d in docs:
        if d["kind"] == "Secret":
            problems.append("secret-object: %s is in the render" % ident(d))
        for s in strings(d):
            for pattern, what in CREDENTIAL_TEXT:
                if pattern.search(s):
                    problems.append("secret-value: %s holds %s" % (ident(d), what))
        pod = pod_spec(d)
        for c in containers(pod or {}):
            for e in c.get("env") or []:
                name = e.get("name", "")
                if "value" not in e or not CREDENTIAL_NAME.search(name):
                    continue
                # A variable that names a file says where the credential is mounted, not what it is.
                if name.endswith("_FILE") and str(e["value"]).startswith("/"):
                    continue
                if name in PLAIN_ENV:
                    continue
                problems.append("secret-value: %s sets %s to a literal value" % (ident(d), name))
            for a in list(c.get("args") or []) + list(c.get("command") or []):
                flag, eq, value = str(a).partition("=")
                if eq and CREDENTIAL_NAME.search(flag) and not (flag.endswith("-file") and value.startswith("/")):
                    problems.append("secret-value: %s passes %s as an argument" % (ident(d), flag))
    return problems


def references(docs):
    """What the Pods refer to by name and the render does not hold: {(namespace, kind, name): whether a Pod needs it to start}."""
    held = {(d["metadata"].get("namespace"), d["kind"], d["metadata"]["name"]) for d in docs}
    refs = {}

    def refer(ns, kind, source, name):
        # One reference that is not optional is enough to need the object.
        refs[(ns, kind, name)] = refs.get((ns, kind, name), False) or source.get("optional") is not True

    for d in docs:
        pod = pod_spec(d)
        if pod is None:
            continue
        ns = d["metadata"].get("namespace")
        for v in pod.get("volumes") or []:
            sources = [v] + list((v.get("projected") or {}).get("sources") or [])
            for s in sources:
                if "secret" in s:
                    refer(ns, "Secret", s["secret"], s["secret"].get("secretName") or s["secret"].get("name"))
                if "configMap" in s:
                    refer(ns, "ConfigMap", s["configMap"], s["configMap"].get("name"))
        for c in containers(pod):
            for e in c.get("env") or []:
                src = e.get("valueFrom") or {}
                if "secretKeyRef" in src:
                    refer(ns, "Secret", src["secretKeyRef"], src["secretKeyRef"].get("name"))
                if "configMapKeyRef" in src:
                    refer(ns, "ConfigMap", src["configMapKeyRef"], src["configMapKeyRef"].get("name"))
                # The gateway reads this Secret through the API, so no volume or key reference names it.
                if e.get("name") == "GATEWAY_API_KEY_SECRET" and e.get("value"):
                    refer(ns, "Secret", {}, e["value"])
            for f in c.get("envFrom") or []:
                if "secretRef" in f:
                    refer(ns, "Secret", f["secretRef"], f["secretRef"].get("name"))
                if "configMapRef" in f:
                    refer(ns, "ConfigMap", f["configMapRef"], f["configMapRef"].get("name"))
    return {r: needed for r, needed in refs.items() if r not in held}


def listed(path):
    """The objects secrets.tsv says an install has to make: a set of (namespace, kind, name)."""
    out = set()
    with open(path, encoding="utf-8") as f:
        for line in f:
            if not line.strip() or line.startswith("#"):
                continue
            parts = line.rstrip("\n").split("\t")
            if len(parts) != 4:
                raise ValueError("%s: a line does not have four tab-separated fields: %r" % (path, line))
            out.add((parts[0], parts[1], parts[2]))
    if not out:
        raise ValueError("%s lists nothing" % path)
    return out


def check_secret_list(docs, tsv):
    problems = []
    refs, want = references(docs), listed(tsv)
    for ns, kind, name in sorted({r for r, needed in refs.items() if needed} - want, key=str):
        problems.append("secret-list: the render refers to %s %s/%s, which secrets.tsv does not list" % (kind, ns, name))
    for ns, kind, name in sorted(want - refs.keys(), key=str):
        problems.append("secret-list: secrets.tsv lists %s %s/%s, which nothing in the render refers to" % (kind, ns, name))
    return problems


def check_waves(docs):
    return ["wave: %s has no sync wave that is a whole number" % ident(d) for d in docs if wave(d) is None]


def selects(service, workload):
    sel = (service.get("spec") or {}).get("selector") or {}
    labels = (((workload.get("spec") or {}).get("template") or {}).get("metadata") or {}).get("labels") or {}
    return bool(sel) and service["metadata"].get("namespace") == workload["metadata"].get("namespace") and all(
        labels.get(k) == v for k, v in sel.items())


def check_order(docs):
    problems = []
    w = {id(d): wave(d) for d in docs}
    known = [d for d in docs if w[id(d)] is not None]
    for n in (d for d in known if d["kind"] == "Namespace"):
        for d in known:
            if d["metadata"].get("namespace") == n["metadata"]["name"] and w[id(d)] <= w[id(n)]:
                problems.append("order: %s is not after its namespace" % ident(d))
    services = [d for d in known if d["kind"] == "Service"]
    workloads = [d for d in known if pod_spec(d) is not None]
    for user in workloads:
        text = " ".join(s for c in containers(pod_spec(user)) for s in strings([c.get("env"), c.get("args"), c.get("command")]))
        for svc in services:
            name, ns = svc["metadata"]["name"], svc["metadata"].get("namespace")
            same = ns == user["metadata"].get("namespace") and re.search(r"(?<![\w.-])%s:\d" % re.escape(name), text)
            far = re.search(r"(?<![\w.-])%s\.%s(\.svc)?[:./]" % (re.escape(name), re.escape(ns or "")), text)
            if not (same or far):
                continue
            for store in [svc] + [d for d in workloads if selects(svc, d)]:
                if store is not user and w[id(store)] >= w[id(user)]:
                    problems.append("order: %s names %s and is not after %s" % (ident(user), name, ident(store)))
    gateways = [d for d in known if d["kind"] == "StatefulSet" and d["metadata"]["name"] == "gateway"]
    apis = [d for d in known if d["kind"] == "Deployment" and d["metadata"]["name"] == "control-api"]
    if len(gateways) != 1 or len(apis) != 1:
        problems.append("order: the render does not hold one gateway StatefulSet and one control API Deployment")
    elif w[id(gateways[0])] <= w[id(apis[0])]:
        problems.append("order: the gateway is not after the control API, so a request could be served before the schema is whole")
    return problems


def check_images(docs, kind):
    problems, seen = [], 0
    for d in docs:
        for c in containers(pod_spec(d) or {}):
            image = c.get("image", "")
            seen += 1
            if kind and ":" in image and image.split(":")[0] in KIND_IMAGES:
                if image.split(":", 1)[1] != KIND_TAG:
                    problems.append("image: %s runs %s, not the tag %s that the kind script builds" % (ident(d), image, KIND_TAG))
            elif not DIGEST.search(image):
                problems.append("image: %s runs %s, which no digest pins" % (ident(d), image))
            elif kind and image.endswith(PLACEHOLDER):
                problems.append("image: %s runs the placeholder %s, which a kind node cannot pull" % (ident(d), image))
    if not seen:
        problems.append("image: the render runs no container")
    return problems


def claims(d):
    """The specs of the volume claims an object makes: its own, or those of a StatefulSet's templates."""
    if d["kind"] == "PersistentVolumeClaim":
        return [d.get("spec") or {}]
    if d["kind"] == "StatefulSet":
        return [t.get("spec") or {} for t in (d.get("spec") or {}).get("volumeClaimTemplates") or []]
    return []


def check_storage(docs, kind):
    want = None if kind else STORAGE_CLASS
    return ["storage: %s claims a volume of class %s, not %s" % (ident(d), c.get("storageClassName"), want)
            for d in docs for c in claims(d) if c.get("storageClassName") != want]


def check_unmetered(docs):
    problems = []
    for d in docs:
        labels = (((d.get("spec") or {}).get("template") or {}).get("metadata") or {}).get("labels") or {}
        if d["kind"] != "StatefulSet" and pod_spec(d) is not None and all(labels.get(k) == v for k, v in GATEWAY_LABELS.items()):
            problems.append("unmetered: %s carries the gateway's labels and keeps no ledger volume" % ident(d))
    return problems


def check(docs, tsv, kind=False):
    if not docs:
        return ["empty: the render holds no object"]
    return (check_secrets(docs) + check_secret_list(docs, tsv) + check_waves(docs) + check_order(docs)
            + check_images(docs, kind) + check_storage(docs, kind) + check_unmetered(docs))


def without_images(docs):
    """The objects as text with every container image and storage class left out, keyed by identity."""
    out = {}
    for d in docs:
        copy = yaml.safe_load(yaml.safe_dump(d))
        for c in containers(pod_spec(copy) or {}):
            c["image"] = ""
        for c in claims(copy):
            c.pop("storageClassName", None)
        out[ident(d)] = yaml.safe_dump(copy, sort_keys=True)
    return out


def same(base, kind):
    a, b = without_images(base), without_images(kind)
    problems = ["same: %s is in one form only" % k for k in sorted(set(a) ^ set(b))]
    problems += ["same: %s differs in more than its image and storage class" % k for k in sorted(set(a) & set(b)) if a[k] != b[k]]
    if not a:
        problems.append("same: the base holds no object")
    return problems


def applications(docs):
    return {d["metadata"]["name"]: d for d in docs if d["kind"] == "Application"}


def holdcap_files(directory):
    """The YAML files under a directory that ask for HoldCap admission."""
    found = []
    for base, _, names in sorted(os.walk(directory)):
        for n in sorted(names):
            if n.endswith((".yaml", ".yml")):
                with open(os.path.join(base, n), encoding="utf-8") as f:
                    if re.search(r"^\s*mode:\s*[\"']?HoldCap\b", f.read(), re.M):
                        found.append(n)
    return found


def roots(default, metered, repo):
    """The default root is as it was, and the metered root is it with the platform in place of the gateway and of the HoldCap engines."""
    problems = []
    a, b = applications(default), applications(metered)
    gone = {"gpu-platform-root", "gpu-platform-gateway", "gpu-platform-serving", "gpu-platform-samples"}
    new = {"gpu-platform-metered-root", "gpu-platform-metered"}
    if not gone <= set(a):
        problems.append("roots: config/argocd no longer declares %s" % ", ".join(sorted(gone - set(a))))
    if set(b) != (set(a) - gone) | new:
        problems.append("roots: the metered root declares %s and the default root %s; they may differ in %s and %s only" % (
            sorted(set(b) - set(a)), sorted(set(a) - set(b)), sorted(gone), sorted(new)))
    for name in sorted(set(a) & set(b)):
        if a[name] != b[name]:
            problems.append("roots: %s is not the same Application under both roots" % name)

    def paths(apps):
        return {n: (d.get("spec") or {}).get("source", {}).get("path") for n, d in apps.items()}

    for name, path in sorted(paths(a).items()):
        if path and "metered" in path:
            problems.append("roots: %s of the default root deploys %s, so an existing cluster would change" % (name, path))
    pa, pb = paths(a), paths(b)
    if pa.get("gpu-platform-root") != "config/argocd":
        problems.append("roots: gpu-platform-root deploys %s, not config/argocd" % pa.get("gpu-platform-root"))
    if pb.get("gpu-platform-metered-root") != "config/argocd-metered":
        problems.append("roots: gpu-platform-metered-root deploys %s, not config/argocd-metered" % pb.get("gpu-platform-metered-root"))
    if pb.get("gpu-platform-metered") != "config/platform-metered":
        problems.append("roots: gpu-platform-metered deploys %s, not config/platform-metered" % pb.get("gpu-platform-metered"))
    for name, path in sorted(pb.items()):
        if path and re.fullmatch(r"config/gateway(-[a-z-]+)?", path):
            problems.append("roots: %s of the metered root deploys %s beside the metered platform" % (name, path))
        if path and holdcap_files(os.path.join(repo, path)):
            problems.append("roots: %s of the metered root deploys an engine with HoldCap, which gateways that share their counts refuse: %s" % (
                name, ", ".join(holdcap_files(os.path.join(repo, path)))))
        if path and not os.path.isfile(os.path.join(repo, path, "kustomization.yaml")):
            problems.append("roots: %s deploys %s, which holds no kustomization.yaml" % (name, path))
    return problems


def split(docs, out):
    """Writes one file per wave and returns the waves in ascending order."""
    missing = check_waves(docs)
    if missing or not docs:
        raise ValueError("; ".join(missing) or "the render holds no object")
    by = {}
    for d in docs:
        by.setdefault(wave(d), []).append(d)
    os.makedirs(out, exist_ok=True)
    for w, group in by.items():
        with open(os.path.join(out, "wave-%d.yaml" % w), "w", encoding="utf-8") as f:
            yaml.safe_dump_all(group, f, sort_keys=False)
    return sorted(by)


def rollouts(docs):
    """The workloads of a file that have a rollout to wait for, as (kind, namespace, name)."""
    out = []
    for d in docs:
        if d["kind"] in ("Deployment", "StatefulSet", "DaemonSet"):
            ns = d["metadata"].get("namespace")
            if not ns:
                raise ValueError("%s has no namespace, so its rollout cannot be asked for" % ident(d))
            out.append((d["kind"].lower(), ns, d["metadata"]["name"]))
    return out


def main(argv):
    here = os.path.dirname(os.path.abspath(__file__))
    repo = os.path.dirname(os.path.dirname(here))
    try:
        if len(argv) >= 2 and argv[0] == "check" and argv[2:] in ([], ["--kind"]):
            problems = check(load(argv[1]), os.path.join(here, "secrets.tsv"), kind=argv[2:] == ["--kind"])
        elif len(argv) == 3 and argv[0] == "same":
            problems = same(load(argv[1]), load(argv[2]))
        elif len(argv) == 3 and argv[0] == "roots":
            problems = roots(load(argv[1]), load(argv[2]), repo)
        elif len(argv) == 3 and argv[0] == "split":
            for w in split(load(argv[1]), argv[2]):
                print(w)
            return 0
        elif len(argv) == 2 and argv[0] == "rollouts":
            for row in rollouts(load(argv[1])):
                print("\t".join(row))
            return 0
        else:
            print(__doc__, file=sys.stderr)
            return 2
    except (OSError, ValueError, yaml.YAMLError) as e:
        print("render: %s" % e, file=sys.stderr)
        return 2
    for p in problems:
        print("FAIL " + p)
    if problems:
        return 1
    print("ok: %s" % " ".join(argv))
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
