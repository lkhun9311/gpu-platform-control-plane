#!/usr/bin/env python3
"""What a session's nodes took from the ECR mirror and what crossed its NAT gateway (hack/lib/node-mirror.sh).

    kubectl get nodes -o json | node_mirror.py nodes >>nodes.jsonl
    node_mirror.py record DIR NAT_ZONE

`record` writes DIR/node-images.tsv and DIR/nat-gb.txt and prints both.
A source that could not be read is NO RESULT, never a zero.
"""

import json
import os
import re
import sys
import time
from datetime import datetime

NAT_USD_PER_GB = 0.059
PERIOD_S = 300  # what mirror_record asks CloudWatch for


def nodes(src, out):
    for node in json.load(src)["items"]:
        labels = node["metadata"].get("labels", {})
        names = {n for i in node["status"].get("images", []) for n in i.get("names") or []}
        row = {
            "instance": node["spec"].get("providerID", "").rsplit("/", 1)[-1],
            "zone": labels.get("topology.kubernetes.io/zone", "unknown"),
            "group": labels.get("eks.amazonaws.com/nodegroup", "unknown"),
            "images": sorted(n for n in names if "@sha256:" in n),
            "at": int(time.time()),
        }
        print(json.dumps(row), file=out)


def load(path):
    try:
        with open(path) as f:
            return json.load(f)
    except (OSError, ValueError):
        return None


def delivered(events):
    """(instance, repository) -> the layers ECR gave that instance from a mirror repository."""
    got = {}
    for event in events.get("Events", []):
        detail = json.loads(event["CloudTrailEvent"])
        params = detail.get("requestParameters") or {}
        repo = params.get("repositoryName", "")
        # An EC2 role's session is named by its instance.
        who = detail.get("userIdentity", {}).get("arn", "").rsplit("/", 1)[-1]
        if detail.get("errorCode") or not repo.startswith("mirror/") or not who.startswith("i-"):
            continue
        got.setdefault((who, repo), set()).add(params.get("layerDigest"))
    return got


def image_rows(directory):
    """One row for each node and each large image it holds."""
    seen = {}
    with open(os.path.join(directory, "nodes.jsonl")) as f:
        for line in f:
            row = json.loads(line)
            # A node read twice keeps every image either reading showed.
            kept = seen.setdefault(row["instance"], {**row, "images": set()})
            kept["images"] |= set(row["images"])
    events = load(os.path.join(directory, "ecr-layer-events.json"))
    got = None if events is None else delivered(events)
    manifests = {}
    for name in os.listdir(directory):
        m = re.fullmatch(r"(.+)@([0-9a-f]{64})\.json", name)
        if m:
            manifests[m[2]] = load(os.path.join(directory, name))
    for n, instance in enumerate(sorted(seen), 1):
        node = seen[instance]
        for image in sorted(node["images"]):
            name, digest = image.split("@sha256:")
            manifest = manifests.get(digest)
            if manifest is None:
                continue
            layers = {x["digest"]: x["size"] for x in manifest["layers"]}
            if got is None:
                source = "NO RESULT: ECR's events could not be read"
            else:
                have = got.get((instance, "mirror/" + name), set()) & set(layers)
                source = f"mirror {len(have)} of {len(layers)} layers"
                if len(have) < len(layers):
                    short = sum(size for digest_, size in layers.items() if digest_ not in have)
                    source += f", {short / 1e9:.2f} GB not shown to come from it"
            # Named by its order and not by its instance ID, which this repository does not publish.
            yield [f"node-{n}", node["group"], node["zone"], f"{name}@sha256:{digest[:12]}", f"{sum(layers.values()) / 1e9:.2f}", source]


def in_use(directory):
    """From when to when the session is known to have used the gateway: its own reading and the last one of the nodes."""
    with open(os.path.join(directory, "nat.txt")) as f:
        first = int(f.read().split()[2])
    last = first
    try:
        with open(os.path.join(directory, "nodes.jsonl")) as f:
            last = max([first] + [json.loads(line)["at"] for line in f])
    except FileNotFoundError:
        pass
    return first, last


def unread(points, first, last):
    """Seconds between first and last that no reading covers."""
    missing, until = 0, first
    for start in sorted(datetime.fromisoformat(p["Timestamp"].replace("Z", "+00:00")).timestamp() for p in points):
        missing += max(min(start, last) - until, 0)
        until = max(until, start + PERIOD_S)
    return missing + max(last - until, 0)


def nat_line(directory):
    """Both directions are charged, so both are counted."""
    total = 0
    parts = []
    missing = 0
    try:
        first, last = in_use(directory)
    except (OSError, ValueError, KeyError, IndexError):
        return "NAT gateway: NO RESULT, when the session used it is not known"
    for metric in ("BytesInFromDestination", "BytesInFromSource"):
        points = (load(os.path.join(directory, metric + ".json")) or {}).get("Datapoints")
        if not points:
            return f"NAT gateway: NO RESULT, {metric} could not be read"
        size = sum(p["Sum"] for p in points)
        missing = max(missing, unread(points, first, last))
        total += size
        parts.append(f"{metric} {size / 1e9:.2f} GB")
    if missing:
        return f"NAT gateway: NO RESULT, no reading for {missing / 60:.0f} min of its use; the rest is {total / 1e9:.2f} GB ({', '.join(parts)})"
    return f"NAT gateway: {total / 1e9:.2f} GB, about ${total / 1e9 * NAT_USD_PER_GB:.2f} ({', '.join(parts)})"


def record(directory, nat_zone):
    rows = []
    try:
        rows = list(image_rows(directory))
        if not rows:
            print("node images: NO RESULT, no node was seen with a large image of this session")
    except (OSError, ValueError, KeyError) as why:
        print(f"node images: NO RESULT, {type(why).__name__}: {why}")
    with open(os.path.join(directory, "node-images.tsv"), "w") as f:
        print("node\tgroup\tzone\timage\tgb\tsource", file=f)
        for row in rows:
            print("\t".join(row), file=f)
            print(" ".join(row[:3]) + f" (NAT gateway in {nat_zone}) {row[3]} {row[4]} GB: {row[5]}")
    line = nat_line(directory)
    with open(os.path.join(directory, "nat-gb.txt"), "w") as f:
        print(line, file=f)
    print(line)


if __name__ == "__main__":
    if sys.argv[1:] == ["nodes"]:
        nodes(sys.stdin, sys.stdout)
    elif len(sys.argv) == 4 and sys.argv[1] == "record":
        record(sys.argv[2], sys.argv[3])
    else:
        sys.exit(__doc__)
