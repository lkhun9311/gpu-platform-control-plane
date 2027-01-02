#!/usr/bin/env bash
# Shows on a real containerd what infra/aws/cluster/node-mirror.sh makes a node do, on a throwaway kind cluster and
# local registries, with images of a few kilobytes on top of busybox.
#
#   CRANE=<path to crane> bash hack/test/rehearse-node-mirror.sh
#
# The node runs the script that the EKS nodes run, with a stand-in for `aws` that answers the token request.
# Only the address of the public registry is changed afterwards, to a local one whose log can be read.
#
#   nm-upstream  the public registry, without authentication
#   nm-mirror    ECR's part: basic authentication, and a redirect to another host for every layer
#   nm-blobs     S3's part: serves the layers and logs whether a request carried Authorization
#   nm-expired   ECR's answer to a token past its 12 hours: 403 to everything
#
# It deletes the cluster, the containers and the network it made, and nothing else.
set -uo pipefail
cd "$(dirname "$0")/../.." || exit 1
CRANE="${CRANE:-bin/crane}"
CLUSTER="node-mirror"
NET=nm-net
REGISTRY_IMAGE=registry@sha256:66d78699d82f4e3d727920a71d4eea2fca96629a9179a92e3e5374c93283fdf5
PYTHON_IMAGE=python:3.12-slim
BUSYBOX=docker.io/library/busybox:1.37.0
work=$(mktemp -d)
# shellcheck source=hack/lib/kind-owned.sh
. hack/lib/kind-owned.sh
# shellcheck source=hack/lib/node-mirror.sh
. hack/lib/node-mirror.sh

fails=0
made=()
ok() { echo "ok: $*"; }
bad() { echo "FAIL: $*"; fails=$((fails + 1)); }
die() { echo "FAIL: $*"; exit 1; }
cleanup() {
  ko_delete "$CLUSTER" "$KO_MARK"
  for c in "${made[@]}"; do docker rm -fv "$c" >/dev/null; done
  docker network rm "$NET" >/dev/null 2>&1
}
trap cleanup EXIT
run() {
  docker run -d --name "$1" --network "$NET" "${@:2}" >/dev/null || die "could not start $1"
  made+=("$1")
}

# --- the registries ---
docker network create "$NET" >/dev/null || die "could not make the network $NET"
mkdir -p "$work/auth" "$work/data"
chmod 755 "$work" "$work/auth"
chmod 777 "$work/data"
python3 -c 'import bcrypt; print("AWS:" + bcrypt.hashpw(b"good", bcrypt.gensalt(4)).decode())' >"$work/auth/htpasswd"
cat >"$work/mirror.yml" <<'EOF'
version: 0.1
storage:
  filesystem:
    rootdirectory: /var/lib/registry
middleware:
  storage:
    - name: redirect
      options:
        baseurl: http://nm-blobs:8000
http:
  addr: :5000
auth:
  htpasswd:
    realm: ecr
    path: /auth/htpasswd
EOF
cat >"$work/blobs.py" <<'EOF'
import http.server, os, sys
refuse = sys.argv[1] == "refuse"
class H(http.server.SimpleHTTPRequestHandler):
    def do_GET(self):
        print(self.path, "Authorization:", "present" if self.headers.get("Authorization") else "absent", flush=True)
        if refuse:
            self.send_error(403)
        else:
            super().do_GET()
    do_HEAD = do_GET
os.chdir("/data")
http.server.ThreadingHTTPServer(("", 8000), H).serve_forever()
EOF
run nm-upstream -p 127.0.0.1::5000 "$REGISTRY_IMAGE"
run nm-mirror -p 127.0.0.1::5000 -v "$work/auth:/auth:ro" -v "$work/data:/var/lib/registry" -v "$work/mirror.yml:/etc/distribution/config.yml:ro" "$REGISTRY_IMAGE"
# The registry asks for a layer by its path under its root directory.
run nm-blobs -p 127.0.0.1::8000 -v "$work/data:/data:ro" -v "$work/blobs.py:/blobs.py:ro" "$PYTHON_IMAGE" python3 -u /blobs.py serve
run nm-expired -v "$work/blobs.py:/blobs.py:ro" -v "$work/auth:/data:ro" "$PYTHON_IMAGE" python3 -u /blobs.py refuse
port() { docker port "$1" "$2" | head -1; }
up="$(port nm-upstream 5000)" mi="$(port nm-mirror 5000)" bl="$(port nm-blobs 8000)"
# Its own credentials file, so that the caller's is neither read nor written.
export DOCKER_CONFIG="$work/docker"
for _ in $(seq 30); do curl -fsS "http://$up/v2/" >/dev/null 2>&1 && curl -s "http://$mi/v2/" >/dev/null && break; sleep 1; done
[[ -n "$up" && -n "$mi" && -n "$bl" ]] || die "a registry did not start: $(docker logs nm-mirror 2>&1 | tail -2)"
"$CRANE" auth login "$mi" -u AWS -p good >/dev/null 2>&1 || die "the mirror refused the right password"

# --- the images: each with a layer of its own, so that no pull is answered from an earlier one ---
# image NAME ARCH: pushes it to the public registry and prints its digest.
image() {
  mkdir -p "$work/$1-$2"
  head -c 4096 /dev/urandom | base64 >"$work/$1-$2/unique"
  tar -C "$work/$1-$2" -cf "$work/$1-$2.tar" unique
  "$CRANE" append --insecure --platform "linux/$2" -b "$BUSYBOX" -f "$work/$1-$2.tar" -t "$up/lab/$1:$2" >"$work/crane.log" 2>&1 || die "could not build lab/$1 for $2: $(tail -2 "$work/crane.log")" >&2
  "$CRANE" digest --insecure "$up/lab/$1:$2"
}
# own_layer REF: the layer only that image has.
own_layer() { "$CRANE" manifest --insecure "$1" | python3 -c 'import json, sys; print(json.load(sys.stdin)["layers"][-1]["digest"])'; }
a_amd="$(image both amd64)"
a_arm="$(image both arm64)"
"$CRANE" index append --insecure -m "$up/lab/both@$a_amd" -m "$up/lab/both@$a_arm" -t "$up/lab/both:index" >"$work/crane.log" 2>&1 || die "could not make the index: $(tail -2 "$work/crane.log")"
both="$("$CRANE" digest --insecure "$up/lab/both:index")"
absent="$(image absent amd64)" wrong="$(image wrong amd64)" expired="$(image expired amd64)" down="$(image down amd64)"
# The copy is the one hack/mirror-public-images.sh makes: the amd64 image alone, under the pinned digest as its tag.
for pair in "both $both" "wrong $wrong" "expired $expired" "down $down"; do
  read -r name pin <<<"$pair"
  "$CRANE" copy --insecure --platform linux/amd64 "$up/lab/$name@$pin" "$mi/mirror/docker.io/lab/$name:$(mirror_tag "$pin")" >"$work/crane.log" 2>&1 || die "could not copy lab/$name: $(tail -2 "$work/crane.log")"
done
"$CRANE" digest --insecure "$mi/mirror/docker.io/lab/both@$both" >/dev/null 2>&1 && bad "the mirror holds the index, so this rehearsal shows less than it says"

# --- the node ---
# The EKS AMI's containerd reads this directory (nodeadm's config2.template.toml), and kind's does not until it is told to.
cat >"$work/kind.yaml" <<'EOF'
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
containerdConfigPatches:
  - |-
    [plugins."io.containerd.cri.v1.images".registry]
      config_path = "/etc/containerd/certs.d:/etc/docker/certs.d"
EOF
ko_create "$CLUSTER" "$KO_MARK" --config "$work/kind.yaml" --image "$KO_EKS_NODE_IMAGE" --kubeconfig "$work/kubeconfig" --wait 180s >"$work/kind.log" 2>&1 || die "kind: $(tail -3 "$work/kind.log")"
node="$CLUSTER-control-plane"
docker network connect "$NET" "$node" || die "could not put the node beside the registries"
docker exec "$node" containerd --version
# node_script PASSWORD MIRROR: the node's own script, with a token for PASSWORD at MIRROR.
node_script() {
  local token
  token="$(printf 'AWS:%s' "$1" | base64 -w0)"
  printf '#!/bin/bash\nprintf "%%s\\t%%s\\n" "%s" "%s"\n' "$token" "$2" | docker exec -i "$node" sh -c 'cat >/usr/local/bin/aws && chmod +x /usr/local/bin/aws'
  { printf '#!/bin/bash\nMIRROR_REGION=ap-northeast-2\n'; cat infra/aws/cluster/node-mirror.sh; } | docker exec -i "$node" bash || die "the node's script failed"
  docker exec "$node" sed -i 's|^server = .*|server = "http://nm-upstream:5000"|' /etc/containerd/certs.d/docker.io/hosts.toml
}
since() { date -u +%Y-%m-%dT%H:%M:%S.%NZ; }
# asked CONTAINER SINCE TEXT: the requests CONTAINER logged since then that contain TEXT.
asked() { docker logs --since "$2" "$1" 2>&1 | grep -E '"(GET|HEAD) |http.request.uri|Authorization:' | grep -F -- "$3"; }
# falls_back NAME DIGEST WHY: the pull works and its own layer came from the public registry.
falls_back() {
  local t0 layer out
  t0="$(since)"
  layer="$(own_layer "$up/lab/$1@$2")"
  t0="$(since)"
  out="$(docker exec "$node" crictl pull "docker.io/lab/$1@$2" 2>&1)" || { bad "$3: the pull failed: $out"; return; }
  sleep 1
  if [[ -n "$(asked nm-upstream "$t0" "$layer")" && -z "$(asked nm-blobs "$t0" "${layer#sha256:}")" ]]; then
    ok "$3: the pull works and the layer comes from the public registry"
  else
    bad "$3: the layer's source is not the public registry"
  fi
}

node_script good http://nm-mirror:5000
layer="$(own_layer "$up/lab/both@$a_amd")"
t0="$(since)"
k() { kubectl --kubeconfig "$work/kubeconfig" "$@"; }
k run both --image="docker.io/lab/both@$both" --restart=Never --command -- true >/dev/null || die "could not make the Pod"
k wait pod/both --for=jsonpath='{.status.phase}'=Succeeded --timeout=120s >/dev/null || bad "the Pod did not run: $(k get events | tail -5)"
sleep 1
echo "  the mirror's log:"; asked nm-mirror "$t0" "lab/both" | grep -oE 'GET /v2[^"]*" [0-9]+|HEAD /v2[^"]*" [0-9]+' | sed 's/^/    /'
echo "  the layer host's log:"; asked nm-blobs "$t0" "${layer#sha256:}" | sed 's/^/    /'
[[ -n "$(asked nm-mirror "$t0" "$layer")" && -n "$(asked nm-blobs "$t0" "${layer#sha256:}")" && -z "$(asked nm-upstream "$t0" "$layer")" ]] &&
  ok "a Pod that pins an index by digest gets its layers from the mirror" || bad "the layer did not come from the mirror alone"
[[ -n "$(asked nm-upstream "$t0" "manifests/$both")" ]] && ok "the index, which the mirror lacks, comes from the public registry" || bad "the index was not asked of the public registry"
[[ -n "$(asked nm-blobs "$t0" "Authorization: absent")" && -z "$(asked nm-blobs "$t0" "Authorization: present")" ]] &&
  ok "the redirected request carries no Authorization" || bad "the layer host saw the mirror's credential"
t0="$(since)"
curl -s -o /dev/null -H 'Authorization: Basic x' "http://$bl/"
sleep 1
[[ -n "$(asked nm-blobs "$t0" "Authorization: present")" ]] && ok "and that host would have shown one" || bad "the layer host does not show a credential it was sent"

falls_back absent "$absent" "an image the mirror lacks"
node_script bad http://nm-mirror:5000
falls_back wrong "$wrong" "a token the mirror answers with 401"
node_script good http://nm-expired:8000
t0="$(since)"
falls_back expired "$expired" "a token the mirror answers with 403"
[[ -n "$(asked nm-expired "$t0" "lab/expired")" ]] && ok "and the mirror was asked first" || bad "the refusing mirror was never asked"
node_script good http://nm-mirror:1
falls_back down "$down" "a mirror that does not answer"

((fails == 0)) || { echo "$fails check(s) failed"; exit 1; }
echo "node mirror rehearsal: all checks passed"
