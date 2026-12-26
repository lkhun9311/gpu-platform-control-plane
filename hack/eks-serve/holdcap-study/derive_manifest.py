"""Derives one cell's replay manifest from the diagnostic's archived one.

    python3 derive_manifest.py <archived manifest> <out> --arm Off|HoldCap --gateway-url URL \
        --gateway-sha SHA --gateway-image REF@sha256:... --engine-image REF@sha256:...

Everything the load is made of is kept as archived: seed, trace checksum, prompt lengths, output limits, timeout,
model, tokenizer revision and prompt corpus.
Replaced: the study and arm, so every raw row is stamped with this study's; the trace path, made relative so the
manifest travels with its trace; the gateway URL; and the provenance, which must name the builds that answered.
Dropped: gatewayBase and gatewayBinarySHA256, which describe the lab's hand-built gateway binary; the product's is
named by its image digest instead.
With --trace, the trace path and checksum are those of the file given instead, so a dedicated arm of the GPU-hours-saved
study replays its own tenant's rows; everything else about the load stays as archived.
The output is JSON, which the harness reads as YAML.
"""

from __future__ import annotations

import argparse
import hashlib
import json
import os
import re
import sys

import yaml

STUDIES = ("holdcap-product-transfer-2026-10-15", "holdcap-product-transfer-r2-2026-10-15",
           "holdcap-product-transfer-bound-off-2026-10-21", "holdcap-product-repeat-2026-12-06",
           "holdcap-product-split-2026-12-07-r1", "holdcap-product-split-2026-12-07-r2",
           "holdcap-product-split-2026-12-07-r3", "holdcap-product-split-2026-12-07-r4",
           "gpu-hours-saved-2026-12-12", "pooled-vs-dedicated-2026-12-12", "holdcap-capacity-2026-12-12",
           "holdcap-reproduce-2026-12-13")
# The pooled-against-dedicated study runs every engine Off and names its arms by topology, so its rows carry the
# topology as their arm (internal/bench/study.go, StudyPooledDedicated); every other study names the engine's mode.
STUDY_ARMS = {"pooled-vs-dedicated-2026-12-12": ("Dedicated2", "Pooled2")}
MODE_ARMS = ("Off", "HoldCap")
DIGEST = re.compile(r"^\S+@sha256:[0-9a-f]{64}$")
COMMIT = re.compile(r"^[0-9a-f]{40}$")


def derive(archived: dict, arm: str, gateway_url: str, gateway_sha: str, gateway_image: str, engine_image: str,
           study: str = STUDIES[0], trace: str | None = None) -> dict:
    if archived.get("study") != "admission-diagnostic-2026-10-10" or archived.get("arm") not in ("off", "hold-cap"):
        raise ValueError(f"not one of the diagnostic's off or hold-cap manifests: {archived.get('study')} {archived.get('arm')}")
    if study not in STUDIES:
        raise ValueError(f"study {study!r} is not a registered run of this study")
    if arm not in STUDY_ARMS.get(study, MODE_ARMS):
        raise ValueError(f"arm {arm!r} is not one of {', '.join(STUDY_ARMS.get(study, MODE_ARMS))} for {study}")
    if not COMMIT.match(gateway_sha):
        raise ValueError(f"gateway sha {gateway_sha!r} is not a commit")
    for name, ref in (("gateway", gateway_image), ("engine", engine_image)):
        if not DIGEST.match(ref):
            raise ValueError(f"{name} image {ref!r} is not pinned by digest")
    out = {k: v for k, v in archived.items() if k not in ("gatewayBase", "gatewayBinarySHA256")}
    out.update({
        "study": study,
        "arm": arm,
        "tracePath": os.path.basename(archived["tracePath"]).replace("hold-cap", "off"),
        "gatewayURL": gateway_url,
        "gatewaySHA": gateway_sha,
        "imageDigests": {"gateway": gateway_image, "engine": engine_image},
    })
    # The checksum is read from the file itself, because the replay refuses a trace whose bytes do not hash to it, and a
    # checksum passed by hand could name another file.
    if trace is not None:
        with open(trace, "rb") as handle:
            out["traceChecksum"] = hashlib.sha256(handle.read()).hexdigest()
        out["tracePath"] = os.path.basename(trace)
    return out


def main(argv):
    p = argparse.ArgumentParser()
    p.add_argument("archived")
    p.add_argument("out")
    p.add_argument("--arm", required=True)
    p.add_argument("--gateway-url", required=True)
    p.add_argument("--gateway-sha", required=True)
    p.add_argument("--gateway-image", required=True)
    p.add_argument("--engine-image", required=True)
    p.add_argument("--study", default=STUDIES[0])
    p.add_argument("--trace")
    a = p.parse_args(argv)
    with open(a.archived) as f:
        archived = yaml.safe_load(f)
    try:
        out = derive(archived, a.arm, a.gateway_url, a.gateway_sha, a.gateway_image, a.engine_image, a.study, a.trace)
    except (OSError, ValueError) as exc:
        print(f"derive_manifest: {exc}", file=sys.stderr)
        return 1
    with open(a.out, "w") as f:
        json.dump(out, f, indent=1, sort_keys=True)
        f.write("\n")
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
