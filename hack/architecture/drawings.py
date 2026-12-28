#!/usr/bin/env python3
"""Writes, checks and renders the drawings of docs/architecture.

    drawings.py write     write every SVG from its layout; prints what changed
    drawings.py check     read the repository and the committed SVGs, change nothing, exit 1 on any finding
    drawings.py render    write, then make each PNG and the walkthrough video whose SVG changed (needs Chrome and ffmpeg)

A layout is one file in layouts/; each box and line in it names its source (sources.py says how).
ignore.txt names, with a reason, what the repository holds and no drawing shows.
"""
import hashlib
import importlib
import json
import os
import sys

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)
import layout_check  # noqa: E402
import sources  # noqa: E402
from engine import slurp  # noqa: E402

LAYOUTS = ('a', 'b', 'c', 'd', 'e', 'f', 'g', 'h', 'i', 'j', 'k')
RENDERED = 'rendered.sha256'


def repo_root():
    return os.path.dirname(os.path.dirname(HERE))


def diagrams(only=None):
    sys.path.insert(0, os.path.join(HERE, 'layouts'))
    badges = json.loads(slurp(os.path.join(HERE, 'badges.json')))
    out = []
    for name in LAYOUTS if only is None else only:
        mod = importlib.import_module(name)
        mod.BADGES = badges
        # A to E are drawn twice from one layout: with numbers, badges and a legend, and as the drawing alone.
        out += [(name, mod.build(clean=c)) for c in (True, False)] if name in 'abcde' else [(name, mod.build())]
    return out, badges


def outputs(drawn):
    """Every file the generator writes: path under docs/architecture to its text, and the layout it comes from."""
    import walk
    out = {}
    for name, d in drawn:
        out[d.name + '.svg'] = (d.svg(), f'layouts/{name}.py')
    for path, svg in walk.stills():
        out[path] = (svg, 'layouts/a.py or walk.py')
    return out


def sha(text):
    return hashlib.sha256(text.encode()).hexdigest()


def pictures(files):
    """Each rendered file and the sha256 of the SVG text it is rendered from."""
    import walk
    out = {p[:-4] + '.png': sha(svg) for p, (svg, _) in files.items() if '/' not in p}
    out.update(walk.pictures())
    return out


def read_ignore(path):
    out, bad = {}, []
    for n, ln in enumerate(slurp(path).splitlines(), 1):
        if ln.strip() and not ln.startswith('#'):
            item, _, reason = ln.partition('\t')
            if len(reason.split()) < 3:
                bad.append(f'hack/architecture/ignore.txt:{n}: {item} has no reason after a tab')
            out[item] = n
    return out, bad


def check_sources(repo, drawn, badges):
    """Rules 1 and 2: every declared source exists and says what the drawing says."""
    out, shown = [], set()
    for _, d in drawn:
        for s in d.sources:
            at = f'{s["at"][0]}:{s["at"][1]}'
            if not s['src']:
                out.append(f'{at}: {s["what"]} names no source')
            for src in s['src']:
                shown |= repo.shown_by(src)
                wrong = repo.resolve(src)
                if wrong:
                    out.append(f'{at}: {s["what"]}: {wrong}')
    for claim, b in badges.items():
        for e in b['evidence']:
            if repo.resolve('path:' + e):
                out.append(f'hack/architecture/badges.json: {claim}: its evidence {e} does not exist')
    return sorted(set(out)), shown


def check_new(repo, shown, ignore):
    """Rule 3: whatever the repository holds is in a drawing or in the ignore list, and the ignore list holds nothing else."""
    out, inv = [], repo.inventory()
    for item, (f, line, layout) in inv.items():
        if item not in shown and item not in ignore:
            out.append(f'{f}:{line}: {item} is in no drawing; draw it in hack/architecture/layouts/{layout}, or name it with a reason in hack/architecture/ignore.txt')
    for item, n in ignore.items():
        if item not in inv:
            out.append(f'hack/architecture/ignore.txt:{n}: {item} is not in the repository any more; remove the line')
        elif item in shown:
            out.append(f'hack/architecture/ignore.txt:{n}: {item} is drawn; remove the line')
    return out


def check_files(files, docs):
    """Rule 4: the committed SVGs are what the generator writes, and each picture was rendered from its SVG."""
    out = []
    for path, (svg, layout) in files.items():
        full = os.path.join(docs, path)
        if not os.path.exists(full) or slurp(full) != svg:
            out.append(f'docs/architecture/{path} is not what hack/architecture/{layout} draws; run make architecture and commit both')
    have = {}
    if os.path.exists(os.path.join(docs, RENDERED)):
        have = dict(reversed(ln.split()) for ln in slurp(os.path.join(docs, RENDERED)).splitlines() if ln.strip())
    want = pictures(files)
    for p, h in want.items():
        if have.get(p) != h or not os.path.exists(os.path.join(docs, p)):
            out.append(f'docs/architecture/{p} was not rendered from the SVG beside it; run make architecture-render')
    for root, _, names in os.walk(docs):
        for n in names:
            p = os.path.relpath(os.path.join(root, n), docs)
            if p.endswith(('.svg', '.png', '.mp4')) and p not in files and p not in want:
                out.append(f'docs/architecture/{p} is drawn by no layout; remove it')
    return out


def check(repo, docs, ignore_path=os.path.join(HERE, 'ignore.txt'), drawn=None, badges=None):
    if drawn is None:
        drawn, badges = diagrams()
    out = [f'hack/architecture/layouts/{name}.py: {d.name}: {f}' for name, d in drawn for f in layout_check.check(d)]
    found, shown = check_sources(repo, drawn, badges)
    ignore, bad = read_ignore(ignore_path)
    out += found + bad + check_new(repo, shown, ignore) + check_files(outputs(drawn), docs)
    # Read last, because every rule above reads files.
    out += repo.problems
    return out, sum(len(d.sources) for _, d in drawn), len(ignore)


def write(docs):
    changed = []
    for path, (svg, _) in outputs(diagrams()[0]).items():
        full = os.path.join(docs, path)
        if not os.path.exists(full) or slurp(full) != svg:
            os.makedirs(os.path.dirname(full), exist_ok=True)
            with open(full, 'w', encoding='utf-8') as f:
                f.write(svg)
            changed.append(path)
    return changed


def main(argv):
    root = repo_root()
    docs = os.path.join(root, 'docs', 'architecture')
    cmd = argv[1] if len(argv) > 1 else 'check'
    if cmd == 'check':
        out, n, ign = check(sources.Repo(root), docs)
        for f in out:
            print('FAIL:', f)
        print(f'architecture drawings: {n} declared sources, {ign} ignored parts, {len(out)} finding(s)')
        return 1 if out else 0
    if cmd in ('write', 'render'):
        for p in write(docs):
            print('wrote docs/architecture/' + p)
        if cmd == 'render':
            import render
            render.run(docs, outputs(diagrams()[0]), pictures(outputs(diagrams()[0])))
        return 0
    print(__doc__)
    return 2


if __name__ == '__main__':
    sys.exit(main(sys.argv))
