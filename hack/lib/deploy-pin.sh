# shellcheck shell=bash
# Reads and writes the image pin that CI records on the deploy branch.
#
# The design is docs/superpowers/specs/2026-12-22-deploy-branch-design.md.
# hack/record-deployment.sh writes the pin; anything that needs the live digest reads it through this file.
# main and dev hold a placeholder on a .invalid host, a name reserved never to resolve, so a pin read from there is refused here.

# shellcheck disable=SC2034 # Both paths are read by the scripts that source this file.
DEPLOY_PIN_OPERATOR_FILE=config/manager/kustomization.yaml
# shellcheck disable=SC2034
DEPLOY_PIN_GATEWAY_FILE=config/gateway/kustomization.yaml
# How a build's commits are found again on the branch.
DEPLOY_RECORD_SUBJECT="chore: pin operator and gateway images built from "

# deploy_pin_valid REF: REF is <repository>@sha256:<64 hex> and is not the placeholder.
deploy_pin_valid() {
  [[ "$1" =~ ^[A-Za-z0-9][A-Za-z0-9._:/-]*@sha256:[0-9a-f]{64}$ ]] || {
    echo "'$1' is not an image reference pinned by digest" >&2
    return 1
  }
  [[ "$1" != *.invalid/* ]] || {
    echo "'$1' is the placeholder main and dev carry; the live digest is on the deploy branch" >&2
    return 1
  }
}

# deploy_pin_rewrite REF: the kustomization on stdin with its one image pinned to REF, every other byte unchanged.
#
# The lines are edited here rather than by `kustomize edit`, which reformats the file in a way that follows its version.
# A deployment must differ from its main commit in the pins alone, and a re-run must write the same bytes.
# Anything but exactly one digest line and one newName line is refused, because the pin would then be a guess.
deploy_pin_rewrite() {
  awk -v name="${1%@*}" -v digest="${1#*@}" '
    /^(- |  )digest: / { sub(/digest: .*/, "digest: " digest); digests++ }
    /^(- |  )newName: / { sub(/newName: .*/, "newName: " name); names++ }
    { print }
    END { exit !(digests == 1 && names == 1) }'
}

# deploy_pin_read: the reference the kustomization on stdin pins, refused when it is a placeholder or is not one image.
deploy_pin_read() {
  local ref
  ref="$(awk '
    /^(- |  )digest: / { digest = $NF; digests++ }
    /^(- |  )newName: / { name = $NF; names++ }
    END { if (digests != 1 || names != 1) exit 1; print name "@" digest }')" || {
    echo "the kustomization does not pin exactly one image" >&2
    return 1
  }
  deploy_pin_valid "$ref" || return 1
  printf '%s\n' "$ref"
}

# deploy_untouched MAIN TIP BASE: TIP's tree is the newest recorded build's, whoever committed TIP; 1 for no, 2 for unknown.
# The whole tree is compared, pins included, because rolling back a rebuild of one main commit changes nothing but the pins.
# Where no build is recorded yet, on a branch seeded by hand, the tree must be BASE's own.
deploy_untouched() {
  local recorded has want
  recorded="$(git log --first-parent -1 --format=%H --grep="^$DEPLOY_RECORD_SUBJECT" "$1..$2")" || return 2
  has="$(git rev-parse --verify -q "$2^{tree}")" || return 2
  want="$(git rev-parse --verify -q "${recorded:-$3}^{tree}")" || return 2
  [[ "$has" == "$want" ]]
}

# deploy_line MAIN TIP: the commits that were the deploy branch's tip, newest first, for a branch now at TIP.
# The first-parent line runs on into main below the first deployment, and nothing past that one commit was ever deployed.
# That commit is the seed, or, on a branch CI created, the main commit with placeholders the first deployment came from.
deploy_line() {
  local own below
  own="$(git rev-list --first-parent "$1..$2")" || return 1
  below="$2"
  if [[ -n "$own" ]]; then
    printf '%s\n' "$own"
    below="$(tail -1 <<<"$own")^1"
  fi
  git rev-parse --verify -q "$below^{commit}"
}

# What the two Dockerfiles build from: .dockerignore admits only these, and no test files.
DEPLOY_IMAGE_INPUTS=(Dockerfile Dockerfile.gateway .dockerignore go.mod go.sum cmd api internal ':(exclude,glob)**/*_test.go')

# deploy_pin_fill DIR REF TIP: DIR, a checkout of REF, with its placeholders replaced by the images built from REF's source.
# The images come from the newest build on the deploy branch at TIP whose source equals REF's, not from the newest build,
# because REF's manifests against another commit's binaries would test a pair that never ships.
# A checkout of an older commit carries its own digests, and those are left as they are.
deploy_pin_fill() {
  local dir="$1" ref="$2" tip="$3" file image builds build rc match=""
  grep -q '\.invalid/' "$dir/$DEPLOY_PIN_OPERATOR_FILE" "$dir/$DEPLOY_PIN_GATEWAY_FILE" || return 0
  builds="$(git log --first-parent --format=%H --grep="^$DEPLOY_RECORD_SUBJECT" "$tip")" || return 1
  for build in $builds; do
    rc=0
    git diff --quiet "$build" "$ref" -- "${DEPLOY_IMAGE_INPUTS[@]}" || rc=$?
    ((rc <= 1)) || return 1
    if ((rc == 0)); then
      match="$build"
      break
    fi
  done
  [[ -n "$match" ]] || {
    echo "no recorded build on the deploy branch has the source of $ref, so there are no images to run it with" >&2
    return 1
  }
  for file in "$DEPLOY_PIN_OPERATOR_FILE" "$DEPLOY_PIN_GATEWAY_FILE"; do
    image="$(git show "$match:$file" | deploy_pin_read)" || return 1
    deploy_pin_rewrite "$image" <"$dir/$file" >"$dir/$file.pinned" || return 1
    mv "$dir/$file.pinned" "$dir/$file" || return 1
  done
}

# deploy_pin_holds_main MAIN_REV DEPLOY_REV: whether the deployed revision's history includes MAIN_REV.
# Images are recorded about an hour after a promotion, so a cluster can run the previous build and look converged.
# Prints the answer either way and returns 0 only for yes; a history it could not read is not a yes.
# A rollback keeps the newer commit in its history while deploying the older tree, so it is a no of its own.
# The fetch is bounded because a paid cluster is billing while this runs.
deploy_pin_holds_main() {
  local main="$1" deployed="$2" rc=0
  timeout 60 git fetch -q origin "$main" "$deployed" || rc=$?
  if ((rc == 0)); then git merge-base --is-ancestor "$main" "$deployed" || rc=$?; else rc=128; fi
  if ((rc == 0)); then
    deploy_untouched "$main" "$deployed" "$deployed" || rc=$?
    if ((rc == 1)); then
      echo "it does not deploy main's $main: the newest build was rolled back or changed by hand"
      return 1
    fi
  fi
  case "$rc" in
    0) echo "its history includes main's $main" ;;
    1) echo "its history does NOT include main's $main: an earlier revision runs, because CI has not recorded that commit's images or Argo CD has not read it yet" ;;
    *) echo "could not tell whether it includes main's $main: the history was not readable" ;;
  esac
  return "$rc"
}

# deploy_launch_gate HEAD: origin's deploy branch deploys main's tip and runs HEAD's images and CRDs, or the reason not.
# A paid study calls it before it buys anything, from the checkout it launches.
# Argo CD deploys the operator, the gateway and the CRDs from deploy, which CI moves only once a main commit's images
# exist, so a launch soon after a promotion would otherwise buy cards for a cluster running the build before.
# Image inputs and CRDs are compared rather than commits, so a launch from a documentation commit above main still passes.
# The deployed CRD must carry spec.routing, which every routing and pool study sets, and which their runners could
# otherwise only read from the cluster after the cards were billing.
# Given HEAD, the working tree must match it there too, because the session builds the harness from the tree, not the commit.
deploy_launch_gate() {
  local head="$1" main deploy why rc=0 crd=config/crd/bases/platform.lkhun9311.github.io_inferencedeployments.yaml
  head="$(git rev-parse --verify -q "$head^{commit}")" || {
    echo "the launching commit '$1' is not in this checkout"
    return 1
  }
  if [[ "$1" == HEAD ]]; then
    # go build also compiles an untracked file in a package's directory, so untracked files count as changes.
    why="$(git status --porcelain --untracked-files=all -- "${DEPLOY_IMAGE_INPUTS[@]}" config/crd 2>&1)" || rc=2
    ((rc == 2)) || [[ -z "$why" ]] || rc=1
    ((rc == 0)) || {
      ((rc == 1)) && echo "the checkout has uncommitted changes to the images' source or CRDs, which the harness would be built from" ||
        echo "could not compare the working tree with HEAD"
      return 1
    }
  fi
  why="$(timeout 60 git ls-remote --heads origin main deploy 2>&1)" || {
    echo "could not read origin's main and deploy: ${why:0:200}"
    return 1
  }
  main="$(awk '$2 == "refs/heads/main" { print $1 }' <<<"$why")"
  deploy="$(awk '$2 == "refs/heads/deploy" { print $1 }' <<<"$why")"
  [[ -n "$main" ]] || {
    echo "origin has no main branch"
    return 1
  }
  [[ -n "$deploy" ]] || {
    echo "origin has no deploy branch, so Argo CD has no images to run; promote to main and let CI record a deployment first"
    return 1
  }
  # This fetches the advertised tip, which every read of the branch below needs, since ls-remote names it without its objects.
  why="$(deploy_pin_holds_main "$main" "$deploy" 2>&1)" || {
    echo "the deploy branch at $deploy: $why"
    return 1
  }
  # A deploy branch seeded at main holds main and matches its source, yet pins the .invalid placeholders.
  # Argo CD would then pull no image at all, so the branch's own two pins must be digests.
  local file
  for file in "$DEPLOY_PIN_OPERATOR_FILE" "$DEPLOY_PIN_GATEWAY_FILE"; do
    why="$(git show "$deploy:$file" 2>&1 | deploy_pin_read 2>&1)" || {
      echo "the deploy branch at $deploy pins no deployable image in $file: ${why:0:200}"
      return 1
    }
  done
  git diff --quiet "$deploy" "$head" -- "${DEPLOY_IMAGE_INPUTS[@]}" config/crd || rc=$?
  ((rc <= 1)) || {
    echo "could not compare the deploy branch with $head"
    return 1
  }
  ((rc == 0)) || {
    echo "the deploy branch's images and CRDs are not built from this checkout's source ($head); launch from what main deployed"
    return 1
  }
  git show "$deploy:$crd" 2>/dev/null | python3 -c '
import sys, yaml
props = yaml.safe_load(sys.stdin)["spec"]["versions"][0]["schema"]["openAPIV3Schema"]["properties"]["spec"]["properties"]
sys.exit(0 if "routing" in props else 1)' || {
    echo "the InferenceDeployment CRD on the deploy branch at $deploy has no spec.routing, or could not be read"
    return 1
  }
  echo "the deploy branch at $deploy deploys main's $main and runs this checkout's images and CRDs"
}

# deploy_still_at SHA: origin's deploy branch still points at SHA, the commit deploy_launch_gate passed, or the reason not.
# The gate runs before the cluster is built, and Argo CD follows the branch rather than that commit, so a promotion or a
# rollback recorded while the cluster comes up would have the cards measure a build nobody checked.
# A session calls this just before each GPU purchase and refuses when the branch moved or could not be read.
deploy_still_at() {
  local out now
  out="$(timeout 60 git ls-remote --heads origin deploy 2>&1)" || {
    echo "could not read origin's deploy branch: ${out:0:200}"
    return 1
  }
  now="$(awk '$2 == "refs/heads/deploy" { print $1 }' <<<"$out")"
  [[ "$now" == "$1" ]] || {
    echo "the deploy branch moved from $1 to ${now:-nothing} after the launch gate passed; launch again so the gate reads it"
    return 1
  }
  echo "the deploy branch still points at $1, the commit the launch gate passed"
}

# deploy_cluster_runs SHA: the cluster on stdin runs SHA, the deploy commit the launch gate passed, or the reason not.
# stdin is Argo CD's Applications as JSON, a line `---`, and the Pods of gpu-platform-control-plane-system as JSON.
# deploy_still_at says what Argo CD should run; this says what it runs, and the session's GitOps baseline only warns
# about the difference, because a rollback it reports is a state the rehearsals and the free studies may run on.
# The CRDs', the operator's and the gateway's Applications must be Synced and Healthy at SHA itself.
# Every operator and gateway Pod that has not ended must run the digest SHA pins, Ready or not, because a Pod of the
# previous build still serves until it is gone; at least one of each must be Ready.
deploy_cluster_runs() {
  local sha="$1" operator gateway
  operator="$(git show "$sha:$DEPLOY_PIN_OPERATOR_FILE" 2>&1 | deploy_pin_read 2>&1)" || {
    echo "the deploy commit $sha pins no operator image: ${operator:0:200}"
    return 1
  }
  gateway="$(git show "$sha:$DEPLOY_PIN_GATEWAY_FILE" 2>&1 | deploy_pin_read 2>&1)" || {
    echo "the deploy commit $sha pins no gateway image: ${gateway:0:200}"
    return 1
  }
  python3 -c '
import json, sys
sha, operator, gateway = sys.argv[1:4]
text = sys.stdin.read()
try:
    apps_text, pods_text = text.split("\n---\n", 1)
    apps, pods = json.loads(apps_text)["items"], json.loads(pods_text)["items"]
except (ValueError, KeyError, TypeError):
    sys.exit("could not read the Applications and the Pods: " + " ".join(text.split())[:300])
reasons = []
by_name = {a.get("metadata", {}).get("name"): a.get("status") or {} for a in apps}
for name in ("gpu-platform-crds", "gpu-platform-operator", "gpu-platform-gateway"):
    if name not in by_name:
        reasons.append(name + " is absent")
        continue
    st = by_name[name]
    sync = (st.get("sync") or {}).get("status") or "unknown"
    health = (st.get("health") or {}).get("status") or "unknown"
    rev = (st.get("sync") or {}).get("revision") or "no revision"
    if (sync, health, rev) != ("Synced", "Healthy", sha):
        reasons.append(f"{name} is {sync}/{health} at {rev}, not Synced/Healthy at {sha}")
for container, key, value, ref in (("manager", "control-plane", "controller-manager", operator),
                                   ("gateway", "app.kubernetes.io/component", "gateway", gateway)):
    digest = "@" + ref.split("@", 1)[1]
    ready = 0
    for p in pods:
        if (p.get("metadata", {}).get("labels") or {}).get(key) != value:
            continue
        st = p.get("status") or {}
        if st.get("phase") in ("Succeeded", "Failed"):
            continue
        name = p["metadata"].get("name", "?")
        image = next((c.get("imageID") or "" for c in st.get("containerStatuses") or [] if c.get("name") == container), "")
        if not image.endswith(digest):
            shown = image or "no started %s container" % container
            reasons.append(f"{name} runs {shown}, not {ref}")
        elif any(c.get("type") == "Ready" and c.get("status") == "True" for c in st.get("conditions") or []):
            ready += 1
    if not ready:
        reasons.append(f"no Ready {container} container runs {ref}")
if reasons:
    sys.exit("; ".join(reasons))
print(f"Argo CD has the CRDs, the operator and the gateway Synced and Healthy at {sha}, and the cluster runs the images {sha} pins")
' "$sha" "$operator" "$gateway" 2>&1
}
