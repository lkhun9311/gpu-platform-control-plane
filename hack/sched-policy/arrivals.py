"""The arrivals of the scheduling policy study and the Kueue objects of each policy (issue 1011).

Every segment is replayed on an idle cluster, so what one segment leaves waiting cannot change the next.
A job is (time, name, tenant, card type, pods, cards per pod, seconds, topology), and "rack" asks for one rack.
"""

GPU = "nvidia.com/gpu"
WEIGHTS = {"x": 1, "y": 3}


def backlog(count, seconds):
    """Both tenants bring the same work at the same moment, one card at a time, in alternating order."""
    return [(0, f"{t}{i:02d}", t, "b", 1, 1, seconds, None) for i in range(count) for t in "xy"]


def stream(count, every, seconds):
    return [(round(i * every, 1), f"s{i:02d}", "x", "a", 1, 1, seconds, None) for i in range(count)]


SEGMENTS = {
    # Three cards of each rack are taken, so two cards are free and no rack holds both.
    "fragmented": [(0, "wide", "x", "a", 2, 3, 60, None), (10, "pair", "x", "a", 2, 1, 30, "rack"), (20, "single", "x", "a", 1, 1, 20, None)],
    # Four of the eight B cards belong to nobody, and both tenants could fill all of them.
    "share": backlog(36, 20),
    # The same, while tenant x also runs on four A cards beyond its quota that nobody else wants.
    "share-with-idle-loan": [(0, "loan", "x", "a", 2, 4, 150, None)] + [(10, *j[1:]) for j in backlog(36, 20)],
    # About four and about five single cards are in use at any time, and one job needs four cards on one node.
    "overtake-four": stream(20, 6, 24) + [(30, "whole", "x", "a", 1, 4, 20, None)],
    "overtake-five": stream(24, 5, 26) + [(30, "whole", "x", "a", 1, 4, 20, None)],
    # Tenant x runs on its own four A cards and on the four of tenant y, who comes back.
    "give-back": [(0, "borrower", "x", "a", 2, 4, 90, None), (30, "owner", "y", "a", 1, 4, 20, None)],
    # The same loan in eight jobs of one card, so four cards can come back without ending the rest, but not always from one node.
    "give-back-singles": [(0, f"b{i}", "x", "a", 1, 1, 90, None) for i in range(8)] + [(30, "owner", "y", "a", 1, 4, 20, None)],
}
# The seconds, from the segment's start, in which both tenants still have work waiting.
WINDOWS = {"share": (25, 85), "share-with-idle-loan": (35, 95)}

POLICIES = {
    "quota": {"fair": False, "topology": False, "order": "BestEffortFIFO"},
    "fair": {"fair": True, "topology": False, "order": "BestEffortFIFO"},
    "topology": {"fair": False, "topology": True, "order": "BestEffortFIFO"},
    "both": {"fair": True, "topology": True, "order": "BestEffortFIFO"},
}
# Strict order is the control of the overtaking segments, since it is what serves the job that is overtaken.
STRICT = {f"{p}-strict": {**POLICIES[p], "order": "StrictFIFO"} for p in ("quota", "topology")}


def segments(policy):
    return [s for s in SEGMENTS if s.startswith("overtake")] if policy in STRICT else list(SEGMENTS)


def group(quota):
    return [{"coveredResources": [GPU], "flavors": [{"name": f, "resources": [{"name": GPU, "nominalQuota": str(n)}]} for f, n in quota.items()]}]


def objects(policy):
    """What stands before a job arrives; the quotas add up to the eight cards of each type."""
    p = {**POLICIES, **STRICT}[policy]
    api = "kueue.x-k8s.io/v1beta2"
    out = [{"apiVersion": api, "kind": "Topology", "metadata": {"name": "racks"}, "spec": {"levels": [{"nodeLabel": "rack"}, {"nodeLabel": "kubernetes.io/hostname"}]}}]
    for f in "ab":
        spec = {"nodeLabels": {"card-type": f}}
        if p["topology"]:
            spec["topologyName"] = "racks"
        out.append({"apiVersion": api, "kind": "ResourceFlavor", "metadata": {"name": f}, "spec": spec})
    out.append({"apiVersion": api, "kind": "Cohort", "metadata": {"name": "pool"}, "spec": {"resourceGroups": group({"a": 0, "b": 4})}})
    for t, w in WEIGHTS.items():
        out.append({"apiVersion": api, "kind": "ClusterQueue", "metadata": {"name": t}, "spec": {
            "cohortName": "pool", "namespaceSelector": {}, "queueingStrategy": p["order"], "resourceGroups": group({"a": 4, "b": 2}),
            "preemption": {"reclaimWithinCohort": "Any", "withinClusterQueue": "LowerPriority"},
            # The weight is written under every policy, so that only the controller's switch decides whether it counts.
            "fairSharing": {"weight": str(w)}}})
        out.append({"apiVersion": api, "kind": "LocalQueue", "metadata": {"name": "jobs", "namespace": f"tenant-{t}"}, "spec": {"clusterQueue": t}})
    return out


def job(segment, arrival, policy, image):
    at, name, tenant, card, pods, cards, seconds, topology = arrival
    annotations = {"kueue.x-k8s.io/podset-required-topology": "rack"} if topology and {**POLICIES, **STRICT}[policy]["topology"] else {}
    return {"apiVersion": "batch/v1", "kind": "Job",
            "metadata": {"name": name, "namespace": f"tenant-{tenant}", "labels": {"kueue.x-k8s.io/queue-name": "jobs", "segment": segment}},
            "spec": {"suspend": True, "parallelism": pods, "completions": pods, "completionMode": "Indexed", "backoffLimit": 0, "template": {
                "metadata": {"annotations": annotations, "labels": {"segment": segment}},
                "spec": {"restartPolicy": "Never", "terminationGracePeriodSeconds": 1, "nodeSelector": {"card-type": card},
                         "containers": [{"name": "work", "image": image, "imagePullPolicy": "IfNotPresent", "command": ["sleep", str(seconds)],
                                         "resources": {"limits": {GPU: str(cards)}}}]}}}}
