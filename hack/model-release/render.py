"""Renders the stable and canary InferenceDeployments for a model reference.

Both serve the reference's name as their model name, because the gateway splits a model's traffic only across the
deployments serving that same name.
Both name RoundRobin, because the gateway applies a routing policy only when every deployment of the model names it.
"""

import json

GROUP = "platform.lkhun9311.github.io"
ANN = "model-release." + GROUP + "/"
ROLE_LABEL = ANN + "role"
CANARY_SUFFIX = "-canary"


def object_name(base, role):
    if role == "stable":
        return base
    if role == "canary":
        return base + CANARY_SUFFIX
    raise ValueError(f"role must be stable or canary, got {role!r}")


def render(ref, role, base, namespace, image, ref_path):
    """The InferenceDeployment for one arm; the annotations tie the running object to the reference's digest."""
    return {
        "apiVersion": GROUP + "/v1",
        "kind": "InferenceDeployment",
        "metadata": {
            "name": object_name(base, role),
            "namespace": namespace,
            "labels": {ROLE_LABEL: role},
            "annotations": {
                ANN + "revision": ref["revision"],
                ANN + "manifest-sha256": ref["manifestSha256"],
                ANN + "ref": ref_path,
            },
        },
        "spec": {
            "model": {"name": ref["name"], "storageUri": ref["storageUri"]},
            "image": image,
            "gpuCount": 0,
            "replicas": 1,
            "port": 8090,
            "routing": {"policy": "RoundRobin"},
        },
    }


def _scalar(v):
    # JSON string quoting is valid YAML, so no value can be misread as a number, a boolean or a comment.
    if isinstance(v, bool):
        return "true" if v else "false"
    if isinstance(v, (int, float)):
        return json.dumps(v)
    if isinstance(v, str):
        return json.dumps(v)
    raise TypeError(f"cannot render {type(v).__name__} as YAML")


def to_yaml(obj, indent=0):
    """A YAML rendering of nested dicts and scalars, enough for the fixed shape render returns."""
    pad = "  " * indent
    lines = []
    for key, value in obj.items():
        k = json.dumps(key) if any(c in key for c in ":/ #") else key
        if isinstance(value, dict):
            lines.append(f"{pad}{k}:")
            lines.append(to_yaml(value, indent + 1))
        elif isinstance(value, list):
            raise TypeError("lists are not part of the rendered shape")
        else:
            lines.append(f"{pad}{k}: {_scalar(value)}")
    return "\n".join(lines)


def document(obj, header=None):
    text = to_yaml(obj) + "\n"
    if header:
        text = "".join(f"# {h}\n" for h in header) + text
    return text
