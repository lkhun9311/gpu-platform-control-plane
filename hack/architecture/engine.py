"""Drawing engine of docs/architecture: frames, icons with labels and orthogonal lines, written as SVG.

It uses the standard library only and writes the same bytes for the same layout, so the committed drawings can be compared with what it writes.
Text is measured with the widths of Liberation Sans in font_widths.json, whose advances are those of Arial, so no browser is needed.
Every frame, box and line names its source; sources.py checks that the source still exists and still says what the drawing says.
"""
import html
import json
import os
import re
import sys

HERE = os.path.dirname(os.path.abspath(__file__))
LAYOUTS = os.path.join(HERE, 'layouts')


def slurp(path):
    with open(path, encoding='utf-8') as f:
        return f.read()


WIDTHS = json.loads(slurp(os.path.join(HERE, 'font_widths.json')))

COL = {
    'req': '#1A73E8',     # request, response, SSE
    'usage': '#ED7100',   # usage and billing data
    'ctrl': '#8C4FFF',    # GitOps and control
    'net': '#8C4FFF',     # network path outside the nodes, same colour as control
    'otel': '#3F8624',    # telemetry
    'block': '#D13212',   # fail-closed, blocked
    'state': '#01A88D',   # checkpoints and persistent state
    'fault': '#D13212',   # failure path
    'opt': '#7D8998',     # optional (dashed grey)
    'assoc': '#7D8998',   # association (thin grey solid)
}
INK = '#232F3E'
MUTED = '#545B64'

# Verification badges: where a path has run.
BADGE_STYLE = {
    'EKS·GPU': ('#3F8624', '#FFFFFF', None),
    'EKS·CPU': ('#ED7100', '#FFFFFF', None),
    'LOCAL': ('#1A73E8', '#FFFFFF', None),
    'DESIGN': ('#FFFFFF', '#545B64', '3 2'),
}
BADGE_W, BADGE_H = 56, 16


def text_width(s, size, bold=False):
    table = WIDTHS['bold' if bold else 'regular']
    return sum(table[c] for c in s) * size / 2048


def where():
    """The layout file and line that called into the engine, so a finding can name the line to edit."""
    f = sys._getframe(1)
    while f and not f.f_code.co_filename.startswith(LAYOUTS):
        f = f.f_back
    return (os.path.relpath(f.f_code.co_filename, os.path.dirname(os.path.dirname(HERE))), f.f_lineno) if f else ('?', 0)


class Diagram:
    def __init__(self, name, title, subtitle=None, w=1600, h=900, badges=None, clean=False, terse=False, fs=13, sfs=12, ports=False, max_bends=2, crossings=()):
        """clean leaves out numbers, badges, legends and the footer.

        terse also leaves out every second line, except one that starts with '=' because it names a technology or tells two boxes apart.
        """
        self.name, self.w, self.h = name, w, h
        self.title, self.subtitle = title, subtitle
        self.badges = badges or {}
        self.clean, self.terse, self.fs, self.sfs = clean, terse, fs, sfs
        self.ports, self.max_bends, self.crossings = ports, max_bends, list(crossings)
        self.symbols = {}
        self.groups, self.nodes, self.texts, self.edges, self.marks = [], [], [], [], []
        self.layers = {'group': [], 'edge': [], 'node': [], 'top': []}
        self.sources = []
        self.used_badges = []

    # ---------- sources
    def declare(self, what, src):
        srcs = [src] if isinstance(src, str) else list(src or [])
        self.sources.append({'what': what, 'src': srcs, 'at': where()})

    # ---------- icons
    def sym(self, role):
        if role not in self.symbols:
            sid = f'i-{len(self.symbols)}'
            body = slurp(os.path.join(HERE, 'icons', role + '.sym')).strip()
            self.symbols[role] = (sid, body.replace('@@', sid))
        return self.symbols[role][0]

    # ---------- text
    def text(self, x, y, s, size=None, anchor='start', fill=INK, weight=None, owner=None, layer='node', plate=False):
        size = size or self.fs
        tid = f't{len(self.texts) + 1}'
        w = text_width(s, size, weight == '700')
        x0 = x - (w / 2 if anchor == 'middle' else w if anchor == 'end' else 0)
        up, down = round(size * 0.905), round(size * 0.212)
        if plate:
            # A label that sits on a border hides the border behind it.
            self.layers[layer].append(f'<rect x="{x0 - 3:.1f}" y="{y - up:g}" width="{w + 6:.1f}" height="{up + down + 1}" fill="#fff"/>')
        st = []
        if size != 13:
            st.append(f'font-size:{size}px')
        if fill != INK:
            st.append(f'fill:{fill}')
        if weight:
            st.append(f'font-weight:{weight}')
        style = f' style="{";".join(st)}"' if st else ''
        a = f' text-anchor="{anchor}"' if anchor != 'start' else ''
        self.layers[layer].append(f'<text id="{tid}" x="{x:g}" y="{y:g}"{a}{style}>{html.escape(s)}</text>')
        self.texts.append({'id': tid, 's': s, 'owner': owner, 'plate': plate, 'box': (x0, y - up, x0 + w, y + down)})
        return tid

    def _wrap(self, layer, mark, gid):
        body = self.layers[layer][mark:]
        del self.layers[layer][mark:]
        self.layers[layer].append(f'<g data-id="{layer}:{gid}">' + ''.join(body) + '</g>')

    # ---------- frames
    def group(self, gid, x, y, w, h, label, src, icon=None, detail=None, stroke=INK, dash=None, fill='none', rx=0, sw=1.5, parent=None, badge=None, path=False, right=False):
        """right sets the label at the right end, for a frame whose left end a line enters."""
        self.declare(f'frame {gid} "{label}"', src)
        mark = len(self.layers['group'])
        da = f' stroke-dasharray="{dash}"' if dash else ''
        self.layers['group'].append(f'<rect x="{x}" y="{y}" width="{w}" height="{h}" rx="{rx}" fill="{fill}" stroke="{stroke}" stroke-width="{sw}"{da}/>')
        g = {'id': gid, 'x': x, 'y': y, 'w': w, 'h': h, 'parent': parent, 'path': path}
        self.groups.append(g)
        tx = x + 8
        if icon:
            self.layers['group'].append(f'<use href="#{self.sym(icon)}" x="{x}" y="{y}" width="32" height="32"/>')
            self.marks.append({'kind': 'gicon', 'x': x, 'y': y, 'w': 32, 'h': 32, 'owner': gid})
            tx = x + 40
        if right:
            self.text(x + w - 8, y + 21, label, anchor='end', owner=gid, layer='group')
        else:
            self.text(tx, y + 21, label, owner=gid, layer='group')
        detail = self.kept(detail)
        if detail:
            self.text(round(tx + text_width(label, self.fs) + 12), y + 21, detail, size=self.sfs, fill=MUTED, owner=gid, layer='group')
        self._wrap('group', mark, gid)
        if badge:
            self.badge(badge, x + w - BADGE_W - 8, y + 8, owner=gid, path=path)
        return g

    def kept(self, line):
        """A second line as this form shows it, or None."""
        if line and line.startswith('='):
            return line[1:]
        return None if self.terse else line

    # ---------- boxes
    def node(self, nid, x, y, icon, lines, src, size=48, owner=None, step=None, dashed=False, inset=0, step_at='tl', plate=False):
        """x, y is the top left of the icon; the name and its second line are centred below it.

        A line that starts with '+' continues the name.
        plate is for an icon on a frame's border, such as an internet gateway: its label hides the border behind it.
        """
        lines = [lines[0]] + [x for x in (ln if ln.startswith('+') else self.kept(ln) for ln in lines[1:]) if x]
        name = ' '.join([lines[0]] + [ln[1:] for ln in lines[1:] if ln.startswith('+')])
        self.declare(f'box {nid} "{name}"', src)
        mark = len(self.layers['node'])
        if plate:
            self.layers['node'].append(f'<rect x="{x}" y="{y}" width="{size}" height="{size}" fill="#fff"/>')
        self.layers['node'].append(f'<use href="#{self.sym(icon)}" x="{x}" y="{y}" width="{size}" height="{size}"/>')
        if dashed:
            self.layers['node'].append(f'<rect x="{x - 6}" y="{y - 6}" width="{size + 12}" height="{size + 12}" rx="4" fill="none" stroke="#7D8998" stroke-width="1.25" stroke-dasharray="4 3"/>')
        n = {'id': nid, 'x': x, 'y': y, 'w': size, 'h': size, 'owner': owner, 'inset': inset, 'icon': icon, 'plate': plate}
        self.nodes.append(n)
        cx = x + size / 2
        ty = y + size + self.fs - 1 + (8 if dashed else 0)
        for i, ln in enumerate(lines):
            if i == 0 or ln.startswith('+'):
                self.text(cx, ty, ln.lstrip('+'), anchor='middle', owner=owner, plate=plate)
            else:
                self.text(cx, ty, ln, anchor='middle', fill=MUTED, size=self.sfs, owner=owner, plate=plate)
            last, ty = ty, ty + self.fs + 1.5
        # Where a line that leaves downwards starts: under the last label line.
        n['below'] = round(last + 8)
        self._wrap('node', mark, nid)
        if step is not None:
            self.step(step, *{'tl': (x - 6, y - 6), 'r': (x + size + 8, y + 6), 'l': (x - 12, y + 24)}[step_at])
        return n

    # ---------- badges and steps
    def badge(self, claim, x, y, owner=None, path=False):
        if self.clean:
            return
        state = self.badges[claim]['state']
        bg, fg, dash = BADGE_STYLE[state]
        da = f' stroke-dasharray="{dash}"' if dash else ''
        self.layers['top'].append(
            f'<g class="badge" data-claim="{claim}"><rect x="{x:g}" y="{y:g}" width="{BADGE_W}" height="{BADGE_H}" rx="8" fill="{bg}" stroke="{MUTED if dash else bg}" stroke-width="1"{da}/>'
            f'<text x="{x + BADGE_W / 2:g}" y="{y + 11.5:g}" text-anchor="middle" style="font-size:9.5px;font-weight:700;fill:{fg};letter-spacing:0.2px">{state}</text></g>')
        self.marks.append({'kind': 'badge', 'x': x, 'y': y, 'w': BADGE_W, 'h': BADGE_H, 'owner': owner, 'claim': claim, 'path': path})
        self.used_badges.append(claim)

    def step(self, n, cx, cy):
        if self.clean:
            return
        self.layers['top'].append(f'<g class="step"><circle cx="{cx:g}" cy="{cy:g}" r="11" fill="#ED7100" stroke="#fff" stroke-width="1.5"/><text x="{cx:g}" y="{cy + 4.5:g}" text-anchor="middle" style="font-size:12.5px;font-weight:700;fill:#fff">{n}</text></g>')
        self.marks.append({'kind': 'step', 'x': cx - 11, 'y': cy - 11, 'w': 22, 'h': 22, 'n': n})

    # ---------- lines
    def edge(self, eid, pts, kind, start, end, src, label=None, label_at=None, label_anchor='middle', heads='end', dash=None, over=False, label_plate=False):
        """A line runs from the component that opens the connection, except in the usage colour, where it follows the data."""
        self.declare(f'line {eid} ({start} to {end})', src)
        color = COL[kind]
        if dash is None and kind == 'opt':
            dash = '6 4'
        mark = len(self.layers['edge'])
        da = f' stroke-dasharray="{dash}"' if dash else ''
        # The stroke stops short of each head, so the head's tip is the line's end.
        spts = [list(p) for p in pts]
        if heads in ('end', 'both'):
            spts[-1] = self._pull(pts[-1], pts[-2])
        if heads in ('start', 'both'):
            spts[0] = self._pull(pts[0], pts[1])
        d = 'M' + ' L'.join(f'{x:g},{y:g}' for x, y in spts)
        if over:
            # A white edge under the line keeps a crossing from reading as a junction.
            self.layers['edge'].append(f'<path d="{d}" fill="none" stroke="#fff" stroke-width="8"/>')
        self.layers['edge'].append(f'<path d="{d}" fill="none" stroke="{color}" stroke-width="1.75" stroke-linejoin="miter"{da}/>')
        if heads in ('end', 'both'):
            self.layers['edge'].append(self._head(pts[-1], pts[-2], color))
        if heads in ('start', 'both'):
            self.layers['edge'].append(self._head(pts[0], pts[1], color))
        self.edges.append({'id': eid, 'pts': pts, 'kind': kind, 'start': start, 'end': end})
        if label:
            self.text(*label_at, label, size=self.sfs, fill=MUTED, anchor=label_anchor, layer='edge', plate=label_plate)
        self._wrap('edge', mark, eid)

    @staticmethod
    def _pull(tip, prev, n=9):
        (x, y), (px, py) = tip, prev
        if px == x:
            return [x, y - n if py < y else y + n]
        return [x - n if px < x else x + n, y]

    @staticmethod
    def _head(tip, prev, color):
        (x, y), (px, py) = tip, prev
        if py == y:
            s = -1 if px < x else 1
            return f'<path d="M{x:g},{y:g} L{x + s * 10:g},{y + 4.5:g} L{x + s * 10:g},{y - 4.5:g} Z" fill="{color}"/>'
        s = -1 if py < y else 1
        return f'<path d="M{x:g},{y:g} L{x + 4.5:g},{y + s * 10:g} L{x - 4.5:g},{y + s * 10:g} Z" fill="{color}"/>'

    # Anchors on an icon, two pixels inside its box: left, right, top, and under its label.
    @staticmethod
    def L(n, dy=0):
        return (n['x'] + 2, n['y'] + n['h'] / 2 + dy)

    @staticmethod
    def R(n, dy=0):
        return (n['x'] + n['w'] - 2, n['y'] + n['h'] / 2 + dy)

    @staticmethod
    def T(n, dx=0):
        return (n['x'] + n['w'] / 2 + dx, n['y'] + 2 + n['inset'])

    @staticmethod
    def U(n, dx=0):
        return (n['x'] + n['w'] / 2 + dx, n['below'])

    # ---------- a table
    def table(self, gid, x, y, w, h, title, columns, rows, src, parent=None, step=0, per=None):
        """Rows of (cells, source) under a header; columns are (offset, heading), and per rows start the next block at step."""
        self.group(gid, x, y, w, h, title, src, stroke='#7D8998', dash='6 4', parent=parent)
        mark = len(self.layers['node'])
        per = per or len(rows)
        for k in range(0, len(rows), per):
            for off, head in columns:
                self.text(x + off + step * (k // per), y + 44, head, size=self.sfs - 1, fill=MUTED, owner=gid)
        for i, (cells, one) in enumerate(rows):
            self.declare(f'row {i + 1} of {gid} "{cells[0]}"', one)
            for (off, _), cell in zip(columns, cells):
                self.text(x + off + step * (i // per), y + 66 + 22 * (i % per), cell, size=self.sfs, owner=gid)
        self._wrap('node', mark, gid)

    # ---------- a resource type with its fields
    def fields(self, gid, x, y, w, h, kind, spec, status, split):
        """The kind, and its key spec and status fields; each field shown is its own source."""
        self.group(gid, x, y, w, h, kind, [f'crd:{kind}#spec.{f}' for f in spec] + [f'crd:{kind}#status.{f}' for f in status], icon='crd', stroke='#326CE5', rx=6)
        mark = len(self.layers['node'])
        for cx, head, names in ((x + 16, 'spec', spec), (x + split, 'status', status)):
            self.text(cx, y + 54, head, size=self.sfs, fill=MUTED, owner=gid)
            for i, f in enumerate(names):
                self.text(cx, y + 76 + 20 * i, f, size=self.sfs + 1, owner=gid)
        self._wrap('node', mark, gid)

    # ---------- output
    def svg(self):
        out = [f'<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 {self.w} {self.h}" width="{self.w}" height="{self.h}">',
               '<style>svg text{font-family:Arial,Helvetica,"Liberation Sans",sans-serif;font-size:13px;fill:#232F3E}</style>',
               f'<rect x="0" y="0" width="{self.w}" height="{self.h}" fill="#fff"/>', '<defs>']
        out += [body for _, body in self.symbols.values()]
        out.append('</defs>')
        out.append(f'<text id="title" x="24" y="{48 if self.clean else 40}" style="font-size:{30 if self.clean else 24}px;font-weight:700">{html.escape(self.title)}</text>')
        if self.subtitle:
            out.append(f'<text id="subtitle" x="24" y="64" style="font-size:14px;fill:{MUTED}">{html.escape(self.subtitle)}</text>')
        for k in ('group', 'edge', 'node', 'top'):
            out += self.layers[k]
        if not self.clean:
            out.append(f'<text id="foot" x="{self.w - 24}" y="{self.h - 12}" text-anchor="end" style="font-size:10.5px;fill:#879196">Icons: AWS Architecture Icons; Kubernetes Icons Set, CC BY 4.0; NVIDIA GUI Icons, CC BY 4.0; CNCF artwork; techicons.dev</text>')
        out.append('</svg>')
        return re.sub(r'[ \t]+\n', '\n', '\n'.join(out)) + '\n'


def chain(d, eid, nodes, kind, src, heads='end'):
    """A row of boxes joined left to right by lines of one source."""
    for i, (a, b) in enumerate(zip(nodes, nodes[1:])):
        d.edge(f'{eid}{i}', [d.R(a), d.L(b)], kind, a['id'], b['id'], src, heads=heads)


def legend_lines(d, x, y, items, cols=1, colw=176, rowh=24):
    for i, (k, dash, label) in enumerate([] if d.clean else items):
        cx, cy = x + (i % cols) * colw, y + (i // cols) * rowh
        da = f' stroke-dasharray="{dash}"' if dash else ''
        d.layers['top'].append(f'<path d="M{cx},{cy} L{cx + 28},{cy}" stroke="{COL[k]}" stroke-width="1.75"{da}/>')
        d.marks.append({'kind': 'legend', 'x': cx, 'y': cy - 2, 'w': 28, 'h': 4, 'line_kind': k})
        d.text(cx + 36, cy + 4.5, label, size=d.sfs, fill=MUTED)


def badge_legend(d):
    """What each badge means, at the top right."""
    words = {'EKS·GPU': 'EKS, physical GPU', 'EKS·CPU': 'EKS, CPU only', 'LOCAL': 'kind, one machine', 'DESIGN': 'not run end to end'}
    for i, s in enumerate([] if d.clean else words):
        x, y = d.w - 496 + 240 * (i % 2), 20 + 24 * (i // 2)
        bg, fg, dash = BADGE_STYLE[s]
        da = f' stroke-dasharray="{dash}"' if dash else ''
        d.layers['top'].append(f'<rect x="{x}" y="{y}" width="{BADGE_W}" height="{BADGE_H}" rx="8" fill="{bg}" stroke="{MUTED if dash else bg}" stroke-width="1"{da}/>'
                               f'<text x="{x + BADGE_W / 2:g}" y="{y + 11.5:g}" text-anchor="middle" style="font-size:9.5px;font-weight:700;fill:{fg};letter-spacing:0.2px">{s}</text>')
        d.marks.append({'kind': 'legendbadge', 'x': x, 'y': y, 'w': BADGE_W, 'h': BADGE_H})
        d.text(x + BADGE_W + 6, y + 12, words[s], size=12, fill=MUTED)


def step_legend(d, x, y, steps, cols=5, colw=232, rowh=24, badge_dx=None):
    """What each number means; an entry may carry the badge of the path it is on."""
    for i, st in enumerate([] if d.clean else steps):
        label, claim = st if isinstance(st, tuple) else (st, None)
        cx, cy = x + (i % cols) * colw, y + (i // cols) * rowh
        d.layers['top'].append(f'<g class="step"><circle cx="{cx + 9}" cy="{cy}" r="9" fill="#ED7100"/><text x="{cx + 9}" y="{cy + 4}" text-anchor="middle" style="font-size:11px;font-weight:700;fill:#fff">{i + 1}</text></g>')
        d.marks.append({'kind': 'legend', 'x': cx, 'y': cy - 9, 'w': 18, 'h': 18, 'legend_step': i + 1})
        d.text(cx + 24, cy + 4.5, label, size=d.sfs)
        if claim:
            d.badge(claim, cx + badge_dx, cy - 8, owner=('step', i + 1), path=True)
