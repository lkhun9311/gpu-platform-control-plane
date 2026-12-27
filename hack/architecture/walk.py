"""The walkthrough over A-clean: in each story everything outside one path is dimmed and the path's parts get numbers in order.

stills() gives one finished SVG per story, keyframes() the frames of the video in order with how long each is shown.
"""
import hashlib
import html
import json
import os
import sys

sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), 'layouts'))
import a  # noqa: E402

W, H = 1600, 1325
VIDEO_W, VIDEO_H, FPS = 1920, 1590, 25
# Opacity of a part outside the path, of one the path has not reached, and of a frame around the path.
OFF, WAIT, FRAME = 0.13, 0.42, 0.6

# name, caption, parts in order (a part's first name takes the number), lines
STORIES = [
    ('request', 'A client Pod sends a request; the gateway checks its key and policy, and HoldCap may hold it before vLLM.',
     [['client'], ['gsvc'], ['key'], ['bucket'], ['holdcap'], ['esvc'], ['vllm']], ['t1', 't2', 's1', 's2', 's3b', 's4']),
    ('usage', 'The gateway records usage, the Control API collects it, and billing turns it into an invoice.',
     [['ledger'], ['capi'], ['pg'], ['batch'], ['bpg'], ['gate']], ['rec', 'pulls', 'store', 'rate', 'lines', 'fin']),
    ('training', 'Kueue admits the training job against its quota, and the ranks write checkpoints to EFS.',
     [['kueue'], ['ranks'], ['mount'], ['efs']], ['admit', 'nfs', 'vol']),
    ('reconcile', 'The operator reads an InferenceDeployment and creates the vLLM engine and its Service.',
     [['op'], ['vllm'], ['esvc']], ['render']),
    ('delivery', 'GitHub Actions pushes images and records their digests; Argo CD pulls from Git through the NAT gateway.',
     [['repo'], ['gha'], ['ecr'], ['argo'], ['nat'], ['igw']], ['ci', 'push', 'sync', 'out', 'git', 'pull']),
    ('cost', 'The session script destroys the cluster, and AWS itself stops the GPUs if the script cannot.',
     [['ks'], ['tf'], ['sched'], ['ev'], ['reaper'], ['lease']], ['k1', 'build', 'zero', 'e1', 'e2']),
]
# Where a number does not sit at the icon's top left, because a label, a line or a frame's own icon is there.
RIGHT = {'client', 'argo', 'ks', 'capi', 'op', 'ecr', 'ranks', 'vllm', 'esvc', 'gsvc', 'key', 'bucket', 'tf'}
LEFT = {'mount'}

_d = a.build(h=H)
_BASE = _d.svg().replace('</svg>\n', '')
_NODES = {n['id']: n for n in _d.nodes}
_GROUPS = {g['id']: g for g in _d.groups}
_EDGES = {e['id']: e for e in _d.edges}


def frame(story=None, k=None):
    """One frame: a story with its first k parts reached, or the whole drawing."""
    if story is None:
        return _BASE + '</svg>\n'
    _, caption, order, lines = STORIES[story]
    k = len(order) if k is None else k
    rank = {n: i for i, part in enumerate(order) for n in part}
    op = {'node:' + n: OFF if n not in rank else 1 if rank[n] < k else WAIT for n in _NODES}
    near = {_NODES[n]['owner'] for n in rank} - {None}
    for eid, e in _EDGES.items():
        # A line that ends on a frame is reached with its other end, and lights the frame.
        ends = [rank[x] for x in (e['start'], e['end']) if x in rank]
        op['edge:' + eid] = OFF if eid not in lines else 1 if max(ends) < k else WAIT
        if eid in lines:
            near |= {x for x in (e['start'], e['end']) if x in _GROUPS}
    around = set()
    for g in near:
        while _GROUPS[g]['parent']:
            g = _GROUPS[g]['parent']
            around.add(g)
    for g in _GROUPS:
        op['group:' + g] = 1 if g in near else FRAME if g in around else OFF
    s = _BASE
    for i, o in op.items():
        if o != 1:
            tag = f'<g data-id="{i}">'
            assert tag in s, i
            s = s.replace(tag, f'<g data-id="{i}" opacity="{o}">')
    extra = []
    for i, part in enumerate(order[:k]):
        n = _NODES[part[0]]
        cx, cy = (n['x'] + 58, n['y'] + 7) if part[0] in RIGHT else (n['x'] - 12, n['y'] + 24) if part[0] in LEFT else (n['x'] - 7, n['y'] - 4)
        extra.append(f'<g class="step"><circle cx="{cx}" cy="{cy}" r="14" fill="#ED7100" stroke="#fff" stroke-width="2"/>'
                     f'<text x="{cx}" y="{cy + 5.5}" text-anchor="middle" style="font-size:16px;font-weight:700;fill:#fff">{i + 1}</text></g>')
    extra.append(f'<text id="caption" x="24" y="{H - 28}" style="font-size:27px">{html.escape(caption)}</text>')
    for i in range(len(STORIES)):
        extra.append(f'<circle cx="{W - 32 - 22 * (len(STORIES) - 1 - i)}" cy="{H - 37}" r="6" fill="{"#ED7100" if i == story else "#D5DBDB"}"/>')
    return s + '\n'.join(extra) + '\n</svg>\n'


def stills():
    return [(f'walkthrough/A-walkthrough-{i + 1}-{st[0]}.svg', frame(i)) for i, st in enumerate(STORIES)]


def keyframes():
    """(svg, seconds of fade into it, seconds it stands)."""
    out = [(frame(), 0, 2)]
    for i, st in enumerate(STORIES):
        n = len(st[2])
        out += [(frame(i, k), 0.6 if k == 1 else 0.32, 0.9 if k == 1 else 2.8 if k == n else 0.56) for k in range(1, n + 1)]
    return out + [(frame(), 0.6, 1.6)]


def pictures():
    """The video and its poster, each with the sha256 of what it is rendered from."""
    video = json.dumps([VIDEO_W, VIDEO_H, FPS, keyframes()])
    return {'walkthrough/A-walkthrough.mp4': hashlib.sha256(video.encode()).hexdigest(),
            'walkthrough/A-walkthrough-poster.png': hashlib.sha256(frame(0).encode()).hexdigest()}
