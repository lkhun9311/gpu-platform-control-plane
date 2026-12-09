"""The VPC CNI facts an EKS run records, from the raw answers that hold them.

    python3 cni_facts.py <aws-node DaemonSet JSON> <describe-addon JSON> <describe-cluster JSON> <context server>

It is a file of its own so a test can feed it a DaemonSet shaped as the add-on ships it, not facts already normalised.
The DaemonSet names the policy agent's container aws-eks-nodeagent (charts/aws-vpc-cni/templates/daemonset.yaml in
aws/amazon-vpc-cni-k8s); aws-network-policy-agent is only its image repository, and looking that up as a container name
finds nothing.
"""
import json
import sys

AGENT_CONTAINER = "aws-eks-nodeagent"


def facts(ds, addon_answer, cluster_answer, context_server):
    addon = addon_answer["addon"]
    cluster = cluster_answer["cluster"]
    containers = {c["name"]: c for c in ds["spec"]["template"]["spec"]["containers"]}
    cni = containers.get("aws-node", {})
    agent = containers.get(AGENT_CONTAINER, {})
    env = {e["name"]: e.get("value") for e in cni.get("env", [])}
    st = ds.get("status", {})
    try:
        cfg = json.loads(addon.get("configurationValues") or "{}")
    except ValueError:
        cfg = None
    return {
        "vpc_cni_image": cni.get("image"),
        "vpc_cni_addon_version": addon.get("addonVersion"),
        "addon_status": addon.get("status"),
        "addon_configuration": cfg,
        "addon_cluster_name": addon.get("clusterName"),
        "cluster_name": cluster.get("name"),
        "cluster_endpoint": cluster.get("endpoint"),
        "context_server": context_server,
        "enforcing_mode": env.get("NETWORK_POLICY_ENFORCING_MODE"),
        "network_policy_agent_image": agent.get("image"),
        "network_policy_agent_args": agent.get("args", []),
        "aws_node_rollout": {
            "desired": st.get("desiredNumberScheduled"),
            "updated": st.get("updatedNumberScheduled"),
            "ready": st.get("numberReady"),
            "generation_observed": st.get("observedGeneration") == ds["metadata"].get("generation"),
        },
    }


if __name__ == "__main__":
    ds_path, addon_path, cluster_path, server = sys.argv[1:]
    with open(ds_path) as a, open(addon_path) as b, open(cluster_path) as c:
        print(json.dumps(facts(json.load(a), json.load(b), json.load(c), server), indent=2))
