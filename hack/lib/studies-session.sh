# shellcheck shell=bash
# Variables shared with the session that sources this look unused to single-file analysis.
# shellcheck disable=SC2034
# STUDY=kindstudies of hack/eks-gitops-session.sh: the studies that have run only on kind, repeated on EKS (issue 1158).
# Registration: docs/superpowers/specs/2026-12-28-kind-studies-eks-registration.md
#
# The session holds only the calls; what they do is here, so that hack/test/check-studies-session.sh can run it against stubs.
# It uses the session's die, log, ok, bad and kc, its lease and kill switch, and the STUDY=e2e functions that clear Argo CD's
# copies and account for the volumes.
#
#   STUDIES_CONFIRM   2xt3.large-ondemand or 2xt3.large-spot: SESSION_CONFIRM says that money may be spent, and this says on what
#   STUDIES_COST_CAP  lowers the registered ceiling of the session's bounded cost, and never raises it
#
# The studies run in the order of STUDIES_BUILT, and each is three functions:
#   study_<issue>_seconds   prints the seconds its run may take, from the study's own registry
#   study_<issue>_run DIR DEADLINE   runs it, and leaves every file of evidence under DIR
#   study_<issue>_namespaces         prints the namespaces it makes, whose claims are its volumes
# A study is cleared before the next one starts, whether it passed, failed or was stopped.
#
# 1136, 1132 and 1150 are to follow in that order, because 1150 takes a node away.
# They need two GPU nodes, so the first of them also brings the purchase: the price, quota, deadline and lease steps of
# wrong_run in hack/lib/wrong-session.sh, a release of the nodes on every path, and GPU lines in studies_cost.
# None joins before its own kind run has a result on dev.
STUDIES_BUILT=(1145)
STUDIES_LATER=(1136 1132 1150)

# STUDIES_CONFIRM names how the nodes are bought.
# With Spot nothing is built when an hour of one costs more than its On-Demand price of $0.104 in any zone.
# Either kind can lose a node, and Spot does so more often, so the runner records the nodes at both ends of a cell and a cell whose nodes changed is no result.
STUDIES_MAX_SPOT=0.104
# The control plane, two t3.large at that ceiling and the NAT gateway: 0.10 + 2 x 0.104 + 0.059 dollars an hour.
STUDIES_CLUSTER_HOUR=0.367
# The NAT gateway's public address, two 20 GB node disks, and claims of 43 GB counted for the whole session, at $0.0912 a
# GB-month of 730 hours: 0.005 + 0.005 + 0.0054.
STUDIES_EXTRA_HOUR=0.0154
# Through the NAT gateway at $0.059 a GB: what the cluster, Argo CD and the baseline pull, and Kueue, Postgres and Redis.
# An estimate with no measurement behind it, 2 GB above the 4 GB the wrong-answers study allows for the same images.
STUDIES_NAT_GB=6
STUDIES_CAP=3
STUDIES_TYPE=t3.large
STUDIES_NODES=2
# An hour for the build, the baseline and the destroy, as the other studies allow.
STUDIES_BASE_S=3600
# The driver, the class, and one volume made, bound and deleted.
STUDIES_STORAGE_S=480
# The waits of e2e_clear_gitops: the root 120, the applications 600, two namespaces 300 and Kueue's CRDs 300, and its calls.
STUDIES_CLEAR_S=1500
# After each study: a cut runner's end 60, its namespaces 300, its volumes 300, Kueue and the operator 600.
STUDIES_RELEASE_S=1260
# The last look at the namespaces and volumes, which waits only when something is still there.
STUDIES_LAST_S=600
# The stack before the first cell took 450 s on kind without its image builds; here the nodes pull every image and three
# databases and ledgers wait for a volume.
STUDY_1145_SETUP_S=2400
STUDIES_SC=studies-gp3
STUDIES_PROBE_NS=studies-probe
# What a rehearsal vouches for: everything the images are built from, everything that is applied, and every script.
# The module files, the ignore file and the Makefile are in it because the image builds read all four.
STUDIES_SOURCE_PATHS=(cmd internal api config services Dockerfile Dockerfile.gateway Dockerfile.benchharness hack go.mod go.sum .dockerignore Makefile)
# shellcheck source=hack/lib/argocd-children.sh
. "$(dirname "${BASH_SOURCE[0]}")/argocd-children.sh"
# The remote whose branches the session's Argo CD deploys.
STUDIES_SEED_REMOTE=origin
# Where hack/meter-replicas/rehearse-eks-path.sh leaves its records, which are committed.
STUDIES_REHEARSALS=results/kind-studies-eks-rehearsal

study_1145_seconds() {
  local limits
  limits="$(python3 -B hack/meter-replicas/score.py --limits --target eks 2>&1)" || { echo "${limits:0:200}"; return 1; }
  awk -v setup="$STUDY_1145_SETUP_S" 'NF != 2 || $2 !~ /^[0-9]+$/ { bad = 1 } { s += $2 } END { if (bad || !NR) exit 1; print setup + s }' <<<"$limits"
}
study_1145_namespaces() { echo gpu-platform-control-plane-system control-api billing load-ns billing-e2e-client; }
study_1145_run() {
  # exec, so the time limit's signal reaches the runner itself, which then still scores what it has.
  exec env -u CELLS -u KEEP CONTEXT="$CLUSTER" IMAGES_ENV="$STUDIES_DIR/images.env" DEADLINE="$2" OUT="$1/run" \
    bash "$STUDIES_SRC/hack/meter-replicas/run-eks.sh"
}

# studies_source_id: one digest of the rehearsed paths as HEAD holds them, or why there is none.
# It names the content and not the commit, so the commit that adds a rehearsal's record does not undo the rehearsal.
studies_source_id() {
  local trees
  trees="$(git ls-tree HEAD -- "${STUDIES_SOURCE_PATHS[@]}" 2>&1)" || { echo "could not read the trees of HEAD: ${trees:0:200}"; return 1; }
  [[ -n "$trees" ]] || { echo "HEAD holds none of the rehearsed paths"; return 1; }
  sha256sum <<<"$trees" | cut -d' ' -f1
}

# studies_seed_apps COMMIT DIR: one line for each Application that COMMIT's config/argocd declares, rendered from a copy in DIR.
# It is rendered because Argo CD renders it: a file that the kustomization does not list declares nothing.
# The fields are its name, a file in DIR that holds it alone, cascade or orphan, automated or manual, the branch and the path
# it deploys from this repository, its namespace, whether Argo CD makes that namespace, and how it applies what it deploys.
# The last is "server-side" when the rehearsal does the same thing, else what it cannot do, and a digest of the whole
# Application.
# An Application deploys from this repository only when its repoURL and the remote's configured URL name the same one, so a
# fork or a chart repository with a similar name does not count.
# A field that nobody has taught the rehearsal, such as images set in the Application, counts as what it cannot do.
# An orphan has no cascade finalizer, so what it deployed stays on the cluster when the Application is deleted.
# Three things that the rehearsal cannot reproduce are refused: an object of another kind, which the root would deploy by
# itself; a cascade finalizer that names how it deletes, because the session waits for and strips only the plain one; and
# automation that is written down and switched off, because the runbook would wait for that Application to sync.
# A fourth is an Application that says itself how the root applies it: a hook can be gone before the runbook looks for it.
studies_seed_apps() {
  local url
  url="$(git config --get "remote.$STUDIES_SEED_REMOTE.url")" || { echo "the remote $STUDIES_SEED_REMOTE has no URL" >&2; return 1; }
  mkdir -p "$2/apps" && git archive -o "$2/argocd.tar" "$1" config/argocd && tar -x -f "$2/argocd.tar" -C "$2" || return 1
  kubectl kustomize "$2/config/argocd" >"$2/argocd.yaml" || return 1
  python3 -I - "$2/argocd.yaml" "$2/apps" "$url" <<'EOF'
import hashlib, json, os, re, sys, yaml


def repository(url):
    """What a repository's URL names, whichever way it is written: https, ssh, or git@host:path."""
    url = re.sub(r"^[a-z][a-z0-9+.-]*://", "", url.strip())
    url = re.sub(r"^[^/@]*@", "", url)
    host, _, path = re.sub(r"^([^/:]+):(?!\d+/)", r"\1/", url).partition("/")
    return host.lower() + "/" + re.sub(r"(\.git)?/*$", "", path)


# The options that the rehearsal reproduces, or that change nothing about the objects a first sync leaves.
plain = {"CreateNamespace=true", "ServerSideApply=true", "RespectIgnoreDifferences=true", "Prune=false", "Replace=false"}
known = {"project", "source", "destination", "syncPolicy", "ignoreDifferences", "revisionHistoryLimit"}
rendered = {"repoURL", "targetRevision", "path"}
cascade = "resources-finalizer.argocd.argoproj.io"
docs = [d for d in yaml.safe_load_all(open(sys.argv[1])) if d]
for doc in docs:
    what = f"{doc.get('kind')} {(doc.get('metadata') or {}).get('name')}"
    if doc.get("kind") != "Application":
        sys.exit(f"the root deploys {what} by itself, which the rehearsal does not reproduce")
    for a in doc["metadata"].get("annotations") or {}:
        if re.match(r"(argocd\.argoproj\.io|helm\.sh)/(sync-options|hook)", a):
            sys.exit(f"{what} has the annotation {a}, which the rehearsal does not reproduce")
    for f in doc["metadata"].get("finalizers") or []:
        if f.startswith(cascade) and f != cascade:
            sys.exit(f"{what} has the finalizer {f}, and the session knows only {cascade}")
    if (((doc["spec"].get("syncPolicy") or {}).get("automated") or {}).get("enabled")) is False:
        sys.exit(f"{what} has its automated sync switched off, and the runbook would wait for it; leave the block out")
for doc in sorted(docs, key=lambda d: d["metadata"]["name"]):
    spec, meta = doc["spec"], doc["metadata"]
    path = os.path.join(sys.argv[2], meta["name"] + ".yaml")
    with open(path, "x") as f:
        yaml.safe_dump(doc, f)
    source = spec.get("source") or {}
    own = repository(source.get("repoURL", "")) == repository(sys.argv[3]) and source.get("path")
    sync = spec.get("syncPolicy") or {}
    options = sync.get("syncOptions") or []
    other = sorted(spec.keys() - known) + ["source." + k for k in sorted(source.keys() - rendered)]
    how = ",".join(other) or ("client-side" if "ServerSideApply=true" not in options else ",".join(sorted(set(options) - plain)) or "server-side")
    print("\t".join([
        meta["name"], path,
        "cascade" if cascade in (meta.get("finalizers") or []) else "orphan",
        "automated" if sync.get("automated") is not None else "manual",
        source.get("targetRevision", "-") if own else "-", source.get("path", "-") if own else "-",
        (spec.get("destination") or {}).get("namespace", "-"),
        "makes-namespace" if "CreateNamespace=true" in options else "-",
        how + ":" + hashlib.sha256(json.dumps(doc, sort_keys=True).encode()).hexdigest()[:16]]))
EOF
}

# studies_live_revisions FILE: the root and each automated Application that leaves what it deployed, with the commit that the
# cluster holds of it, or why that is not known.
# Synced means that what is on the cluster is what the commit renders, so any other state is a refusal.
# FILE gets the live Applications, so what is compared later is what these commits were read from.
studies_live_revisions() {
  local apps
  apps="$(kc -n argocd get applications -o json 2>&1)" || { echo "could not read the live Applications: ${apps:0:200}"; return 1; }
  printf '%s\n' "$apps" >"$1" || { echo "could not keep the live Applications"; return 1; }
  jq -er '[.items[] | select(.metadata.name == "gpu-platform-root" or .spec.syncPolicy.automated != null
      and ((.metadata.finalizers // []) | index("resources-finalizer.argocd.argoproj.io") | not))]
    | if length == 0 then error("there is no Application") else .[] end
    | if .status.sync.status == "Synced" and ((.status.sync.revision // "") | test("^[0-9a-f]{40}$")) then [.metadata.name, .status.sync.revision] | @tsv
      else error(.metadata.name + " is " + (.status.sync.status // "without a state") + " at " + (.status.sync.revision // "no commit")) end' <<<"$apps" 2>&1 ||
    { echo "what the live Applications hold is not one commit each"; return 1; }
}

# studies_live_as_declared FILE DIR: nothing when the live Applications in FILE are the ones declared in DIR, or what differs.
# The commit alone says what a path renders, and not that the live Application still deploys that path, from that
# repository, by itself and in that way.
# A live one that nothing declares is refused as well, because what it deployed was in no rehearsal.
# A field that is empty means the same as one that is left out, and Argo CD leaves such fields out when it writes one back.
# An automated block is an exception, because an empty one turns the automation on and one that says false turns it off.
# The source is another: an empty block there chooses the tool that renders the path.
# An annotation that changes how the root applies or deletes an Application is compared too, and Argo CD's own notes are not.
studies_live_as_declared() {
  python3 -I - "$1" "$2" <<'EOF'
import json, os, re, sys, yaml


def lean(value, key=""):
    if isinstance(value, dict):
        kept = {k: lean(v, k) for k, v in value.items()}
        return {k: v for k, v in kept.items() if v not in ({}, [], "", None, False) or (k == "automated" and v == {}) or (k == "enabled" and v is False)}
    if isinstance(value, list):
        items = [lean(v) for v in value]
        return sorted(items) if key == "syncOptions" else items
    return value


def held(app):
    """What decides which objects the Application leaves, and whether they stay when it is deleted."""
    meta, spec = app.get("metadata") or {}, app.get("spec") or {}
    says = {k: v for k, v in (meta.get("annotations") or {}).items() if re.match(r"(argocd\.argoproj\.io|helm\.sh)/(sync-options|hook)", k)}
    return {"spec": {**lean(spec), "source": spec.get("source")}, "finalizers": sorted(meta.get("finalizers") or []), "annotations": says}


live = {a["metadata"]["name"]: a for a in json.load(open(sys.argv[1]))["items"]}
declared = {}
for name in os.listdir(sys.argv[2]):
    doc = yaml.safe_load(open(os.path.join(sys.argv[2], name)))
    declared[doc["metadata"]["name"]] = doc
wrong = [f"{n} is not declared" for n in sorted(live.keys() - declared.keys())]
wrong += [f"{n} is not there" for n in sorted(declared.keys() - live.keys())]
for n in sorted(live.keys() & declared.keys()):
    a, b = held(live[n]), held(declared[n])
    fields = sorted(k for k in a["spec"].keys() | b["spec"].keys() if a["spec"].get(k) != b["spec"].get(k))
    fields += [k for k in ("finalizers", "annotations") if a[k] != b[k]]
    if fields:
        wrong.append(f"{n} differs in {', '.join(fields)}")
if wrong:
    print("; ".join(wrong))
    sys.exit(1)
EOF
}

# studies_seed_lines DIR [fetch|live]: what studies_seed_id digests, one line for each Application and one for what each
# automated orphan deployed, or one line that says why it could not be read.
# DIR/revs gets each branch that was read and the commit it was read at, so a caller can seed from exactly those.
# With live each commit is the one that the cluster holds, and not where the branches are.
# A fetch names where the branch lands, because a clone that follows one branch would otherwise fetch another without
# moving what this reads.
studies_seed_lines() {
  local tmp="$1" fetch="${2:-}" remote="$STUDIES_SEED_REMOTE" root apps name file cascade automated rev path ns makes how sha render why
  local -A at live
  if [[ "$fetch" == live ]]; then
    why="$(studies_live_revisions "$tmp/live.json")" || { echo "${why//$'\n'/; }"; return 1; }
    while IFS=$'\t' read -r name sha; do
      live[$name]="$sha"
      git cat-file -e "$sha^{commit}" 2>/dev/null || why="$(git fetch -q "$remote" "$sha" 2>&1)" || { echo "could not fetch $sha from $remote: ${why:0:200}"; return 1; }
    done <<<"$why"
  fi
  if [[ "$fetch" == fetch ]]; then
    why="$(git fetch -q "$remote" "+refs/heads/main:refs/remotes/$remote/main" 2>&1)" || { echo "could not fetch main from $remote: ${why:0:200}"; return 1; }
  fi
  root="${live[gpu-platform-root]:-}"
  [[ "$fetch" != live || -n "$root" ]] || { echo "there is no live gpu-platform-root"; return 1; }
  [[ -n "$root" ]] || root="$(git rev-parse --verify -q "refs/remotes/$remote/main^{commit}")" || { echo "there is no $remote/main to read the Applications from"; return 1; }
  at[main]="$root"
  printf 'main\t%s\n' "$root" >"$tmp/revs" || { echo "could not note the commit of $remote/main"; return 1; }
  apps="$(studies_seed_apps "$root" "$tmp/root" 2>&1)" || { echo "could not read the Applications of $remote/main: ${apps:0:200}"; return 1; }
  [[ -n "$apps" ]] || { echo "$remote/main declares no Application"; return 1; }
  if [[ "$fetch" == live ]]; then
    why="$(studies_live_as_declared "$tmp/live.json" "$tmp/root/apps" 2>&1)" || { echo "the live Applications are not the ones that the commit of the root declares: ${why//$'\n'/; }"; return 1; }
  fi
  why="$(cut -f1 <<<"$apps" | grep -cx gpu-platform-root)"
  [[ "$why" == 1 ]] || { echo "$remote/main declares $why Applications named gpu-platform-root, and the runbook starts from one"; return 1; }
  # The runbook waits for the Applications that this commit's files name, so one that main does not declare never comes.
  # They are read from the directory, as the runbook reads them, because a file that git ignores is there too.
  why="$(comm -3 <(argocd_children config/argocd) <(cut -f1 <<<"$apps" | grep -v '^gpu-platform-root$' | sort -u) | tr -d '\t' | paste -sd' ')"
  [[ -z "$why" ]] || { echo "the files of config/argocd here and what $remote/main declares differ in these Applications, and the runbook waits for those in the files: $why"; return 1; }
  while IFS=$'\t' read -r name file cascade automated rev path ns makes how; do
    printf 'application\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n' "$name" "$cascade" "$automated" "$rev" "$path" "$ns" "$makes" "$how"
    # A root that does not sync by itself leaves an older set of Applications in place, and looks like one that is done.
    if [[ "$name" == gpu-platform-root && "$automated" != automated ]]; then
      echo "$name does not sync by itself, so what it declares need not be what is deployed"
      return 1
    fi
    # The root's own source decides which Applications there are, so it has to be what was rendered above.
    if [[ "$name" == gpu-platform-root ]] && [[ "$rev" != main || "$path" != config/argocd || "$how" == *source* ]]; then
      echo "$name does not deploy config/argocd of main as it is, so its Applications are not the ones that were read"
      return 1
    fi
    # The runbook applies this commit's own copy of the root, and Argo CD then replaces it with main's.
    # Were they not the same, the first sync would follow a root that was not read here.
    if [[ "$name" == gpu-platform-root ]]; then
      [[ -f config/argocd/root.yaml ]] || { echo "there is no config/argocd/root.yaml here, which the runbook applies"; return 1; }
      python3 -I -c 'import sys, yaml; a, b = (yaml.safe_load(open(p)) for p in sys.argv[1:]); sys.exit(a != b)' config/argocd/root.yaml "$file" ||
        { echo "config/argocd/root.yaml here is not the $name of $remote/main, so the session would start from another root"; return 1; }
    fi
    [[ "$cascade" == orphan && "$automated" == automated ]] || continue
    [[ "$rev" != - ]] || { echo "$name leaves what it deployed and does not deploy a path of this repository, which the rehearsal does not reproduce"; return 1; }
    # The rehearsal applies on the server's side, so what Argo CD applies in another way it has not rehearsed.
    [[ "$how" == server-side:* ]] || { echo "$name is applied in a way the rehearsal does not reproduce (${how%:*}); teach hack/meter-replicas/rehearse-eks-path.sh to seed it so"; return 1; }
    if [[ "$fetch" == live ]]; then
      [[ -n "${live[$name]:-}" ]] || { echo "$name is declared, and the live one is not an automated Application that leaves what it deployed"; return 1; }
      at[$rev]="${live[$name]}"
    fi
    # Each branch is read once, so the digest and the rehearsal's seed are of one commit even when the branch moves meanwhile.
    if [[ -z "${at[$rev]:-}" ]]; then
      if [[ "$fetch" == fetch ]]; then
        why="$(git fetch -q "$remote" "+refs/heads/$rev:refs/remotes/$remote/$rev" 2>&1)" || { echo "could not fetch the branch $rev from $remote: ${why:0:200}"; return 1; }
      fi
      at[$rev]="$(git rev-parse --verify -q "refs/remotes/$remote/$rev^{commit}")" || { echo "$name deploys $rev, and there is no $remote/$rev"; return 1; }
      printf '%s\t%s\n' "$rev" "${at[$rev]}" >>"$tmp/revs" || { echo "could not note the commit of $remote/$rev"; return 1; }
    fi
    sha="${at[$rev]}"
    [[ "$path" == config/* ]] || { echo "$name deploys $path, which is not under config"; return 1; }
    if [[ ! -d "$tmp/$sha" ]]; then
      mkdir -p "$tmp/$sha" && git archive -o "$tmp/$sha.tar" "$sha" config && tar -x -f "$tmp/$sha.tar" -C "$tmp/$sha" ||
        { echo "could not read config of $sha"; return 1; }
    fi
    render="$(kubectl kustomize "$tmp/$sha/$path" 2>&1)" || { echo "could not render $path of $rev: ${render:0:200}"; return 1; }
    # Argo CD reads these from each object, over what the Application says, and the rehearsal applies every object alike.
    # A sync wave is left alone: it orders the objects and does not change what is there afterwards.
    why="$(grep -oE '^ +"?(argocd\.argoproj\.io|helm\.sh)/(sync-options|hook)[a-z-]*"?:.*' <<<"$render" | sort -u | head -n 3 | tr -s ' ' | paste -sd';')"
    [[ -z "$why" ]] || { echo "$name deploys objects that say themselves how Argo CD applies them, which the rehearsal does not reproduce:$why"; return 1; }
    printf 'deployed\t%s\t%s\n' "$name" "$(sha256sum <<<"$render" | cut -d' ' -f1)"
  done <<<"$apps"
}

# studies_seed_id [fetch|live [FILE]]: one digest of what Argo CD leaves on the cluster when a study starts, or why there is none.
# It covers the Applications that the main branch declares and the manifests of every automated orphan, rendered from the
# branch that it names.
# With fetch the branches are read from the remote first, because Argo CD deploys what the remote holds now and not what
# this clone last saw.
# With live they are read at the commits that the cluster holds.
# FILE gets the commit of each branch that the digest was read from.
studies_seed_id() {
  local tmp lines rc=0
  tmp="$(mktemp -d)" || { echo "no temporary directory"; return 1; }
  lines="$(studies_seed_lines "$tmp" "${1:-}")" || rc=1
  if ((rc == 0)) && [[ -n "${2:-}" ]]; then
    cp "$tmp/revs" "$2" || { rc=1; lines="could not write the commits that were read to $2"; }
  fi
  rm -rf "$tmp"
  # A failure's reason is its last line; the lines before it are what was read until then.
  ((rc == 0)) || { echo "${lines##*$'\n'}"; return 1; }
  sha256sum <<<"$lines" | cut -d' ' -f1
}

# studies_pack_cells DIR: every study's raw per-cell files under DIR become one cells.tar.xz beside its verdict.
# A rehearsal's ten cells hold about 38 MB of ledgers and watches, which nobody opens and a public repository keeps for good.
# The verdicts, the logs and the tables stay plain files, and the seal that is written afterwards covers the archive.
# The directory goes only after the archive lists every file of it, so a pack that was cut loses nothing.
studies_pack_cells() {
  local run want got
  for run in "$1"/studies/*/run; do
    [[ -d "$run/cells" ]] || continue
    want="$(cd "$run" && find cells -type f | LC_ALL=C sort)" || { echo "could not list the cells of $run"; return 1; }
    tar -C "$run" -c cells | xz -6 >"$run/cells.tar.xz" || { echo "could not pack the cells of $run"; return 1; }
    got="$(set -o pipefail; xz -dc "$run/cells.tar.xz" | tar -t | grep -v '/$' | LC_ALL=C sort)" || { echo "the archive of $run cannot be read back"; return 1; }
    [[ "$want" == "$got" ]] || { echo "the archive of $run does not hold every file of its cells"; return 1; }
    rm -rf "$run/cells" || { echo "could not remove the packed cells of $run"; return 1; }
  done
}

# studies_record_judged DIR: every study of a rehearsal's record holds its cells, the scorer's table and a verdict of PASS.
# The seal alone cannot say this: a record sealed without a verdict names every file that it still has.
# The studies are the ones that are built, so a record of fewer studies than a session would run does not count.
studies_record_judged() {
  local s run
  for s in "${STUDIES_BUILT[@]}"; do
    run="$1/studies/$s/run"
    [[ -s "$run/cells.tar.xz" && -s "$run/verdict.txt" ]] || return 1
    [[ "$(jq -r '.verdict' "$run/verdict.json" 2>/dev/null)" == PASS ]] || return 1
  done
}

# studies_rehearsed [live]: the committed record of a rehearsal that passed for this source and from this handover, or why there is none.
# The paid run of 2026-12-29 ended at an apply that no rehearsal had met, because none started from what Argo CD leaves.
# What Argo CD leaves comes from other branches, so a record counts only while those still deploy what it started from.
# A record counts only as it was sealed, so one that was edited to say PASS does not.
# The seal has to name every file of the record, the archive of the cells among them, and every file is read.
# With live, what Argo CD leaves is what the cluster holds now.
studies_rehearsed() {
  local id seed rec dir seen="" stale=""
  id="$(studies_source_id)" || { echo "$id"; return 1; }
  seed="$(studies_seed_id "${1:-fetch}")" || { echo "what Argo CD would leave could not be read: $seed"; return 1; }
  for rec in "$STUDIES_REHEARSALS"/*/rehearsal.txt; do
    [[ -e "$rec" ]] || continue
    grep -qxF -- "source=$id" "$rec" || continue
    dir="${rec%/*}"
    seen="$dir"
    grep -qxF -- "result=PASS" "$rec" || continue
    git ls-files --error-unmatch -- "$rec" "$dir/SHA256SUMS" >/dev/null 2>&1 || continue
    [[ "$(cut -c67- "$dir/SHA256SUMS" | LC_ALL=C sort)" == "$(cd "$dir" && find . -type f ! -path ./SHA256SUMS | LC_ALL=C sort)" ]] || continue
    (cd "$dir" && sha256sum --quiet -c SHA256SUMS) >/dev/null 2>&1 || continue
    studies_record_judged "$dir" || continue
    grep -qxF -- "seed=$seed" "$rec" || { stale="$dir"; continue; }
    echo "the rehearsal in $dir passed for this source ($id) and from what Argo CD leaves now ($seed)"
    return 0
  done
  if [[ -n "$stale" ]]; then
    echo "$stale passed for this source, and what Argo CD leaves has changed since ($seed now); run hack/meter-replicas/rehearse-eks-path.sh again and commit its record"
  else
    echo "no committed rehearsal passed for this source ($id)${seen:+; $seen is of this source and did not pass, is not committed or is not as it was sealed}; run hack/meter-replicas/rehearse-eks-path.sh on this commit and commit its record"
  fi
  return 1
}

# studies_still_rehearsed [live]: studies_rehearsed again, for the branches can move while images build and a cluster starts.
# It asks three times, because one fetch that fails is not a reason to give up a cluster that is paid for.
studies_still_rehearsed() {
  local why="" try
  for try in 1 2 3; do
    why="$(studies_rehearsed "${1:-fetch}")" && { echo "$why"; return 0; }
    [[ "$why" == *"could not be read: could not "* ]] || break
    ((try == 3)) || sleep 10
  done
  echo "$why"
  return 1
}

# studies_below VALUE CEILING: a plain positive number no greater than CEILING.
studies_below() { awk -v p="$1" -v c="$2" 'BEGIN { exit !(p ~ /^[0-9]+(\.[0-9]+)?$/ && p + 0 > 0 && p + 0 <= c + 0) }'; }

# studies_settings: the time every step may take, added up from the steps' own limits.
studies_settings() {
  local s one
  STUDIES_RUN_S=$((STUDIES_STORAGE_S + STUDIES_CLEAR_S + STUDIES_LAST_S))
  for s in "${STUDIES_BUILT[@]}"; do
    one="$("study_${s}_seconds")" || one="failed: $one"
    [[ "$one" =~ ^[1-9][0-9]*$ ]] || { echo "could not read how long study $s may take: ${one:0:200}"; return 1; }
    STUDIES_RUN_S=$((STUDIES_RUN_S + one + STUDIES_RELEASE_S))
  done
  STUDIES_MIN_TTL=$(((STUDIES_BASE_S + STUDIES_RUN_S + 59) / 60))
}

# studies_cost MINUTES: the dollars of a session whose cluster stands for so long, rounded up in its last digit and never down, because a cap is compared with it.
studies_cost() {
  awk -v m="$1" -v h="$STUDIES_CLUSTER_HOUR" -v x="$STUDIES_EXTRA_HOUR" -v gb="$STUDIES_NAT_GB" 'BEGIN {
    c = ((h + x) * m / 60 + gb * 0.059) * 1000000; up = int(c); if (c - up > 0.000001) up++; printf "%.6f\n", up / 1000000 }'
}

# studies_gates: everything that can refuse before the cluster is built; it ends the session through die.
studies_gates() {
  local why v t total repos r
  # Asked here as well as in the session, so that no other script can reach a purchase by sourcing this file.
  [[ "${SESSION_CONFIRM:-}" == "yes" ]] || die "SESSION_CONFIRM=yes is required; this spends money"
  why="$(studies_settings)" || die "STUDY=kindstudies: $why"
  # Called again in this shell, because the substitution above kept what it set.
  studies_settings
  case "${STUDIES_CONFIRM:-}" in
    "${STUDIES_NODES}x$STUDIES_TYPE-ondemand") STUDIES_CAPACITY=ON_DEMAND ;;
    "${STUDIES_NODES}x$STUDIES_TYPE-spot") STUDIES_CAPACITY=SPOT ;;
    *) die "STUDY=kindstudies needs STUDIES_CONFIRM=${STUDIES_NODES}x$STUDIES_TYPE-ondemand or -spot, which names the two nodes it pays for; it is '${STUDIES_CONFIRM:-}'" ;;
  esac
  [[ -z "${STUDIES:-}" ]] ||
    die "STUDY=kindstudies runs ${STUDIES_BUILT[*]} and reads no STUDIES; ${STUDIES_LATER[*]} are not built, and each needs a kind result on dev first"
  [[ -z "${SERVE:-}${TRAIN:-}" ]] || die "STUDY=kindstudies buys no GPU and clears what Argo CD deployed; it does not combine with SERVE or TRAIN"
  # The runbook applies the root of REPO, and everything below reads this commit's.
  [[ -z "${REPO:-}" ]] || die "STUDY=kindstudies refuses REPO: the runbook would apply the root of $REPO, which was not rehearsed"
  [[ "${KEEP_UP:-}" != yes ]] || die "STUDY=kindstudies refuses KEEP_UP=yes: a cluster left up is one a later session would find"
  for v in CELLS METER_CELLS METER_LIMITS AFTER_SETUP; do
    [[ -z "${!v:-}" ]] || die "STUDY=kindstudies refuses $v: it belongs to the kind rehearsal, not to a paid run"
  done
  STUDIES_COST_CAP="${STUDIES_COST_CAP:-$STUDIES_CAP}"
  studies_below "$STUDIES_COST_CAP" "$STUDIES_CAP" || die "STUDY=kindstudies registered a cap of \$$STUDIES_CAP; STUDIES_COST_CAP='$STUDIES_COST_CAP' is not a lower one"
  ((TTL_MINUTES >= STUDIES_MIN_TTL)) || die "STUDY=kindstudies needs TTL_MINUTES of at least $STUDIES_MIN_TTL for its waits; it is $TTL_MINUTES"
  total="$(studies_cost $((TTL_MINUTES + KILL_DESTROY_MINUTES)))"
  studies_below "$total" "$STUDIES_COST_CAP" ||
    die "STUDY=kindstudies: every deadline reached costs \$$total, above the cap of \$$STUDIES_COST_CAP; lower TTL_MINUTES"
  log "STUDY=kindstudies: ${STUDIES_BUILT[*]} on $STUDIES_NODES x $STUDIES_TYPE ($STUDIES_CAPACITY) and no GPU; bounded cost \$$(printf '%.4f' "$total"), cap \$$STUDIES_COST_CAP"
  for t in python3 git timeout gh java docker jq openssl make; do
    command -v "$t" >/dev/null 2>&1 || die "STUDY=kindstudies needs $t"
  done
  # The runner reads and writes YAML with it, half an hour after the cluster has started to bill.
  python3 -I -c 'import yaml' 2>/dev/null || die "STUDY=kindstudies needs PyYAML for python3"
  STUDIES_DIR="$EXDIR/studies"
  STUDIES_SRC="$STUDIES_DIR/source"
  [[ ! -e "$STUDIES_DIR" ]] || die "STUDY=kindstudies needs an EXDIR without an earlier attempt: $STUDIES_DIR exists"
  why="$(git status --porcelain -- . 2>&1)" || die "STUDY=kindstudies could not read the tree: ${why:0:200}"
  [[ -z "$why" ]] || die "STUDY=kindstudies: the working tree has uncommitted changes, and the studies run only a commit"
  # Free, so it is asked before the credential and the registry are.
  why="$(studies_rehearsed)" || die "STUDY=kindstudies: $why"
  log "STUDY=kindstudies: $why"
  # shellcheck source=hack/lib/restart-session.sh
  . hack/lib/restart-session.sh || die "could not source hack/lib/restart-session.sh"
  why="$(restart_credential_refusal $((TTL_MINUTES + KILL_DESTROY_MINUTES)))" || die "STUDY=kindstudies: $why"
  log "$why"
  CREDENTIAL_PIN=yes
  repos="$(aws ecr describe-repositories --region "$REGION" --repository-names "${E2E_REPOS[@]}" --query 'repositories[].repositoryName' --output text 2>&1)" ||
    die "STUDY=kindstudies could not read its ECR repositories (${E2E_REPOS[*]}): ${repos:0:200}"
  for r in "${E2E_REPOS[@]}"; do
    grep -qw -- "$r" <<<"$repos" || die "STUDY=kindstudies: ECR repository $r is missing"
  done
  if [[ "$STUDIES_CAPACITY" == SPOT ]]; then
    # shellcheck source=hack/lib/train-session.sh
    . hack/lib/train-session.sh || die "could not source hack/lib/train-session.sh"
    why="$(train_spot_price_gate "$REGION" "$STUDIES_TYPE" "$STUDIES_MAX_SPOT")" || die "STUDY=kindstudies: $why"
    log "$why"
  fi
  # The two nodes are in one zone (infra/aws/cluster/eks.tf), so a volume can follow a Pod from one to the other.
  # Passed to every apply and destroy of the cluster root, the watchdog's included.
  TF_TRAIN_VARS="-var=cpu_node_count=$STUDIES_NODES -var=node_instance_type=$STUDIES_TYPE -var=cpu_capacity_type=$STUDIES_CAPACITY"
  log "terraform variables for every apply and destroy: $TF_TRAIN_VARS"
}

# studies_prepare: the pinned source and its images, before the cluster exists, because a build that fails then costs nothing.
studies_prepare() {
  local registry="$LAB_ACCOUNT.dkr.ecr.$REGION.amazonaws.com" head tag log="$STUDIES_DIR/images.log" image
  mkdir -p "$STUDIES_DIR" || return 1
  head="$(git rev-parse HEAD)" || { echo "could not read HEAD"; return 1; }
  # A clone and not an archive, because the runner asks git which commit it is and whether it was changed.
  if ! git clone -q --shared --no-checkout "$PWD" "$STUDIES_SRC" >>"$log" 2>&1 || ! git -C "$STUDIES_SRC" checkout -q --detach "$head" >>"$log" 2>&1; then
    echo "could not stage the source of $head"
    return 1
  fi
  aws ecr get-login-password --region "$REGION" 2>>"$log" | docker login --username AWS --password-stdin "$registry" >>"$log" 2>&1 ||
    { echo "docker could not log in to the registry"; return 1; }
  (cd "$STUDIES_SRC" && TARGET=eks IMAGE_PREFIX="$registry/gpu-platform-e2e" timeout -k 30 2400 bash hack/eks-integration/images.sh "$STUDIES_DIR/images.env") >>"$log" 2>&1 ||
    { echo "the images were not built or pushed: $(tail -n 1 "$log" | cut -c1-200)"; return 1; }
  # The tags are immutable, so a second preparation of one commit needs a tag of its own.
  tag="studies-${head:0:12}-$(date -u +%Y%m%dT%H%M%SZ)"
  image="$registry/gpu-platform-e2e/controller:$tag"
  if ! timeout -k 30 1200 docker build --platform linux/amd64 -t "$image" -f "$STUDIES_SRC/Dockerfile" "$STUDIES_SRC" >>"$log" 2>&1 ||
    ! timeout -k 30 600 docker push "$image" >>"$log" 2>&1; then
    echo "the operator's image was not built or pushed"
    return 1
  fi
  echo "CONTROLLER_IMAGE=$image" >>"$STUDIES_DIR/images.env" || { echo "could not record the operator's image"; return 1; }
  echo "the images of $head are in the registry"
}

# studies_default_class: the one default StorageClass's name when a claim that names none can use it, or why not.
# It must delete its volumes, because a class that retains them would leave a bill that no namespace shows.
studies_default_class() {
  kc get storageclass -o json 2>&1 | python3 -c '
import json, sys
text = sys.stdin.read()
try:
    items = json.loads(text)["items"]
except (ValueError, KeyError):
    sys.exit(print("the storage classes could not be read: " + text[:200]) or 1)
marked = [c for c in items if c["metadata"].get("annotations", {}).get("storageclass.kubernetes.io/is-default-class") == "true"]
if not marked:
    sys.exit(print("no default StorageClass") or 3)
if len(marked) > 1:
    sys.exit(print("%d default StorageClasses" % len(marked)) or 1)
c = marked[0]
wrong = [k for k, v in (("provisioner", "ebs.csi.aws.com"), ("volumeBindingMode", "WaitForFirstConsumer"), ("reclaimPolicy", "Delete")) if c.get(k) != v]
print(c["metadata"]["name"] if not wrong else "the default StorageClass %s has another %s" % (c["metadata"]["name"], ", ".join(wrong)))
sys.exit(1 if wrong else 0)'
}

# studies_nodes_fit: two Ready nodes in one zone, each with the EBS driver, or why a volume could not follow a Pod.
studies_nodes_fit() {
  local nodes drivers
  nodes="$(kc get nodes -o json 2>&1)" || { echo "the nodes could not be read: ${nodes:0:200}"; return 1; }
  drivers="$(kc get csinodes -o json 2>&1)" || { echo "the nodes' storage drivers could not be read: ${drivers:0:200}"; return 1; }
  python3 -c '
import json, sys
nodes, drivers = json.loads(sys.argv[1])["items"], json.loads(sys.argv[2])["items"]
has = {d["metadata"]["name"] for d in drivers if any(x["name"] == "ebs.csi.aws.com" for x in d["spec"].get("drivers") or [])}
zones = {}
for n in nodes:
    ready = any(c["type"] == "Ready" and c["status"] == "True" for c in n["status"]["conditions"])
    if ready and not n["spec"].get("unschedulable") and n["metadata"]["name"] in has:
        zones.setdefault(n["metadata"]["labels"].get("topology.kubernetes.io/zone"), []).append(n)
best = max(zones.values(), key=len, default=[])
print("%d Ready nodes with the EBS driver share a zone" % len(best))
sys.exit(0 if len(best) >= 2 else 1)' "$nodes" "$drivers" 2>&1
}

# studies_note_volumes: every EBS volume that a PersistentVolume of this cluster names now, added to two records.
# owned.tsv holds the volume and its PersistentVolume, and only it may justify a deletion.
# volumes.txt.raw is what the teardown waits for, and the shared scan adds volumes to it by their namespace alone.
studies_note_volumes() {
  local pvs rows
  if pvs="$(kc get pv -o json 2>>"$STUDIES_DIR/clear.log")" &&
    rows="$(jq -r '.items[] | select(.spec.csi.driver == "ebs.csi.aws.com") | [.spec.csi.volumeHandle, .metadata.name] | @tsv' <<<"$pvs" 2>>"$STUDIES_DIR/clear.log")"; then
    printf '%s\n' "$rows" >>"$STUDIES_DIR/owned.tsv"
    cut -f1 <<<"$rows" >>"$STUDIES_DIR/volumes.txt.raw"
  else
    log "kindstudies: the cluster's volumes could not be read; one that is on no earlier record is never deleted by the sweep"
  fi
}

# studies_driver_id: the cluster ID that the running EBS driver writes on its volumes, or nothing when it writes none.
# The driver's `ebs.csi.aws.com/cluster` tag is `true` in every cluster and tells none apart.
# It writes `kubernetes.io/cluster/<id>` only when --k8s-tag-cluster-id is set.
# The flag takes its value after an equals sign or as the next word.
# An ID that is given twice or comes from a variable is not known here, and that is an error and not the same as none.
# infra/aws/cluster/eks.tf does not set it and the add-on's own default is not in this repository, so the driver is asked.
studies_driver_id() {
  local driver
  driver="$(kc -n kube-system get deployment ebs-csi-controller -o json 2>>"$STUDIES_DIR/clear.log")" || return 1
  jq -er '[.spec.template.spec.containers[] | select(.name == "ebs-plugin")] | if length == 1 then .[0] else error("no ebs-plugin") end |
    [(.command // [])[], (.args // [])[]] as $words |
    [range($words | length) as $i | $words[$i] | if startswith("--k8s-tag-cluster-id=") then sub("^[^=]*="; "")
      elif . == "--k8s-tag-cluster-id" then $words[$i + 1] // error("no ID after its flag") else empty end] |
    if length > 1 or any(.[]; startswith("-") or contains("$(")) then error("no single ID") else .[0] // "" end' <<<"$driver" 2>>"$STUDIES_DIR/clear.log"
}

# studies_storage: the cluster can give a claim a volume, shown with one, before a minute is spent on a stack that needs six.
# The cluster declares no default class: the GitOps one is not marked, and it leaves with its Application.
studies_storage() {
  local why rc=0 phase="" end
  # Kept before the first claim, because the sweep needs it once no cluster is left to ask.
  why="$(studies_driver_id)" || { echo "the EBS driver's settings could not be read, so its volumes could not be told from another cluster's"; return 1; }
  # An empty file says that the driver writes no ID, so one that was cut short must not take this name.
  { printf '%s\n' "$why" >"$STUDIES_DIR/cluster-id.part" && mv "$STUDIES_DIR/cluster-id.part" "$STUDIES_DIR/cluster-id"; } 2>>"$STUDIES_DIR/clear.log" ||
    { echo "the EBS driver's cluster ID could not be written down, so its volumes could not be told from another cluster's"; return 1; }
  why="$(studies_nodes_fit)" || { echo "$why, and two are needed"; return 1; }
  log "kindstudies: $why" >&2
  why="$(studies_default_class)" || rc=$?
  if ((rc == 3)); then
    cat <<EOF | kc apply -f - >>"$STUDIES_DIR/clear.log" 2>&1 || { echo "the default StorageClass $STUDIES_SC was not created"; return 1; }
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: $STUDIES_SC
  annotations: {storageclass.kubernetes.io/is-default-class: "true"}
provisioner: ebs.csi.aws.com
volumeBindingMode: WaitForFirstConsumer
reclaimPolicy: Delete
parameters: {type: gp3, encrypted: "true"}
EOF
    why="$(studies_default_class)" || { echo "$why after $STUDIES_SC was created"; return 1; }
  elif ((rc != 0)); then
    echo "$why"
    return 1
  fi
  # A driver whose role cannot create a volume looks healthy until the first claim, so one claim is made here.
  cat <<EOF | kc apply -f - >>"$STUDIES_DIR/clear.log" 2>&1 || { echo "the probe's claim was not created"; return 1; }
apiVersion: v1
kind: Namespace
metadata: {name: $STUDIES_PROBE_NS}
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata: {name: probe, namespace: $STUDIES_PROBE_NS}
spec: {accessModes: [ReadWriteOnce], resources: {requests: {storage: 1Gi}}}
---
apiVersion: v1
kind: Pod
metadata: {name: probe, namespace: $STUDIES_PROBE_NS}
spec:
  restartPolicy: Never
  containers: [{name: probe, image: "busybox:1.37.0", command: [sh, -c, "echo ok >/v/ok && sync && cat /v/ok"], volumeMounts: [{name: v, mountPath: /v}]}]
  volumes: [{name: v, persistentVolumeClaim: {claimName: probe}}]
EOF
  end=$(($(date +%s) + 240))
  while (($(date +%s) < end)); do
    phase="$(kc -n "$STUDIES_PROBE_NS" get pod probe -o jsonpath='{.status.phase}' 2>>"$STUDIES_DIR/clear.log")" || phase=""
    [[ "$phase" == Succeeded || "$phase" == Failed ]] && break
    sleep 5
  done
  studies_note_volumes >&2
  kc -n "$STUDIES_PROBE_NS" describe pvc,pod >"$STUDIES_DIR/probe.txt" 2>&1 || true
  kc delete namespace "$STUDIES_PROBE_NS" --ignore-not-found --wait=false >>"$STUDIES_DIR/clear.log" 2>&1 || true
  [[ "$phase" == Succeeded ]] || { echo "a claim got no volume a Pod could write to within 240 s (the Pod is '${phase:-not there}')"; return 1; }
  echo "a claim that names no class got a volume from $why, and a Pod wrote to it"
}

# studies_volumes_gone LABEL NS...: the namespaces are deleted, and every volume of their claims is shown to be gone; 1 when either stays.
studies_volumes_gone() {
  local label="$1" expect=expected left=0 list
  shift
  studies_note_volumes
  # A volume that a study deleted on purpose is on the study's own list and on no claim any more.
  # One that did not reach the list would not be looked for, so a list that could not be joined is not a clean result.
  for list in "$STUDIES_DIR"/*/run/volumes.tsv; do
    [[ ! -e "$list" ]] || cat "$list" >>"$STUDIES_DIR/owned.tsv" 2>>"$STUDIES_DIR/clear.log" || { bad "$label: $list could not be read, so a volume on it may be left"; left=1; }
  done
  if [[ -e "$STUDIES_DIR/owned.tsv" ]] && ! cut -f1 "$STUDIES_DIR/owned.tsv" >>"$STUDIES_DIR/volumes.txt.raw" 2>>"$STUDIES_DIR/clear.log"; then
    bad "$label: the record of this cluster's volumes could not be read, so a volume on it may be left"
    left=1
  fi
  kc delete namespace "$@" --ignore-not-found --wait=false >>"$STUDIES_DIR/clear.log" 2>&1 || true
  e2e_wait 300 kc get namespace "$@" --ignore-not-found -o name || { bad "$label: a namespace it made is still there after 300 s"; left=1; }
  # A study stopped before its first claim has no volume to show, and the CSI tag scan then has to come back empty.
  grep -q '^vol-' "$STUDIES_DIR/volumes.txt.raw" 2>/dev/null || expect=not-expected
  # The volumes are looked at either way, because they are what costs money after the cluster.
  release_claim_volumes "$label" "$STUDIES_DIR" "$STUDIES_STARTED" "$expect" "$@" || left=1
  return $left
}

# studies_start ISSUE DIR BUDGET: the study's runner within BUDGET seconds, with what it says in DIR/console.log; its status.
# The kind rehearsal starts the study through this too, so that it rehearses the call a paid session makes.
studies_start() {
  local s="$1" dir="$2" budget="$3"
  CLUSTER="$CLUSTER" STUDIES_DIR="$STUDIES_DIR" STUDIES_SRC="$STUDIES_SRC" timeout --signal=TERM --kill-after=60 "$budget" bash -c "$(declare -f "study_${s}_run"); study_${s}_run \"\$@\"" - "$dir" $(($(date +%s) + budget)) \
    >"$dir/console.log" 2>&1
}

# studies_one ISSUE: one study within its own time, its evidence sealed, and its stack and volumes gone; 1 when the next
# study would meet what this one left.
studies_one() {
  local s="$1" dir="$STUDIES_DIR/$1" budget rc=0 left sums
  local -a ns
  budget="$("study_${s}_seconds")" || { bad "study $s: $budget"; return 1; }
  left=$((KILL_AT - $(date +%s)))
  if ((left < budget + STUDIES_RELEASE_S)); then
    bad "study $s is not started: the kill switch fires in $left s, and it needs $budget s and $STUDIES_RELEASE_S to be cleared"
    return 1
  fi
  mkdir -p "$dir"
  log "study $s: at most $budget s"
  studies_start "$s" "$dir" "$budget" || rc=$?
  case $rc in
    0) ok "study $s: PASS; $(grep -c ': holds:' "$dir/run/verdict.txt" 2>/dev/null || true) predictions held" ;;
    1) bad "study $s: FAIL; see $dir/run/verdict.txt" ;;
    124 | 137) bad "study $s: stopped at its $budget s; what it had written is kept" ;;
    *) bad "study $s: NO RESULT (exit $rc: $(tail -n 1 "$dir/console.log" | cut -c1-200)); what it had written is kept" ;;
  esac
  # Written before the stack goes and before another study runs, so nothing after this line can change it unseen.
  # The cells' own seals are named too, so only the study's is left out.
  if ! sums="$(set -o pipefail; cd "$dir" && find . -type f ! -path ./SHA256SUMS -print0 | sort -z | xargs -0 sha256sum)" ||
    ! printf '%s\n' "$sums" 2>>"$STUDIES_DIR/clear.log" >"$dir/SHA256SUMS"; then
    bad "study $s: its evidence could not be sealed"
  fi
  read -ra ns <<<"$("study_${s}_namespaces")"
  studies_volumes_gone "study $s" "${ns[@]}" || return 1
  clear_kueue_and_operator "$STUDIES_DIR/clear.log" || { bad "study $s: its Kueue or operator did not clear"; return 1; }
}

# studies_run: the storage check, the handover from Argo CD and then each study; the caller goes on to the teardown
# whatever this returns.
# It runs as a condition, which switches errexit off inside it, so every step's status is read by hand.
studies_run() {
  local why s
  STUDIES_STARTED="$(date -u +%Y-%m-%dT%H:%M:%S)"
  why="$(studies_storage)" || { bad "kindstudies: $why; nothing is measured"; return 1; }
  ok "kindstudies: $why"
  # What Argo CD deployed is about to be handed over, and only a handover from what was rehearsed is one that is known.
  # So the cluster itself is asked: a branch can have moved and come back since.
  why="$(studies_still_rehearsed live)" || { bad "kindstudies: $why; nothing is measured"; return 1; }
  e2e_clear_gitops || { bad "kindstudies: Argo CD's applications or the GitOps Kueue did not clear; nothing is measured"; return 1; }
  ok "kindstudies: what Argo CD deployed is gone, and the studies install their own"
  for s in "${STUDIES_BUILT[@]}"; do
    # A study without a result does not stop the next one, and a cluster that still holds its stack does.
    studies_one "$s" || { bad "kindstudies: no study runs after $s, because the cluster is not clear for it"; return 1; }
  done
}

# studies_release: every namespace the studies may have made and every volume behind them, on every way out.
# It says again what studies_one has shown when nothing went wrong, and does the work when something did.
studies_release() {
  local s
  local -a ns=("$STUDIES_PROBE_NS") one
  [[ -z "${STUDIES_RELEASED:-}" && -n "${STUDIES_STARTED:-}" ]] || return 0
  STUDIES_RELEASED=1
  for s in "${STUDIES_BUILT[@]}"; do
    read -ra one <<<"$("study_${s}_namespaces")"
    ns+=("${one[@]}")
  done
  studies_volumes_gone kindstudies "${ns[@]}" || return 1
  kc delete storageclass "$STUDIES_SC" --ignore-not-found >>"$STUDIES_DIR/clear.log" 2>&1 || true
}

# studies_sweep: after the cluster is destroyed, deletes the claims' volumes that outlived it.
# The driver that would have deleted them went with the cluster, and they are in no terraform state.
# Another cluster of the account may have namespaces of the same names, so a volume is deleted only on proof:
#   its ID and its PersistentVolume's name are on the record made from this cluster while it was up,
#   the volume itself carries that PersistentVolume's name, which holds the claim's UID,
#   and it carries the cluster's tag when the running driver said that it writes one.
# Any other volume of these namespaces is named for a person, and never deleted.
studies_sweep() {
  local s found rows v since state pv tag id why="" left="" foreign=""
  local -a ns=("$STUDIES_PROBE_NS") one
  [[ -n "${STUDIES_STARTED:-}" ]] || return 0
  for s in "${STUDIES_BUILT[@]}"; do
    read -ra one <<<"$("study_${s}_namespaces")"
    ns+=("${one[@]}")
  done
  id="$(cat "$STUDIES_DIR/cluster-id" 2>&1)" || why="the note of the driver's tag could not be read (${id:0:200})"
  # The note is one line even when the driver writes no tag, so an empty file is one that was cut and not that answer.
  [[ -n "$why" || "$(wc -l <"$STUDIES_DIR/cluster-id")" == 1 ]] || why="the note of the driver's tag is not whole"
  [[ -n "$why" ]] || rows="$(cat "$STUDIES_DIR/owned.tsv" 2>&1)" || why="the record of this cluster's volumes could not be read (${rows:0:200})"
  if ! found="$(aws ec2 describe-volumes --region "$REGION" --filters "Name=tag:kubernetes.io/created-for/pvc/namespace,Values=$(IFS=,; echo "${ns[*]}")" \
    --output json 2>&1)" ||
    ! found="$(jq -r --arg tag "kubernetes.io/cluster/$id" '.Volumes[] | ((.Tags // []) | from_entries) as $t |
      [.VolumeId, .CreateTime, .State, $t.CSIVolumeName // "-", $t[$tag] // "-"] | @tsv' <<<"$found" 2>&1)"; then
    bad "kindstudies: the volumes left by the claims could not be listed, and nothing was deleted: ${found:0:200}"
    return 1
  fi
  while read -r v since state pv tag; do
    [[ -n "$v" ]] || continue
    if [[ -n "$why" ]] || ! grep -qxF -- "$v"$'\t'"$pv" <<<"$rows" || [[ -n "$id" && "$tag" != owned ]]; then
      # What is older than this session cannot be its own, and what is newer may be one that the record missed.
      if [[ "$since" < "$STUDIES_STARTED" ]]; then log "kindstudies: left $v alone, which is older than this session"; else foreign="$foreign $v ($state, made $since)"; fi
      continue
    fi
    # A volume whose node was just terminated is let go a moment later, so its state is asked again.
    for _ in 1 2 3 4 5 6; do
      if [[ "$state" == available ]]; then
        aws ec2 delete-volume --region "$REGION" --volume-id "$v" >>"$STUDIES_DIR/clear.log" 2>&1 || true
      fi
      state="$(e2e_volume_state "$v")"
      [[ "$state" == deleted ]] && break
      sleep 5
    done
    if [[ "$state" == deleted ]]; then log "kindstudies: deleted $v, which the cluster had left"; else left="$left $v (${state:-unreadable})"; fi
  done <<<"$found"
  [[ -z "$why" ]] || bad "kindstudies: NOTHING was deleted, because $why"
  [[ -z "$left" ]] || bad "kindstudies: these volumes of the claims are still there:$left"
  [[ -z "$foreign" ]] || bad "kindstudies: these volumes are not proven to be this session's and were not deleted; look at each and delete it by hand if it is:$foreign"
  [[ -z "$why$left$foreign" ]] || return 1
  ok "kindstudies: no volume of the studies' claims is left"
}
