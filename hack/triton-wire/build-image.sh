#!/usr/bin/env bash
# Builds the capture image from the layers of the pinned Triton image that layers.txt names.
# The whole image is 11.6 GB compressed and most of it is CUDA, PyTorch and vLLM, which a wire capture on CPU never runs.
# The five layers fetched here are 0.8 GB together, and each is checked against its digest before anything is taken from it.
#
#   hack/triton-wire/build-image.sh <work directory>
set -euo pipefail
HERE="$(cd "$(dirname "$0")" && pwd)"
WORK="${1:?usage: build-image.sh <work directory>}"
REPO=nvidia/tritonserver
# The amd64 manifest of 26.10-vllm-python-py3, the image the Triton runtime profile pins.
PINNED=3f35350e228d03398df05b61aa16562d50de02e8b626c7ab210663364e80ad7b
mkdir -p "$WORK/blobs" "$WORK/ctx"
rm -rf "$WORK/ctx/rootfs"
mkdir -p "$WORK/ctx/rootfs"
TOKEN="$(curl -sf "https://nvcr.io/proxy_auth?scope=repository:$REPO:pull" | python3 -c 'import json,sys; print(json.load(sys.stdin)["token"])')"
# The manifest is fetched by its digest and checked against it, and a layer that is not in it is refused.
MANIFEST="$WORK/manifest.json"
curl -sfL -H "Authorization: Bearer $TOKEN" -H 'Accept: application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.v2+json' \
  "https://nvcr.io/v2/$REPO/manifests/sha256:$PINNED" -o "$MANIFEST"
echo "$PINNED  $MANIFEST" | sha256sum -c - >&2
mkdir -p "$WORK/ctx/rootfs/opt"
echo "source_image: nvcr.io/$REPO@sha256:$PINNED" >"$WORK/ctx/rootfs/opt/triton-wire-source.txt"
take() {
  local digest="$1"
  shift
  grep -q "\"sha256:$digest\"" "$MANIFEST" || { echo "FAIL: layer $digest is not in the pinned manifest" >&2; exit 1; }
  echo "source_layer: sha256:$digest" >>"$WORK/ctx/rootfs/opt/triton-wire-source.txt"
  local blob="$WORK/blobs/$digest"
  [[ -s $blob ]] || curl -sfL -H "Authorization: Bearer $TOKEN" "https://nvcr.io/v2/$REPO/blobs/sha256:$digest" -o "$blob"
  echo "$digest  $blob" | sha256sum -c - >&2
  tar -xzf "$blob" -C "$WORK/ctx/rootfs" --no-same-owner --wildcards "$@"
}
D=usr/local/lib/python3.12/dist-packages
take 28e2ed941ab15ca3cc38e8fce2ddb05849e24964e57420a1546ca5a88c41c5fc 'usr/lib/x86_64-linux-gnu/libdcgm.so.4*'
take abedb86fe4a491a18b46f4f0b5e76c30995473eca2a4adf05867b0beff91c4c3 "$D/numpy*"
take 869212a53c05e59f0fcac579af4b0131b46ab2f1fe30cedb4d27600bc4b14f8f opt/tritonserver
take 3e31a8226c9d73616d18bb44d9d384328d8e1392fd18522f5e45b7bcadcde6c5 "$D/tritonserver*" "$D/tritonfrontend*"
take 52b63cc0c5f9aec205cd0c9d57f38e0463909be46b852190ba01394513e9f2bd "$D/openai*" "$D/httpx*" "$D/distro*"
cp "$HERE/Dockerfile" "$WORK/ctx/Dockerfile"
docker build -t triton-wire-capture:2.74.0 "$WORK/ctx" >"$WORK/build.log" 2>&1 || { tail -20 "$WORK/build.log" >&2; exit 1; }
docker image inspect --format 'built triton-wire-capture:2.74.0 {{.Id}}' triton-wire-capture:2.74.0
