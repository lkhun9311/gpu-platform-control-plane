# Overlays the sglang package at the pinned commit onto the image's editable checkout, inside the container.
# The image (nightly-dev, built from 291fbfcc) installs /sgl-workspace/sglang/python editable, so replacing the package files there is the whole install.
# Every tracked file of the pinned tree is copied, a .py file the pinned tree does not have is removed, and anything else the image built is kept and listed.
# Usage: python3 overlay.py SRC_PKG DST_PKG EXPECTED_TREE_SHA256 EXPECTED_FILE_COUNT REPORT
import hashlib
import os
import shutil
import sys


def files(root):
    out = []
    for d, dirs, names in os.walk(root):
        dirs[:] = [x for x in dirs if x != "__pycache__"]
        for n in names:
            p = os.path.join(d, n)
            # Regular files only, as `find -type f` counts them; the tree's few symlinks point inside it and are left as the image has them.
            if os.path.isfile(p) and not os.path.islink(p):
                out.append(os.path.relpath(p, root))
    return sorted(out)


def sha(path):
    h = hashlib.sha256()
    with open(path, "rb") as f:
        for chunk in iter(lambda: f.read(1 << 20), b""):
            h.update(chunk)
    return h.hexdigest()


def tree_sha(root, rels, prefix):
    # The same aggregate as `find sglang -type f | LC_ALL=C sort | xargs sha256sum | sha256sum` run from the parent of the package.
    lines = "".join(f"{sha(os.path.join(root, r))}  {prefix}/{r}\n" for r in sorted(rels, key=lambda r: f"{prefix}/{r}".encode()))
    return hashlib.sha256(lines.encode()).hexdigest()


def main():
    src, dst, want_sha, want_n, report = sys.argv[1:6]
    src_files = files(src)
    if tree_sha(src, src_files, "sglang") != want_sha or len(src_files) != int(want_n):
        print(f"REFUSED: the fetched tree is {tree_sha(src, src_files, 'sglang')} with {len(src_files)} files, not {want_sha} with {want_n}")
        return 3
    dst_before = files(dst)
    src_set = set(src_files)
    removed, kept = [], []
    for r in dst_before:
        if r in src_set:
            continue
        if r.endswith(".py") and os.path.basename(r) != "_version.py":
            os.remove(os.path.join(dst, r))
            removed.append(r)
        else:
            kept.append(r)
    changed = 0
    for r in src_files:
        s, d = os.path.join(src, r), os.path.join(dst, r)
        if os.path.exists(d) and sha(d) == sha(s):
            continue
        os.makedirs(os.path.dirname(d), exist_ok=True)
        shutil.copyfile(s, d)
        changed += 1
    for d, dirs, _ in os.walk(dst):
        if "__pycache__" in dirs:
            shutil.rmtree(os.path.join(d, "__pycache__"))
            dirs.remove("__pycache__")
    got = tree_sha(dst, src_files, "sglang")
    with open(report, "w") as f:
        f.write(f"tree_sha256={got}\nfiles={len(src_files)}\nimage_files_before={len(dst_before)}\nchanged_or_added={changed}\n")
        f.write(f"removed_py={len(removed)}\nkept_untracked={len(kept)}\n")
        for r in removed:
            f.write(f"removed {r}\n")
        for r in kept:
            f.write(f"kept {r} {sha(os.path.join(dst, r))}\n")
    if got != want_sha:
        print(f"REFUSED: after the overlay the tracked files hash to {got}, not {want_sha}")
        return 3
    print(f"overlay ok: {changed} files changed or added, {len(removed)} .py removed, {len(kept)} untracked kept")
    return 0


if __name__ == "__main__":
    sys.exit(main())
