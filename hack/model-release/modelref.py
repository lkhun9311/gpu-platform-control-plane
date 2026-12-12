"""Model references: a served model name, a revision, and the sha256 manifest of the files that revision stands for.

A reference is a JSON file in the repository, so a model version is reviewed and versioned the way code is.
The manifest digest names the whole file set at once, which is what a release record and an annotation can carry.
"""

import hashlib
import json
import os

SCHEMA = "model-release/v1"
REQUIRED = {"apiVersion": str, "name": str, "revision": str, "storageUri": str, "artifactRoot": str,
            "files": list, "manifestSha256": str}


class RefError(Exception):
    """A reference that cannot be read or does not have the required shape."""


def manifest_digest(files):
    """The sha256 of the file list as sorted-key compact JSON, sorted by path.

    Sorting makes the digest a property of the set, so the order a tool happened to list the files in cannot change it.
    """
    canonical = json.dumps(sorted(files, key=lambda f: f["path"]), sort_keys=True, separators=(",", ":"))
    return hashlib.sha256(canonical.encode()).hexdigest()


def sha256_file(path):
    h = hashlib.sha256()
    with open(path, "rb") as f:
        for block in iter(lambda: f.read(1 << 16), b""):
            h.update(block)
    return h.hexdigest()


def _safe_rel(path):
    # A path that leaves the artifact root would let a reference vouch for a file it does not own.
    return bool(path) and not os.path.isabs(path) and ".." not in path.replace("\\", "/").split("/")


def load(path):
    """Reads a reference and checks its shape; the files themselves are checked by verify."""
    try:
        with open(path, encoding="utf-8") as f:
            ref = json.load(f)
    except (OSError, ValueError) as e:
        raise RefError(f"{path}: {e}") from e
    if not isinstance(ref, dict):
        raise RefError(f"{path}: not a JSON object")
    for key, typ in REQUIRED.items():
        if not isinstance(ref.get(key), typ):
            raise RefError(f"{path}: {key} must be a {typ.__name__}")
    if ref["apiVersion"] != SCHEMA:
        raise RefError(f"{path}: apiVersion is {ref['apiVersion']!r}, want {SCHEMA!r}")
    if not _safe_rel(ref["artifactRoot"]):
        # An absolute root would be read, and copied from, outside the repository the reference is reviewed in.
        raise RefError(f"{path}: artifactRoot must be a relative path inside the repository, got {ref['artifactRoot']!r}")
    if not ref["files"]:
        raise RefError(f"{path}: files is empty, so the digest would name nothing")
    if "engine" in ref:
        _check_engine(path, ref)
    for entry in ref["files"]:
        if not (isinstance(entry, dict) and set(entry) == {"path", "sha256", "bytes"}
                and isinstance(entry["path"], str) and _safe_rel(entry["path"])
                and isinstance(entry["sha256"], str) and isinstance(entry["bytes"], int)):
            raise RefError(f"{path}: every file needs exactly a relative path, a sha256 and bytes, got {entry!r}")
    return ref


ENGINE_KEYS = {"profile", "modelRevision", "image", "profileArgs"}
ENGINE_PORT = 8000


def _check_engine(path, ref):
    """An engine reference names a real vLLM engine: a profile, the Hub commit, the image digest and the profile's flags.

    profileArgs is the profile's argument list as the controller renders it, so the harness can tell which revision a
    Pod runs from its arguments alone; a Go test holds every committed reference's list equal to the controller's.
    """
    e = ref["engine"]
    if not (isinstance(e, dict) and set(e) == ENGINE_KEYS):
        raise RefError(f"{path}: engine needs exactly {sorted(ENGINE_KEYS)}, got {e!r}")
    if not (isinstance(e["profile"], str) and e["profile"]):
        raise RefError(f"{path}: engine.profile must be a profile name")
    rev = e["modelRevision"]
    if not (isinstance(rev, str) and len(rev) == 40 and all(c in "0123456789abcdef" for c in rev)):
        raise RefError(f"{path}: engine.modelRevision must be a 40-character Hub commit, got {rev!r}")
    if not (isinstance(e["image"], str) and "@sha256:" in e["image"]):
        # A tag can move under a reference that claims to name one engine.
        raise RefError(f"{path}: engine.image must be pinned by digest, got {e['image']!r}")
    if not (isinstance(e["profileArgs"], list) and e["profileArgs"] and all(isinstance(x, str) for x in e["profileArgs"])):
        raise RefError(f"{path}: engine.profileArgs must be a non-empty list of strings")
    if not ref["storageUri"].startswith("hf://"):
        raise RefError(f"{path}: an engine reference serves from the Hub, so storageUri must be hf://, got {ref['storageUri']!r}")


def expected_args(ref):
    """The container arguments a Pod serving this reference runs, which is how a Pod's revision is identified.

    A stub reads its model name and storage URI; a vLLM engine gets internal/engineargs.Command's list, whose
    per-deployment flags are the port, the served name and the pinned revision.
    """
    e = ref.get("engine")
    if e is None:
        return ["--model", ref["name"], "--model-path", ref["storageUri"]]
    return ([ref["storageUri"][len("hf://"):]] + list(e["profileArgs"])
            + [f"--port={ENGINE_PORT}", f"--served-model-name={ref['name']}",
               f"--revision={e['modelRevision']}", f"--tokenizer-revision={e['modelRevision']}"])


def verify(ref, repo_root):
    """Returns the problems found, empty when every file matches and the digest names exactly these files."""
    problems = []
    root = os.path.join(repo_root, ref["artifactRoot"])
    listed = set()
    for entry in ref["files"]:
        listed.add(entry["path"])
        full = os.path.join(root, entry["path"])
        if not os.path.isfile(full):
            problems.append(f"{entry['path']}: missing under {ref['artifactRoot']}")
            continue
        size = os.path.getsize(full)
        if size != entry["bytes"]:
            problems.append(f"{entry['path']}: {size} bytes, manifest says {entry['bytes']}")
        digest = sha256_file(full)
        if digest != entry["sha256"]:
            problems.append(f"{entry['path']}: sha256 {digest}, manifest says {entry['sha256']}")
    if os.path.isdir(root):
        # A file the manifest does not list would be served without being named by the digest.
        for dirpath, _, names in os.walk(root):
            for name in names:
                rel = os.path.relpath(os.path.join(dirpath, name), root).replace(os.sep, "/")
                if rel not in listed:
                    problems.append(f"{rel}: present under {ref['artifactRoot']} but not in the manifest")
    else:
        problems.append(f"{ref['artifactRoot']}: not a directory")
    want = manifest_digest(ref["files"])
    if want != ref["manifestSha256"]:
        problems.append(f"manifestSha256 is {ref['manifestSha256']}, the files list digests to {want}")
    return problems


def make(name, revision, storage_uri, artifact_root, repo_root):
    """Builds a reference from the files now under artifact_root."""
    root = os.path.join(repo_root, artifact_root)
    files = []
    for dirpath, _, names in os.walk(root):
        for n in names:
            full = os.path.join(dirpath, n)
            rel = os.path.relpath(full, root).replace(os.sep, "/")
            files.append({"path": rel, "sha256": sha256_file(full), "bytes": os.path.getsize(full)})
    if not files:
        raise RefError(f"{artifact_root}: no files to reference")
    files.sort(key=lambda f: f["path"])
    return {"apiVersion": SCHEMA, "name": name, "revision": revision, "storageUri": storage_uri,
            "artifactRoot": artifact_root, "files": files, "manifestSha256": manifest_digest(files)}


def snapshot(ref, repo_root, dest_root):
    """Copies the files the manifest lists into dest_root under the same artifactRoot, and returns the copy's problems.

    Only listed files are copied, so the copy is verified as well as the source: a source file that changed between its
    check and the copy shows up as a mismatch here rather than being served.
    """
    src = os.path.join(repo_root, ref["artifactRoot"])
    dst = os.path.join(dest_root, ref["artifactRoot"])
    for entry in ref["files"]:
        target = os.path.join(dst, entry["path"])
        os.makedirs(os.path.dirname(target), exist_ok=True)
        with open(os.path.join(src, entry["path"]), "rb") as fin, open(target, "wb") as fout:
            for block in iter(lambda: fin.read(1 << 16), b""):
                fout.write(block)
    return verify(ref, dest_root)


def identity(ref, ref_path=None, ref_sha256=None):
    """What a record or an annotation needs to name a reference without copying its file list.

    ref_sha256 is the digest of the reference file itself, so a record names the exact bytes the run acted on even
    when the file at ref_path has changed since.
    """
    out = {"name": ref["name"], "revision": ref["revision"], "storageUri": ref["storageUri"],
           "manifestSha256": ref["manifestSha256"]}
    if ref_path is not None:
        out["path"] = ref_path
    if ref_sha256 is not None:
        out["sha256"] = ref_sha256
    return out
