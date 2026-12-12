"""Renders the stable and canary InferenceDeployments for a model reference.

Both serve the reference's name as their model name, because the gateway splits a model's traffic only across the
deployments serving that same name.
Both name RoundRobin, because the gateway applies a routing policy only when every deployment of the model names it.
"""

import json

import modelref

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
    """The InferenceDeployment for one arm; the annotations tie the running object to the reference's digest.

    A reference with an engine renders a real vLLM engine: its profile, its Hub commit and its own pinned image, on
    one GPU (a co-host profile's GPU is one of the two devices one card is advertised as).
    image is then refused, because a second source of the image could disagree with the reference silently.
    """
    obj = _render(ref, role, base, namespace, image, ref_path)
    engine = ref.get("engine")
    if engine is not None:
        if image:
            raise ValueError("an engine reference pins its own image; do not pass one")
        obj["spec"]["image"] = engine["image"]
        obj["spec"]["gpuCount"] = 1
        obj["spec"]["port"] = modelref.ENGINE_PORT
        obj["spec"]["engine"] = {"vllm": {"profile": engine["profile"], "modelRevision": engine["modelRevision"]}}
    elif not image:
        raise ValueError("a stub reference needs the stub image")
    return obj


def _render(ref, role, base, namespace, image, ref_path):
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
