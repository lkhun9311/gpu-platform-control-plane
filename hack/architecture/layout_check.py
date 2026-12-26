"""Layout rules for one drawing: nothing overlaps, every line meets its boxes, and no label claims a measurement."""
import re

# A digit may appear only inside a name of configuration, never as a result.
NAMES_WITH_DIGITS = [r'g5\.xlarge', r'g4dn\.12xlarge', r't3\.large', r'A10G', r'ap-northeast-2', r'\bS3\b', r'IMDSv2', r'AL2023', r'\bgp3\b', r'Xid 79', r'\bx3\b', r'\bEC2\b', r'/v1/', r'\bv1\b']
PORT = r'\b(TCP|UDP|HTTP|HTTPS|NFS) \d+(, \d+| to \d+)*\b|(?<= )/\d\d$'
FORBIDDEN = [r'zero[- ]downtime', r'no downtime', r'uninterrupted', r'never lost', r'lossless', r'guarantee', r'always available', r'100 ?%', r'exactly[- ]once', r'five nines', r'\bproduction\b']


def rect(o):
    return (o['x'], o['y'], o['x'] + o['w'], o['y'] + o['h'])


def inter(a, b, pad=0.0):
    return a[0] < b[2] - pad and b[0] < a[2] - pad and a[1] < b[3] - pad and b[1] < a[3] - pad


def inside(a, b):
    return a[0] >= b[0] and a[2] <= b[2] and a[1] >= b[1] and a[3] <= b[3]


def seg_hits(p, q, b):
    (x1, y1), (x2, y2) = p, q
    if y1 == y2:
        lo, hi = sorted((x1, x2))
        return b[1] < y1 < b[3] and lo < b[2] and hi > b[0]
    lo, hi = sorted((y1, y2))
    return b[0] < x1 < b[2] and lo < b[3] and hi > b[1]


def segs(e):
    return list(zip(e['pts'], e['pts'][1:]))


def check(d):
    out = []
    F = out.append
    groups = {g['id']: g for g in d.groups}
    nodes = {n['id']: n for n in d.nodes}
    for kind, items in (('frame', d.groups), ('box', d.nodes), ('line', d.edges)):
        ids = [i['id'] for i in items]
        for i in sorted({i for i in ids if ids.count(i) > 1}):
            F(f'{kind} id {i} is used twice')

    # Text stays on the canvas, inside its frame, off every border, and off every other thing.
    for t in d.texts:
        b, s = t['box'], t['s']
        if b[0] < 4 or b[1] < 4 or b[2] > d.w - 4 or b[3] > d.h - 4:
            F(f'text outside the canvas: "{s}"')
        g = groups.get(t['owner']) if isinstance(t['owner'], str) else None
        if g and not t['plate']:
            r = rect(g)
            if not (b[0] >= r[0] + 2 and b[2] <= r[2] - 2 and b[1] >= r[1] + 1 and b[3] <= r[3] - 2):
                F(f'text overflows frame {g["id"]}: "{s}"')
        if not t['plate']:
            for g in d.groups:
                if inter(b, rect(g)) and not inside(b, rect(g)):
                    F(f'text crosses the border of {g["id"]}: "{s}"')
    for i, a in enumerate(d.texts):
        for b in d.texts[i + 1:]:
            if inter(a['box'], b['box'], 0.6):
                F(f'text overlaps text: "{a["s"]}" / "{b["s"]}"')
    things = [('icon ' + n['id'], rect(n)) for n in d.nodes] + [(f'{m["kind"]} {m.get("n", m.get("claim", m.get("owner", "")))}', rect(m)) for m in d.marks]
    for t in d.texts:
        b = t['box']
        for name, r in things:
            if inter(b, r, 0.5):
                F(f'text overlaps {name}: "{t["s"]}"')
        for e in d.edges:
            if any(seg_hits(p, q, (b[0] - 2, b[1] - 1, b[2] + 2, b[3] + 1)) for p, q in segs(e)):
                F(f'line {e["id"]} runs through text "{t["s"]}"')

    # Icons and marks against each other and against frame borders.
    allb = [(n['id'], rect(n), 'icon') for n in d.nodes] + [(m['kind'] + str(m.get('n', m.get('claim', ''))), rect(m), m['kind']) for m in d.marks]
    for i, a in enumerate(allb):
        for b in allb[i + 1:]:
            if inter(a[1], b[1], 6 if 'step' in (a[2], b[2]) else 0.5):
                F(f'overlap: {a[0]} / {b[0]}')
    for n in d.nodes:
        for g in d.groups:
            if not n['plate'] and inter(rect(n), rect(g)) and not inside(rect(n), rect(g)):
                F(f'icon {n["id"]} crosses the border of {g["id"]}')
    for g in d.groups:
        if g['parent'] and not inside(rect(g), rect(groups[g['parent']])):
            F(f'frame {g["id"]} leaves its parent {g["parent"]}')

    # Lines are orthogonal, bend little, meet what they name, and pass through nothing.
    for e in d.edges:
        p = e['pts']
        if any(a[0] != b[0] and a[1] != b[1] for a, b in segs(e)):
            F(f'line {e["id"]} has a diagonal segment')
        if len(p) - 2 > d.max_bends:
            F(f'line {e["id"]} has {len(p) - 2} bends')
        for end, pt, nxt in (('start', p[0], p[1]), ('end', p[-1], p[-2])):
            ref = e[end]
            if ref in nodes:
                o, r = nodes[ref], rect(nodes[ref])
                if pt[1] == nxt[1]:
                    ok = min(abs(pt[0] - r[0]), abs(pt[0] - r[2])) <= 3 and r[1] <= pt[1] <= r[3]
                else:
                    ok = min(abs(pt[1] - r[1] - o['inset']), abs(pt[1] - o['below'])) <= 3 and r[0] <= pt[0] <= r[2]
            elif ref in groups:
                r = rect(groups[ref])
                ok = (pt[0] in (r[0], r[2]) and r[1] <= pt[1] <= r[3]) or (pt[1] in (r[1], r[3]) and r[0] <= pt[0] <= r[2])
            else:
                F(f'line {e["id"]} {end} names unknown {ref}')
                continue
            if not ok:
                F(f'line {e["id"]} {end} does not meet {ref}: tip {pt}')
        for name, r in things:
            if name in ('icon ' + e['start'], 'icon ' + e['end']):
                continue
            r = (r[0] + 2, r[1] + 2, r[2] - 2, r[3] - 2) if name.startswith('icon') else r
            if any(seg_hits(a, b, r) for a, b in segs(e)):
                F(f'line {e["id"]} runs through {name}')
    for i, e1 in enumerate(d.edges):
        for e2 in d.edges[i + 1:]:
            for a, b in segs(e1):
                for c, q in segs(e2):
                    h1, h2 = a[1] == b[1], c[1] == q[1]
                    if h1 != h2:
                        (hs, vs) = ((a, b), (c, q)) if h1 else ((c, q), (a, b))
                        (xl, xh), (yl, yh) = sorted((hs[0][0], hs[1][0])), sorted((vs[0][1], vs[1][1]))
                        if xl < vs[0][0] < xh and yl < hs[0][1] < yh and f'{e1["id"]} x {e2["id"]}' not in d.crossings:
                            F(f'crossing {e1["id"]} x {e2["id"]}')
                    else:
                        k = 1 if h1 else 0
                        if a[k] == c[k]:
                            lo = max(min(a[1 - k], b[1 - k]), min(c[1 - k], q[1 - k]))
                            hi = min(max(a[1 - k], b[1 - k]), max(c[1 - k], q[1 - k]))
                            if hi - lo > 1:
                                F(f'lines share a run: {e1["id"]} / {e2["id"]}')

    # The 8 px grid.
    for o in d.groups:
        if any(o[k] % 8 for k in 'xywh'):
            F(f'off the 8 px grid: frame {o["id"]}')
    for o in d.nodes:
        if o['x'] % 8 or o['y'] % 8:
            F(f'off the 8 px grid: icon {o["id"]}')

    # Labels: names only, short, no figure and no claim.
    for s, limit in [(t['s'], 5) for t in d.texts] + [(d.title, 8), (d.subtitle or '', 8)]:
        rest = re.sub(PORT, '', s) if d.ports else s
        for pat in NAMES_WITH_DIGITS:
            rest = re.sub(pat, '', rest)
        if re.search(r'\d', rest):
            F(f'number in a label: "{s}"')
        if len(s.replace('·', ' ').split()) > limit:
            F(f'label is longer than {limit} words: "{s}"')
        if re.search(r'[;!?]|\.\s|\.$', s):
            F(f'sentence punctuation in a label: "{s}"')
        for pat in FORBIDDEN:
            if re.search(pat, s, re.I):
                F(f'claim "{pat}" in a label: "{s}"')

    # HoldCap and the Redis store are alternatives; the gateway refuses to run them together.
    def chain_of(gid):
        while gid in groups:
            yield gid
            gid = groups[gid]['parent']
    for g in d.groups:
        icons = {n['icon'] for n in d.nodes if g['id'] in chain_of(n['owner'])}
        if g['path'] and {'holdcap', 'redis'} <= icons:
            F(f'path {g["id"]} holds both HoldCap and Redis')

    # Badges sit on paths; a clean drawing has none, and a detailed one explains every colour and number it uses.
    for m in d.marks:
        if d.clean and m['kind'] != 'gicon':
            F(f'the clean form holds a {m["kind"]}')
        if m['kind'] == 'badge' and not m['path']:
            F(f'badge {m["claim"]} is on a component, not on a path')
    if not d.clean:
        for what, drawn, keyed in (('line colour', {e['kind'] for e in d.edges}, {m['line_kind'] for m in d.marks if m.get('line_kind')}),
                                   ('step', {m['n'] for m in d.marks if m['kind'] == 'step'}, {m['legend_step'] for m in d.marks if m.get('legend_step')})):
            for k in sorted(map(str, drawn ^ keyed)):
                F(f'{what} {k} is in the drawing or in the legend but not in both')
    return out
